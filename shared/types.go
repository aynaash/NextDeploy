// Package shared holds the core system logic shared by the CLI and daemon.
package shared

import (
	"crypto/ecdh"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// AgentType names which NextDeploy component sent or should receive a message.
type AgentType string

// Known agent types.
const (
	AgentDaemon    AgentType = "daemon"
	AgentCLI       AgentType = "cli"
	AgentDashboard AgentType = "dashboard"
)

// MessageType is the kind of an AgentMessage.
type MessageType string

// Message types carried in AgentMessage.Type.
const (
	TypeCommand         MessageType = "command"
	TypeCommandResponse MessageType = "command_response"
	TypeStatus          MessageType = "status"
	TypeResponse        MessageType = "response"
	TypeEvent           MessageType = "event"
	TypeLog             MessageType = "log"
	TypeError           MessageType = "error"
	TypeAuth            MessageType = "auth"
	TypeStatusAck       MessageType = "status_ack"
	TypeAuthResponse    MessageType = "auth_response"
)

// AgentMessage is the wire envelope exchanged between agents. Payload holds
// one of the *Payload types, JSON-encoded.
type AgentMessage struct {
	Source    AgentType         `json:"source"`
	Target    AgentType         `json:"target"`
	Type      MessageType       `json:"type"`
	Payload   json.RawMessage   `json:"payload"`
	Timestamp int64             `json:"timestamp"`
	AgentID   string            `json:"agent_id"`
	Signature string            `json:"signature,omitempty"`
	Context   map[string]string `json:"context,omitempty"`
}

// CommandPayload asks an agent to run a named command.
type CommandPayload struct {
	Name string   `json:"name"`
	Args []string `json:"args,omitempty"`
	ID   string   `json:"id"`
	Meta any      `json:"meta,omitempty"`
}

// StatusPayload reports an agent's health and load.
type StatusPayload struct {
	Status  string         `json:"status"`
	Metrics map[string]any `json:"metrics,omitempty"`
	Load    SystemLoad     `json:"load"`
}

// SystemLoad is CPU, memory and disk utilization.
type SystemLoad struct {
	CPU    float64 `json:"cpu"`
	Memory float64 `json:"memory"`
	Disk   float64 `json:"disk"`
}

// AuthPayload authenticates an agent connection.
type AuthPayload struct {
	Token    string `json:"token"`
	Version  string `json:"version"`
	Hostname string `json:"hostname,omitempty"`
}

// EventPayload carries a typed event.
type EventPayload struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}

// ErrorPayload reports an error to the other side.
type ErrorPayload struct {
	Message string `json:"message"`
	Code    int    `json:"code,omitempty"`
	Details string `json:"details,omitempty"`
}

// GetCurrentTimestamp returns the current Unix time in seconds.
func GetCurrentTimestamp() int64 {
	return time.Now().Unix()
}

// NewCommandMessage wraps command in a TypeCommand AgentMessage from agentID.
func NewCommandMessage(agentID string, command CommandPayload) (AgentMessage, error) {
	payload, err := json.Marshal(command)
	if err != nil {
		return AgentMessage{}, fmt.Errorf("marshal command payload: %w", err)
	}

	return AgentMessage{
		Source:    "",
		Target:    "",
		Type:      TypeCommand,
		Payload:   payload,
		Timestamp: GetCurrentTimestamp(),
		AgentID:   agentID,
		Signature: "",
		Context:   nil,
	}, nil
}

// NewStatusMessage wraps status in a TypeStatus AgentMessage from agentID.
func NewStatusMessage(agentID string, status StatusPayload) (AgentMessage, error) {
	payload, err := json.Marshal(status)
	if err != nil {
		return AgentMessage{}, fmt.Errorf("marshal status payload: %w", err)
	}

	return AgentMessage{
		Source:    "",
		Target:    "",
		Type:      TypeStatus,
		Payload:   payload,
		Timestamp: GetCurrentTimestamp(),
		AgentID:   agentID,
		Signature: "",
		Context:   nil,
	}, nil
}

