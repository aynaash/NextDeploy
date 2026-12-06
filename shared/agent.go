package shared

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"
)

// GenerateCommandID returns a random 128-bit hex ID for a command. If the OS
// random source fails it falls back to the current time in hex nanoseconds.
func GenerateCommandID() string {
	b := make([]byte, 16) // 128-bit ID.
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}

	return hex.EncodeToString(b)
}
