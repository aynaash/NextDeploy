package daemon

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"

	sharedfs "github.com/aynaash/nextdeploy/v2/shared/fs"
)

const (
	// stateManagerDirPerm is the mode of the directory holding state.json.
	stateManagerDirPerm os.FileMode = 0o750
	// stateManagerFilePerm keeps state.json readable by the daemon only.
	stateManagerFilePerm os.FileMode = 0o600
)

type State struct {
	Ports map[string]int `json:"ports"` // appName -> port.
	// Fingerprint is the host runtime baseline recorded on the first deploy.
	// Re-checked each deploy to detect out-of-band host drift (glibc/Node bumps).
	Fingerprint *EnvFingerprint `json:"fingerprint,omitempty"`
}

type StateManager struct {
	path  string
	mu    sync.RWMutex
	state State
}

func NewStateManager(path string) *StateManager {
	manager := &StateManager{
		path: path,
		mu:   sync.RWMutex{},
		state: State{
			Ports:       make(map[string]int),
			Fingerprint: nil,
		},
	}

	err := manager.load()
	if err != nil {
		log.Printf("[state] Warning: failed to load state: %v", err)
	}

	return manager
}

func (sm *StateManager) Save() error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	err := os.MkdirAll(filepath.Dir(sm.path), stateManagerDirPerm)
	if err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}

	data, err := json.MarshalIndent(sm.state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}

	// Atomic: a crash mid-write must not leave a truncated state.json that
	// loses every app's port on the next start.
	err = sharedfs.WriteFileAtomic(sm.path, data, stateManagerFilePerm, sharedfs.AtomicOptions{
		TempPattern: "", Prepare: nil, Check: nil,
	})
	if err != nil {
		return fmt.Errorf("write state %s: %w", sm.path, err)
	}

	return nil
}

func (sm *StateManager) GetPort(appName string) int {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	return sm.state.Ports[appName]
}

func (sm *StateManager) SetPort(appName string, port int) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	sm.state.Ports[appName] = port
}

// GetFingerprint returns the recorded host runtime baseline, or nil if none has
// been captured yet.
func (sm *StateManager) GetFingerprint() *EnvFingerprint {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	return sm.state.Fingerprint
}

// SetFingerprint records the host runtime baseline. Caller must Save() to persist.
func (sm *StateManager) SetFingerprint(fp *EnvFingerprint) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	sm.state.Fingerprint = fp
}

func (sm *StateManager) load() error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	data, err := os.ReadFile(filepath.Clean(sm.path))
	if os.IsNotExist(err) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("read state %s: %w", sm.path, err)
	}

	err = json.Unmarshal(data, &sm.state)
	if err != nil {
		return fmt.Errorf("parse state %s: %w", sm.path, err)
	}

	// A file with "ports": null decodes to a nil map, and SetPort would
	// panic writing to it.
	if sm.state.Ports == nil {
		sm.state.Ports = make(map[string]int)
	}

	return nil
}
