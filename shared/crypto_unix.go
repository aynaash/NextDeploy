//go:build !windows

package shared

import (
	"log"
	"runtime"
	"syscall"
	"unsafe"
)

// SecureKeyMemory locks key's pages in RAM so the OS does not swap them to
// disk. Failure is logged, not returned: it is a hardening step, not required.
func SecureKeyMemory(key []byte) {
	if len(key) == 0 {
		return
	}

	// #nosec G103
	if _, _, err := syscall.Syscall(syscall.SYS_MLOCK, uintptr(unsafe.Pointer(&key[0])), uintptr(len(key)), 0); err != 0 {
		log.Printf("Warning: failed to lock memory: %v", err)
	}
}

// ZeroKey overwrites key with zeros and unlocks the memory locked by
// SecureKeyMemory. Unlock failures are logged.
func ZeroKey(key []byte) {
	if len(key) == 0 {
		return
	}

	for i := range key {
		key[i] = 0
	}

	runtime.KeepAlive(key)

	// #nosec G103
	if _, _, err := syscall.Syscall(syscall.SYS_MUNLOCK, uintptr(unsafe.Pointer(&key[0])), uintptr(len(key)), 0); err != 0 {
		log.Printf("Warning: failed to unlock memory: %v", err)
	}
}
