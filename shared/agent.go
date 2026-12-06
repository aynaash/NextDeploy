package shared

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"
)

// commandIDBytes is the number of random bytes in a command ID (128 bits).
const commandIDBytes = 16

// GenerateCommandID returns a random 128-bit hex ID for a command. If the OS
// random source fails it falls back to the current time in hex nanoseconds.
func GenerateCommandID() string {
	idBytes := make([]byte, commandIDBytes)

	_, err := rand.Read(idBytes)
	if err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}

	return hex.EncodeToString(idBytes)
}