// EncryptedEnv is an encrypted set of environment variables plus the key
// material needed to decrypt it.
type EncryptedEnv struct {
	KeyID        string            `json:"key_id"`
	EnvBlob      string            `json:"env_blob"`
	Variables    map[string]string `json:"variables"`
	Nonce        string            `json:"nonce"`
	Timestamp    time.Time         `json:"timestamp"`
	CLIPublicKey string            `json:"cli_public_key"`
}

// Identity roles, from most to least privileged.
const (
	RoleOwner    = "owner"
	RoleAdmin    = "admin"
	RoleDeployer = "deployer"
	RoleReader   = "reader"
)

// Identity is a trusted user key and the role it was granted.
type Identity struct {
	Fingerprint string    `json:"fingerprint"`
	PublicKey   string    `json:"public_key"`
	SignPublic  string    `json:"sign_public"`
	Role        string    `json:"role"`
	Email       string    `json:"email"`
	AddedBy     string    `json:"added_by"`
	CreatedAt   time.Time `json:"created_at"`
}

// Envelope is a payload with its signature.
type Envelope struct {
	Payload   []byte `json:"payload"`
	Signature string `json:"signature"`
}

// PublicKeyResponse returns an agent's public keys.
type PublicKeyResponse struct {
	KeyID      string `json:"key_id"`
	PublicKey  string `json:"public_key"`
	SignPublic string `json:"sign_public"`
}

// TrustedKey is a peer key that has been accepted as trusted.
type TrustedKey struct {
	KeyID       string          `json:"key_id"`
	PublicKey   *ecdh.PublicKey `json:"public_key"`
	SignPublic  string          `json:"sign_public"`
	Fingerprint string          `json:"fingerprint"`
}

// TrustStore is the set of trusted keys and identities.
type TrustStore struct {
	Keys       []TrustedKey `json:"keys"`
	Identities []Identity   `json:"identities"`
}

// AuditLogEntry records one signed, security-relevant action.
type AuditLogEntry struct {
	Action    string    `json:"action"`
	Actor     string    `json:"actor"`
	Target    string    `json:"target"`
	Timestamp time.Time `json:"timestamp"`
	Signature string    `json:"signature"`
	IP        string    `json:"ip,omitempty"`
	Message   string    `json:"message"`
	Client    string    `json:"client_id"`
}

var (
	errInvalidEnvLine     = errors.New("invalid line in .env file")
	errEmptyEnvKeyOrValue = errors.New("empty key or value in .env file")
)

// EnvFile is a parsed .env file and its raw bytes.
type EnvFile struct {
	Variables map[string]string
	Raw       []byte
}

// envLineParts is the number of pieces a KEY=VALUE line splits into.
const envLineParts = 2

// ParseEnvFile parses KEY=VALUE lines, skipping blank lines and # comments.
// Lines without "=" or with an empty key or value are an error.
func ParseEnvFile(content []byte) (*EnvFile, error) {
	variables := make(map[string]string)

	lines := strings.SplitSeq(string(content), "\n")
	for line := range lines {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		parts := strings.SplitN(line, "=", envLineParts)
		if len(parts) != envLineParts {
			SharedLogger.Error("Invalid line in .env file: %s", line)

			return nil, fmt.Errorf("%w: %s", errInvalidEnvLine, line)
		}

		key := strings.TrimSpace(parts[0])

		value := strings.TrimSpace(parts[1])
		if key == "" || value == "" {
			SharedLogger.Error("Empty key or value in .env file: %s", line)

			return nil, fmt.Errorf("%w: %s", errEmptyEnvKeyOrValue, line)
		}

		variables[key] = value
	}

	return &EnvFile{
		Variables: variables,
		Raw:       content,
	}, nil
}
