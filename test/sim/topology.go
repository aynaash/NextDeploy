//go:build sim

package sim

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	netPublic = namePrefix + "pub"
	netCF     = namePrefix + "cf"

	// publicSubnet is "the internet": visitors' and the attacker's side, and
	// the nodes' public interface (eth0).
	publicSubnet = "198.51.100.0/24"

	// Host numbers inside each /24.
	hostMirror   = 5
	hostEdge     = 10
	hostNodeBase = 10 // Web-01 is .11.
	hostLB       = 20
	hostRedis    = 30
	hostAttacker = 66

	nodeMemory  = "1g"
	nodeCPUs    = "2"
	sshPort     = 22
	httpsPort   = 443
	edgePort    = 8080
	lbPort      = 8081
	redisPort   = 6379
	sitePort    = 443
	bootTimeout = 90 * time.Second
	nodeRunArgs = 32
	pollEvery   = 500 * time.Millisecond

	// Domain is the app's domain. .internal names never qualify for a
	// public certificate, so Caddy issues one from its internal CA instead
	// of trying ACME.
	Domain = "sim.internal"

	cmdCreate   = "create"
	flagName    = "--name"
	flagNetwork = "--network"
	flagIP      = "--ip"
	flagTmpfs   = "--tmpfs"
	mirrorRoot  = "/srv"

	haproxyImage = "haproxy:3.0-alpine"
	redisImage   = "redis:7-alpine"
)

// cloudflareSubnets are /24s inside Cloudflare's published ranges
// (caddy.CloudflareProxyRanges). The edge lives in the first one Docker will
// create, so trusted_proxies and the origin lockdown see a real Cloudflare
// address. Several, because another bridge on the Docker host may already
// hold one.
func cloudflareSubnets() []string {
	return []string{"173.245.48.0/24", "103.21.244.0/24", "141.101.64.0/24"}
}

var errNoCFSubnet = errors.New("could not create the Cloudflare network on any candidate subnet")

// Topology is one scenario's set of containers and networks.
type Topology struct {
	env        *Env
	name       string
	cfSubnet   string
	containers []string
	networks   []string
	Nodes      []*Node
	// EdgeAddr is the edge's published host address (visitors' front door).
	EdgeAddr string
	// LBAddr is HAProxy's published host address.
	LBAddr string
}

// Node is one simulated VPS.
type Node struct {
	Name      string // Web-01.
	Container string // Ndsim-web-01.
	PublicIP  string // On the public network: what the attacker can reach.
	CFIP      string // On the Cloudflare network: where the edge connects.
	SSHAddr   string // Published 127.0.0.1:port for the CLI.
	HTTPSAddr string // Published 127.0.0.1:port for direct (T1) visitors.
}

// hostIP returns the address .host inside a /24 subnet.
func hostIP(subnet string, host int) string {
	prefix := netip.MustParsePrefix(subnet)
	octets := prefix.Addr().As4()
	octets[3] = byte(host) // #nosec G115 -- host numbers are the small constants above.

	return netip.AddrFrom4(octets).String()
}

// newTopology creates the public and Cloudflare networks and the GitHub
// mirror. Containers are removed by Close.
func newTopology(ctx context.Context, env *Env, name string) (*Topology, error) {
	topo := &Topology{
		env: env, name: name, cfSubnet: "", containers: nil, networks: nil, Nodes: nil, EdgeAddr: "", LBAddr: "",
	}

	// Leftovers from an aborted run would collide on names and subnets.
	err := purge(ctx)
	if err != nil {
		return nil, err
	}

	err = topo.create(ctx)
	if err != nil {
		return nil, errors.Join(err, topo.Close(context.WithoutCancel(ctx)))
	}

	return topo, nil
}

// purge removes every simulator container and network left by an earlier
// run. Only ndsim- names are touched.
func purge(ctx context.Context) error {
	names, err := docker(ctx, "ps", "-a", "--format", "{{.Names}}", "--filter", "name=^"+namePrefix)
	if err != nil {
		return err
	}

	var errs []error

	for name := range strings.SplitSeq(names, "\n") {
		name = strings.TrimSpace(name)
		if name != "" {
			errs = append(errs, removeContainer(ctx, name))
		}
	}

	for _, network := range []string{netPublic, netCF} {
		errs = append(errs, removeNetwork(ctx, network))
	}

	return errors.Join(errs...)
}

// Close removes the topology's containers and networks.
func (t *Topology) Close(ctx context.Context) error {
	errs := make([]error, 0, len(t.containers)+len(t.networks))

	for _, name := range t.containers {
		errs = append(errs, removeContainer(ctx, name))
	}

	for _, network := range t.networks {
		errs = append(errs, removeNetwork(ctx, network))
	}

	return errors.Join(errs...)
}

