package cmd

import (
	"context"
	"fmt"
	"io"

	"github.com/aynaash/nextdeploy/v2/cli/internal/server"
	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/updater"
)

// sshDeploySession is the part of *server.ServerStruct that the SSH-backed
// commands (status, destroy, rollback, security check, secrets, logs traffic)
// use. Keeping it this small lets tests hand those commands a fake server.
type sshDeploySession interface {
	// Target is the config name of the one server the session connected to.
	Target() (string, error)
	ExecuteCommand(ctx context.Context, serverName, command string, stream io.Writer) (string, error)
	ExecuteCommandWithStdin(
		ctx context.Context, serverName, command string, stdin io.Reader, stream io.Writer,
	) (string, error)
	// UploadFile copies a local file to the server (`ship --all` stages
	// through it).
	UploadFile(ctx context.Context, serverName, localPath, remotePath string) error
	CloseSSHConnection() error
}

// cloudflareControlPlane is the part of *serverless.CloudflareProvider that
// `apply` and `promote` use.
type cloudflareControlPlane interface {
	Initialize(ctx context.Context, cfg *config.NextDeployConfig) error
	Plan(ctx context.Context, cfg *config.NextDeployConfig) (*serverless.PlanResult, error)
	Apply(ctx context.Context, cfg *config.NextDeployConfig) (*serverless.PlanResult, error)
	Promote(ctx context.Context, cfg *config.NextDeployConfig) (string, error)
}

// remoteCommandDeps are the outside systems the deploy-management commands
// talk to: the deployment server over SSH and the serverless providers.
// Production code uses defaultRemoteCommandDeps; tests pass fakes.
type remoteCommandDeps struct {
	// openSSH connects to one server from nextdeploy.yml: target is a server's
	// name or host, or empty for "the only server" (refused when several are
	// configured). No other server is dialed.
	openSSH func(target string) (sshDeploySession, error)
	// newProvider builds a serverless provider by name ("aws", "cloudflare").
	newProvider func(providerName string, verbose bool) (serverless.Provider, error)
	// newCloudflare builds the Cloudflare provider for apply/promote.
	newCloudflare func() cloudflareControlPlane
	// rollbackServerless re-activates an older serverless deployment.
	rollbackServerless func(ctx context.Context, cfg *config.NextDeployConfig, opts serverless.RollbackOptions) error
	// server is the --server value the SSH-backed commands pass to openSSH.
	server string
	// allServers is --all: act on every server in nextdeploy.yml, opening one
	// session per server through openSSH.
	allServers bool
	// verifyChecksums checks a release's checksums.txt against its signature
	// with the key built into this CLI (updater.VerifyReleaseChecksums).
	verifyChecksums checksumVerifier
}

// withServer returns deps that connect to the server named by --server.
func (d remoteCommandDeps) withServer(name string) remoteCommandDeps {
	d.server = name

	return d
}

// withAllServers returns deps for --all (when all is true).
func (d remoteCommandDeps) withAllServers(all bool) remoteCommandDeps {
	d.allServers = all

	return d
}

// selection is the --server / --all choice as a config.ServerSelection.
func (d remoteCommandDeps) selection() config.ServerSelection {
	return config.ServerSelection{Name: d.server, All: d.allServers}
}

// defaultRemoteCommandDeps wires the commands to the real SSH client and
// providers. The constructors are closures so each one can hand back the
// small interface the commands consume.
func defaultRemoteCommandDeps() remoteCommandDeps {
	return remoteCommandDeps{
		openSSH: func(target string) (sshDeploySession, error) {
			srv, err := server.New(server.WithConfig(), server.WithTarget(target))
			if err != nil {
				return nil, fmt.Errorf("open SSH session: %w", err)
			}

			return srv, nil
		},
		newProvider: serverless.New,
		newCloudflare: func() cloudflareControlPlane {
			return serverless.NewCloudflareProvider()
		},
		rollbackServerless: serverless.Rollback,
		server:             "",
		allServers:         false,
		verifyChecksums:    updater.VerifyReleaseChecksums,
	}
}
