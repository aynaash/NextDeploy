// Package wire holds the wire types shared by the CLI and the daemon: the
// signed Command envelope, its Response, and the daemon's config shapes.
// Their JSON field names are the CLI-daemon protocol; do not rename them.
package wire

type Command struct {
	Type      string         `json:"type"`
	Args      map[string]any `json:"args"`
	Signature string         `json:"signature,omitempty"`
	// Timestamp (Unix seconds) and Nonce are covered by the HMAC signature
	// and used by the daemon's ReplayGuard to reject stale/replayed commands.
	Timestamp int64  `json:"timestamp,omitempty"`
	Nonce     string `json:"nonce,omitempty"`
}

const (
	CommandTypePull   = "pull"
	CommandTypeSwitch = "switch"
	CommandTypeCaddy  = "caddy"
)

type Response struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type DaemonConfig struct {
	SocketPath      string   `json:"socket_path"`
	SocketMode      string   `json:"socket_mode"`
	DockerSocket    string   `json:"docker_socket"`
	ContainerPrefix string   `json:"container_prefix"`
	LogLevel        string   `json:"log_level"`
	LogDir          string   `json:"log_dir"`
	ConfigPath      string   `json:"config_path"`
	SecuritySecret  string   `json:"security_secret"`
	IPWhitelist     []string `json:"ip_whitelist"`
	RateLimitRate   float64  `json:"rate_limit_rate"`
	RateLimitBurst  float64  `json:"rate_limit_burst"`
	TLSCertFile     string   `json:"tls_cert_file"`
	TLSKeyFile      string   `json:"tls_key_file"`
	TLSCAFile       string   `json:"tls_ca_file"`
	TCPListenAddr   string   `json:"tcp_listen_addr"`
}

// LoggerConfig says where the daemon's log file goes. It has no rotation
// settings: the daemon only appends, and logrotate rotates
// /var/log/nextdeployd/*.log (prepare's logrotate policy, copytruncate).
type LoggerConfig struct {
	LogDir      string `json:"log_dir"`
	LogFileName string `json:"log_file_name"`
}

type ContainerInfo struct {
	Name    string   `json:"name"`
	Status  string   `json:"status"`
	Image   string   `json:"image"`
	Ports   []string `json:"ports"`
	Created string   `json:"created"`
}