// CFSubnet is the Cloudflare network's subnet.
func (t *Topology) CFSubnet() string { return t.cfSubnet }

// EdgeIP is the edge's address on the Cloudflare network.
func (t *Topology) EdgeIP() string { return hostIP(t.cfSubnet, hostEdge) }

// EdgePublicIP is the edge's address on the public network, where the
// attacker reaches it.
func (*Topology) EdgePublicIP() string { return hostIP(publicSubnet, hostEdge) }

// AttackerIP is the attacker's address.
func (*Topology) AttackerIP() string { return hostIP(publicSubnet, hostAttacker) }

// AddNode starts web-NN on the public network (eth0) and the Cloudflare
// network (eth1), with sshd up, the throwaway key authorized and the
// simulator CA trusted.
func (t *Topology) AddNode(ctx context.Context, index int) (*Node, error) {
	node := &Node{
		Name:      fmt.Sprintf("web-%02d", index),
		Container: fmt.Sprintf("%sweb-%02d", namePrefix, index),
		PublicIP:  hostIP(publicSubnet, hostNodeBase+index),
		CFIP:      hostIP(t.cfSubnet, hostNodeBase+index),
		SSHAddr:   "",
		HTTPSAddr: "",
	}

	mirrorIP := hostIP(publicSubnet, hostMirror)
	args := make([]string, 0, nodeRunArgs)
	args = append(args,
		"run", "-d", flagName, node.Container, "--hostname", node.Name,
		"--privileged", "--cgroupns=host", "-v", "/sys/fs/cgroup:/sys/fs/cgroup:rw",
		flagTmpfs, "/run", flagTmpfs, "/run/lock",
		"--memory", nodeMemory, "--cpus", nodeCPUs,
		flagNetwork, netPublic, flagIP, node.PublicIP,
		"-p", "127.0.0.1::"+strconv.Itoa(sshPort), "-p", "127.0.0.1::"+strconv.Itoa(httpsPort),
	)

	for _, host := range mirrorHosts() {
		args = append(args, "--add-host", host+":"+mirrorIP)
	}

	args = append(args, imageNode)

	_, err := docker(ctx, args...)
	if err != nil {
		return nil, err
	}

	t.containers = append(t.containers, node.Container)
	t.Nodes = append(t.Nodes, node)

	_, err = docker(ctx, "network", "connect", "--ip", node.CFIP, netCF, node.Container)
	if err != nil {
		return nil, err
	}

	err = t.bootNode(ctx, node)
	if err != nil {
		return nil, err
	}

	return node, nil
}

// EdgeOptions configures the Cloudflare stand-in.
type EdgeOptions struct {
	CacheHTML bool
	// ProbePath turns on pool health checks (Cloudflare LB monitors).
	ProbePath string
}

// StartEdge runs the Cloudflare stand-in in front of nodes. It sits on the
// Cloudflare network (so origins see a Cloudflare address) and on the public
// network (so the attacker can reach it like anyone on the internet).
func (t *Topology) StartEdge(ctx context.Context, opts EdgeOptions, nodes ...*Node) error {
	name := namePrefix + "edge"

	origins := make([]string, 0, len(nodes))
	for _, node := range nodes {
		origins = append(origins, node.CFIP+":"+strconv.Itoa(sitePort))
	}

	args := []string{
		"create", "--name", name, "--network", netCF, "--ip", t.EdgeIP(),
		"-p", "127.0.0.1::" + strconv.Itoa(edgePort),
		imageTool, "edge", "-listen", ":" + strconv.Itoa(edgePort), "-sni", Domain,
		"-origins", strings.Join(origins, ","),
		"-cache-html=" + strconv.FormatBool(opts.CacheHTML),
	}

	if opts.ProbePath != "" {
		args = append(args, "-probe", opts.ProbePath)
	}

	_, err := docker(ctx, args...)
	if err != nil {
		return err
	}

	t.containers = append(t.containers, name)

	_, err = docker(ctx, "network", "connect", "--ip", t.EdgePublicIP(), netPublic, name)
	if err != nil {
		return err
	}

	_, err = docker(ctx, "start", name)
	if err != nil {
		return err
	}

	t.EdgeAddr, err = publishedAddr(ctx, name, edgePort)

	return err
}

// StartAttacker runs a curl container on the public network.
func (t *Topology) StartAttacker(ctx context.Context) error {
	name := namePrefix + "attacker"

	_, err := docker(ctx, "run", "-d", "--name", name, "--network", netPublic, "--ip", t.AttackerIP(),
		"--entrypoint", "sleep", imageTool, "infinity")
	if err != nil {
		return err
	}

	t.containers = append(t.containers, name)

	return nil
}

