package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

const (
	// statusMissingAppNameMessage is the reply when a status or logs command
	// carries no appName.
	statusMissingAppNameMessage = "missing 'appName' argument"
	// statusDataKeyStatus is the Response.Data key the CLI reads the state from.
	statusDataKeyStatus = "status"
	// statusAppNotDeployedMessage tells the CLI's logs command there is no
	// unit to follow; cli/cmd/logs.go matches it exactly.
	statusAppNotDeployedMessage = "APP_NOT_DEPLOYED"

	systemdStateActive     = "active"
	systemdStateActivating = "activating"
	systemdStateFailed     = "failed"

	statusBytesPerMegabyte = 1024 * 1024
	// systemdPropertyFields is NAME and VALUE in a `systemctl show` line.
	systemdPropertyFields = 2
)

var errNoAppServices = errors.New("no services found for app")

func (ch *CommandHandler) handleStatus(args map[string]any) wire.Response {
	appName, failure := requireStatusAppName(args)
	if failure != nil {
		return *failure
	}

	serviceName, err := ch.findActiveService(appName)
	if err != nil {
		return ch.undeployedStatusResponse(appName)
	}

	out, err := ch.processManager.runCommand(context.Background(), resolveTool("systemctl"),
		"show", serviceName, "--property=ActiveState,MainPID,MemoryCurrent,SubState")
	if err != nil {
		return statusFailureResponse(fmt.Sprintf("failed to get service status: %v", err))
	}

	return ch.withLockdownWarnings(serviceStatusResponse(parseProps(string(out))))
}

// withLockdownWarnings adds a "Warning:" line for each app a Cloudflare-only
// firewall may cut off. Status still succeeds: the DNS may be proxied.
func (ch *CommandHandler) withLockdownWarnings(resp wire.Response) wire.Response {
	if ch.lockdownWarnings == nil {
		return resp
	}

	warnings := ch.lockdownWarnings()
	if len(warnings) == 0 {
		return resp
	}

	for _, warning := range warnings {
		resp.Message += "\nWarning: " + warning
	}

	if data, ok := resp.Data.(map[string]any); ok {
		data["warnings"] = warnings
	}

	return resp
}

func (ch *CommandHandler) findActiveService(appName string) (string, error) {
	services, err := ch.processManager.FindAppServices(appName)
	if err != nil {
		return "", err
	}

	if len(services) == 0 {
		return "", fmt.Errorf("%w %s", errNoAppServices, appName)
	}

	// Sort to find the latest timestamped service.
	slices.Sort(services)

	// Search for the first one that is active or activating (checking from latest to oldest).
	for _, service := range slices.Backward(services) {
		state := ch.systemdUnitState(context.Background(), service)
		if state == systemdStateActive || state == systemdStateActivating {
			return service, nil
		}
	}

	// If none are active, return the most recent one.
	return services[len(services)-1], nil
}

func (ch *CommandHandler) handleLogs(args map[string]any) wire.Response {
	appName, failure := requireStatusAppName(args)
	if failure != nil {
		return *failure
	}

	serviceName, err := ch.findActiveService(appName)
	if err != nil {
		return wire.Response{Success: true, Message: statusAppNotDeployedMessage, Data: nil}
	}

	return wire.Response{
		Success: true,
		Message: serviceName,
		Data:    nil,
	}
}

// systemdUnitState is `systemctl is-active` for one unit. is-active exits
// non-zero for every state but active while still printing the state, so the
// output is used whenever there is any.
func (ch *CommandHandler) systemdUnitState(ctx context.Context, unit string) string {
	out, err := ch.processManager.runCommand(ctx, resolveTool("systemctl"), "is-active", unit)
	if err != nil && len(out) == 0 {
		return ""
	}

	return strings.TrimSpace(string(out))
}

// requireStatusAppName reads and validates the appName argument. On failure
// it returns the response to send instead.
func requireStatusAppName(args map[string]any) (string, *wire.Response) {
	appName, ok := StringArg(args, "appName")
	if !ok {
		failure := statusFailureResponse(statusMissingAppNameMessage)

		return "", &failure
	}

	err := validateAppName(appName)
	if err != nil {
		failure := statusFailureResponse(err.Error())

		return "", &failure
	}

	return appName, nil
}

func statusFailureResponse(message string) wire.Response {
	return wire.Response{Success: false, Message: message, Data: nil}
}

// undeployedStatusResponse tells "destroyed" (no app directory) apart from
// "never deployed" when an app has no systemd unit.
func (ch *CommandHandler) undeployedStatusResponse(appName string) wire.Response {
	_, statErr := os.Stat(filepath.Join(ch.dirs().apps, appName))
	if os.IsNotExist(statErr) {
		return wire.Response{
			Success: true,
			Message: "Status: Decommissioned\nThe application has been destroyed and all resources decommissioned.",
			Data: map[string]any{
				statusDataKeyStatus: "Decommissioned",
			},
		}
	}

	return statusFailureResponse(fmt.Sprintf(
		"Application '%s' has not been deployed yet. Please run 'nextdeploy ship' first.", appName))
}

// serviceStatusResponse turns `systemctl show` properties into the status
// reply the CLI prints.
func serviceStatusResponse(props map[string]string) wire.Response {
	status := describeActiveState(props["ActiveState"])

	pid := props["MainPID"]
	if pid == "0" {
		pid = "N/A"
	}

	memory := formatMemoryCurrent(props["MemoryCurrent"])

	return wire.Response{
		Success: true,
		Message: fmt.Sprintf("Status: %s\nPID: %s\nMemory: %s", status, pid, memory),
		Data: map[string]any{
			statusDataKeyStatus: status,
			"pid":               pid,
			"memory":            memory,
		},
	}
}

// describeActiveState maps systemd's ActiveState to the label users see.
func describeActiveState(activeState string) string {
	switch activeState {
	case systemdStateActive:
		return "Online"
	case systemdStateFailed:
		return "Failed"
	case systemdStateActivating:
		return "Starting..."
	default:
		return "Offline"
	}
}

// formatMemoryCurrent renders systemd's MemoryCurrent (bytes) as megabytes.
// Unset or unparsable values read as zero.
func formatMemoryCurrent(raw string) string {
	if raw == "[not set]" || raw == "0" || raw == "" {
		return "0MB"
	}

	var bytes int64

	_, err := fmt.Sscanf(raw, "%d", &bytes)
	if err != nil {
		bytes = 0
	}

	return fmt.Sprintf("%.2fMB", float64(bytes)/statusBytesPerMegabyte)
}

func parseProps(input string) map[string]string {
	props := make(map[string]string)

	lines := strings.SplitSeq(input, "\n")
	for line := range lines {
		parts := strings.SplitN(line, "=", systemdPropertyFields)
		if len(parts) == systemdPropertyFields {
			props[parts[0]] = parts[1]
		}
	}

	return props
}
