// Package sanitizer provides security-focused sanitization functions
// to prevent common vulnerabilities like command injection, path traversal,
// and other security issues.
package sanitizer

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

// Length limits applied after sanitizing.
const (
	maxImageNameLen     = 255
	maxContainerNameLen = 64 // Docker's limit.
	maxArgumentLen      = 1024
	maxFilenameLen      = 255
)

// Character filters, compiled once.
var (
	imageNameDisallowed     = regexp.MustCompile(`[^a-zA-Z0-9_\-./:]`)
	containerNameDisallowed = regexp.MustCompile(`[^a-zA-Z0-9_.\-]`)
	shellMetachars          = regexp.MustCompile(`[;&|$()\` + "`" + `'"\t\n\r]`)
	urlDisallowed           = regexp.MustCompile(`[^a-zA-Z0-9_\-.:/?#@!$&'()*+,;=%]`)
	nonAlphanumeric         = regexp.MustCompile(`[^a-zA-Z0-9]`)
	filenameSeparators      = regexp.MustCompile(`\.\./|\.\.\\|/|\\|[:*?"<>|]`)
	filenameDisallowed      = regexp.MustCompile(`[^a-zA-Z0-9_\-.]`)
	shellCommandDisallowed  = regexp.MustCompile(`[^a-zA-Z0-9_\-./ ]`)
)

// DockerImageName sanitizes a Docker image name for use in command execution.
func DockerImageName(name string) string {
	// Remove any potentially dangerous characters.
	sanitized := imageNameDisallowed.ReplaceAllString(name, "")

	// Ensure it's not empty and has reasonable length.
	if sanitized == "" || len(sanitized) > maxImageNameLen {
		return ""
	}

	return sanitized
}

// ContainerName sanitizes a Docker container name.
func ContainerName(name string) string {
	// Container names can only contain [a-zA-Z0-9][a-zA-Z0-9_.-].
	sanitized := containerNameDisallowed.ReplaceAllString(name, "")

	// Must start with alphanumeric.
	if sanitized != "" && !unicode.IsLetter(rune(sanitized[0])) && !unicode.IsNumber(rune(sanitized[0])) {
		sanitized = "c" + sanitized
	}

	if len(sanitized) > maxContainerNameLen {
		sanitized = sanitized[:maxContainerNameLen]
	}

	return sanitized
}

// FilePath sanitizes a file path to prevent directory traversal attacks. It
// returns the absolute path when it is allowedBaseDir itself or lies inside
// it, and a *SecurityError otherwise.
func FilePath(path, allowedBaseDir string) (string, error) {
	// Clean the path to remove any ../ or ./.
	cleanPath := filepath.Clean(path)

	absPath, err := filepath.Abs(cleanPath)
	if err != nil {
		return "", fmt.Errorf("resolve path %s: %w", path, err)
	}

	absBaseDir, err := filepath.Abs(allowedBaseDir)
	if err != nil {
		return "", fmt.Errorf("resolve base dir %s: %w", allowedBaseDir, err)
	}

	if !within(absBaseDir, absPath) {
		return "", &SecurityError{Message: "path traversal attempt detected"}
	}

	return absPath, nil
}

// within reports whether the absolute path target is base or lies under it.
// It compares whole path elements, so /srv/app-evil is not inside /srv/app.
func within(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}

	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// CommandArgument sanitizes a single command line argument.
func CommandArgument(arg string) string {
	// Remove any characters that could be used for command injection.
	sanitized := shellMetachars.ReplaceAllString(arg, "")

	// Trim whitespace and limit length.
	sanitized = strings.TrimSpace(sanitized)
	if len(sanitized) > maxArgumentLen {
		sanitized = sanitized[:maxArgumentLen]
	}

	return sanitized
}

// URL sanitizes a URL for HTTP requests.
func URL(url string) string {
	// Basic URL validation - you might want to use net/url for more robust validation.
	sanitized := urlDisallowed.ReplaceAllString(url, "")

	// Ensure it starts with http:// or https://.
	if !strings.HasPrefix(sanitized, "http://") && !strings.HasPrefix(sanitized, "https://") {
		return ""
	}

	return sanitized
}

// Password sanitizes a password string (removes dangerous characters).
func Password(password string) string {
	// Remove characters that could be used for command injection.
	return shellMetachars.ReplaceAllString(password, "")
}

// Alphanumeric removes all non-alphanumeric characters.
func Alphanumeric(input string) string {
	return nonAlphanumeric.ReplaceAllString(input, "")
}

// Filename sanitizes a filename to prevent path traversal and other issues.
func Filename(filename string) string {
	// Remove directory traversal attempts and other dangerous patterns.
	sanitized := filenameSeparators.ReplaceAllString(filename, "_")

	// Remove any other potentially dangerous characters.
	sanitized = filenameDisallowed.ReplaceAllString(sanitized, "")

	// Ensure it's not empty and not too long.
	if sanitized == "" || len(sanitized) > maxFilenameLen {
		return "file"
	}

	return sanitized
}

// ShellCommand sanitizes a shell command for safe execution.
func ShellCommand(command string) string {
	// This is a very restrictive sanitizer for shell commands
	// Consider using exec.Command with individual arguments instead.
	sanitized := shellCommandDisallowed.ReplaceAllString(command, "")

	// Remove multiple spaces and trim.
	sanitized = strings.Join(strings.Fields(sanitized), " ")

	return strings.TrimSpace(sanitized)
}

// SafeExecArgs prepares arguments for exec.Command with validation.
func SafeExecArgs(command string, args []string) (safeCommand string, safeArgs []string, err error) {
	// Validate the base command.
	safeCommand = Alphanumeric(command)
	if safeCommand == "" {
		return "", nil, &SecurityError{Message: "invalid command"}
	}

	// Sanitize each argument.
	safeArgs = make([]string, len(args))
	for i, arg := range args {
		safeArgs[i] = CommandArgument(arg)
		if safeArgs[i] == "" && arg != "" {
			return "", nil, &SecurityError{Message: "invalid argument detected"}
		}
	}

	return safeCommand, safeArgs, nil
}

// SecurityError represents a security-related error.
type SecurityError struct {
	Message string
}

func (e *SecurityError) Error() string {
	return "security error: " + e.Message
}

// IsSecurityError checks if an error is a SecurityError.
func IsSecurityError(err error) bool {
	var securityError *SecurityError

	return errors.As(err, &securityError)
}