// Curl runs curl in one of the tool containers (the attacker, or the
// mirror as an unbanned outsider) and returns the HTTP status, or 0 with
// curl's exit code when no response came back.
func (*Topology) Curl(ctx context.Context, container string, args ...string) (status, curlExit int) {
	full := append([]string{
		"exec", container, "curl", "-s", "-o", "/dev/null",
		"-w", "%{http_code}", "--connect-timeout", "3", "--max-time", "8",
	}, args...)

	out, err := docker(ctx, full...)
	code, convErr := strconv.Atoi(strings.TrimSpace(out))

	if err != nil {
		exit := -1

		var exitErr interface{ ExitCode() int }
		if errors.As(err, &exitErr) {
			exit = exitErr.ExitCode()
		}

		return 0, exit
	}

	if convErr != nil {
		return 0, -1
	}

	return code, 0
}

// StartLB runs HAProxy, the cloud load balancer stand-in, in front of nodes
// with active health checks and X-Forwarded-For.
func (t *Topology) StartLB(ctx context.Context, nodes ...*Node) error {
	name := namePrefix + "lb"

	cfgPath := filepath.Join(t.env.Dir, "haproxy-"+t.name+".cfg")

	err := writeFile(cfgPath, []byte(haproxyConfig(nodes)), publicFilePerm)
	if err != nil {
		return err
	}

	_, err = docker(ctx, "create", "--name", name, "--network", netPublic, "--ip", hostIP(publicSubnet, hostLB),
		"-p", "127.0.0.1::"+strconv.Itoa(lbPort), haproxyImage)
	if err != nil {
		return err
	}

	t.containers = append(t.containers, name)

	_, err = docker(ctx, "cp", cfgPath, name+":/usr/local/etc/haproxy/haproxy.cfg")
	if err != nil {
		return err
	}

	_, err = docker(ctx, "start", name)
	if err != nil {
		return err
	}

	t.LBAddr, err = publishedAddr(ctx, name, lbPort)

	return err
}

// haproxyConfig balances across the nodes' public addresses over HTTPS,
// with an active health check on /api/health.
func haproxyConfig(nodes []*Node) string {
	var builder strings.Builder

	builder.WriteString(`global
    maxconn 4096

defaults
    mode http
    timeout connect 2s
    timeout client 30s
    timeout server 30s
    option forwardfor
    retries 2
    option redispatch

frontend web
    bind :` + strconv.Itoa(lbPort) + `
    default_backend nodes

backend nodes
    balance roundrobin
    option httpchk
    http-check send meth GET uri /api/health ver HTTP/1.1 hdr Host ` + Domain + `
    http-check expect status 200
`)

	for _, node := range nodes {
		// check-sni: health checks do not inherit sni, and Caddy has no
		// certificate for a handshake without one.
		fmt.Fprintf(&builder,
			"    server %s %s:%d check inter 1s fall 2 rise 2 ssl verify none sni str(%s) check-sni %s\n",
			node.Name, node.PublicIP, sitePort, Domain, Domain)
	}

	return builder.String()
}

// StartRedis runs the shared cache phase 3 uses.
func (t *Topology) StartRedis(ctx context.Context) (string, error) {
	name := namePrefix + "redis"

	redisIP := hostIP(publicSubnet, hostRedis)

	_, err := docker(ctx, "run", "-d", flagName, name, flagNetwork, netPublic, flagIP, redisIP, redisImage)
	if err != nil {
		return "", err
	}

	t.containers = append(t.containers, name)

	err = waitFor(ctx, bootTimeout, pollEvery, "redis", func() error {
		out, pingErr := docker(ctx, "exec", name, "redis-cli", "ping")
		if pingErr != nil {
			return pingErr
		}

		if out != "PONG" {
			return fmt.Errorf("%w: redis said %q", errWaitTimedOut, out)
		}

		return nil
	})

	return redisIP + ":" + strconv.Itoa(redisPort), err
}

// nodeInterfaces are every interface a node has: eth0 (public network)
// and eth1 (Cloudflare network). Both are shaped, because Docker delivers
// the host's connections to published ports (the CLI's SSH, direct
// visitors) through the Cloudflare network's gateway, not eth0.
const nodeInterfaces = "eth0 eth1"

// Netem shapes all of a node's interfaces: delay is added to every packet
// the node sends, so the round trip to it grows by delay. loss is a percent.
func (n *Node) Netem(ctx context.Context, delay time.Duration, loss float64) error {
	shape := fmt.Sprintf("netem delay %dms", delay.Milliseconds())
	if loss > 0 {
		shape += fmt.Sprintf(" loss %.2f%%", loss)
	}

	_, err := execIn(ctx, n.Container, "for dev in "+nodeInterfaces+"; do tc qdisc replace dev $dev root "+
		shape+" || exit 1; done")

	return err
}

// ClearNetem removes the node's shaping.
func (n *Node) ClearNetem(ctx context.Context) error {
	_, err := execIn(ctx, n.Container,
		"for dev in "+nodeInterfaces+"; do tc qdisc del dev $dev root 2>/dev/null; done; true")

	return err
}

// Exec runs a shell script on the node.
func (n *Node) Exec(ctx context.Context, script string) (string, error) {
	return execIn(ctx, n.Container, script)
}

// SaveLogs copies the node's journal for the units that matter into dir,
// for debugging a failed run.
func (n *Node) SaveLogs(ctx context.Context, dir string) error {
	out, err := n.Exec(ctx, "journalctl --no-pager -u caddy -u nextdeployd -u fail2ban -u 'nextdeploy-*' "+
		"| tail -n 2000")
	if err != nil {
		return err
	}

	return writeFile(filepath.Join(dir, n.Name+"-journal.log"), []byte(out), publicFilePerm)
}

// keepOnFailure reports whether SIM_KEEP asks to keep a failed run's
// containers.
func keepOnFailure() bool {
	return os.Getenv("SIM_KEEP") == "1" || keepAlways()
}

// keepAlways reports whether SIM_KEEP=always asks to keep every run's
// containers, passed or not.
func keepAlways() bool {
	return os.Getenv("SIM_KEEP") == "always"
}

// create makes the networks and starts the mirror.
func (t *Topology) create(ctx context.Context) error {
	topo := t

	_, err := docker(ctx, "network", cmdCreate, "--subnet", publicSubnet, netPublic)
	if err != nil {
		return err
	}

	topo.networks = append(topo.networks, netPublic)

	var createErrs []error

	for _, subnet := range cloudflareSubnets() {
		_, err = docker(ctx, "network", cmdCreate, "--subnet", subnet, netCF)
		if err == nil {
			topo.cfSubnet = subnet
			topo.networks = append(topo.networks, netCF)

			break
		}

		createErrs = append(createErrs, err)
	}

	if topo.cfSubnet == "" {
		return fmt.Errorf("%w: %w", errNoCFSubnet, errors.Join(createErrs...))
	}

	return topo.startMirror(ctx)
}

func (t *Topology) startMirror(ctx context.Context) error {
	name := namePrefix + "ghmirror"

	args := []string{
		cmdCreate, flagName, name, flagNetwork, netPublic, flagIP, hostIP(publicSubnet, hostMirror),
		imageTool, "static", "-root", mirrorRoot, "-cert", "/certs/server.pem", "-key", "/certs/server-key.pem",
	}

	_, err := docker(ctx, args...)
	if err != nil {
		return err
	}

	t.containers = append(t.containers, name)

	for src, dst := range map[string]string{t.env.MirrorDir + "/.": mirrorRoot, t.env.CertDir + "/.": "/certs"} {
		_, err = docker(ctx, "cp", src, name+":"+dst)
		if err != nil {
			return err
		}
	}

	_, err = docker(ctx, "start", name)

	return err
}

func (t *Topology) bootNode(ctx context.Context, node *Node) error {
	err := waitFor(ctx, bootTimeout, pollEvery, node.Name+" systemd", func() error {
		out, runErr := execIn(ctx, node.Container, "systemctl is-system-running || true")
		if runErr != nil {
			return runErr
		}

		if out != "running" && out != "degraded" {
			return fmt.Errorf("%w: system is %q", errWaitTimedOut, out)
		}

		return nil
	})
	if err != nil {
		return err
	}

	_, err = dockerIn(ctx, strings.NewReader(t.env.PubKey+"\n"), "exec", "-i", node.Container, "sh", "-c",
		"cat > /root/.ssh/authorized_keys && chmod 600 /root/.ssh/authorized_keys")
	if err != nil {
		return err
	}

	_, err = docker(ctx, "cp", t.env.CACert, node.Container+":/usr/local/share/ca-certificates/ndsim-ca.crt")
	if err != nil {
		return err
	}

	_, err = execIn(ctx, node.Container, "update-ca-certificates >/dev/null")
	if err != nil {
		return err
	}

	node.SSHAddr, err = publishedAddr(ctx, node.Container, sshPort)
	if err != nil {
		return err
	}

	node.HTTPSAddr, err = publishedAddr(ctx, node.Container, httpsPort)

	return err
}
