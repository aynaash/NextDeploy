package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

const sidecarPortFile = "sidecar.port"

const (
	// sidecarStateDirPerm is the mode of the app and release state dirs.
	sidecarStateDirPerm os.FileMode = 0o750
	// sidecarPortFilePerm is the mode of the persisted sidecar port file.
	sidecarPortFilePerm os.FileMode = 0o600
	// sidecarMaxPort is the highest valid TCP port.
	sidecarMaxPort = 65535
	// sidecarReadHeaderTimeout bounds how long a client may take to send headers.
	sidecarReadHeaderTimeout = 10 * time.Second
	// sidecarIdleTimeout closes keep-alive connections Caddy stops using.
	sidecarIdleTimeout = 120 * time.Second
	// sidecarShutdownTimeout bounds a graceful sidecar shutdown.
	sidecarShutdownTimeout = 5 * time.Second
)

var (
	errSidecarMetaRequired   = errors.New("sidecar metadata is required")
	errSidecarPortInvalid    = errors.New("invalid sidecar port")
	errSidecarListenerNotTCP = errors.New("sidecar listener is not TCP")
)

type SidecarManager struct {
	mu        sync.Mutex
	instances map[string]*managedSidecar
	appsRoot  string
	logger    *log.Logger
}

type managedSidecar struct {
	appName string
	release string
	port    int
	server  *http.Server
	handler atomic.Pointer[SidecarHandler]
}

// NewSidecarManager returns a manager over the daemon's apps directory.
func NewSidecarManager() *SidecarManager {
	return newSidecarManagerAt(defaultAppsDir)
}

// newSidecarManagerAt returns a manager over appsRoot; tests pass a temp dir.
func newSidecarManagerAt(appsRoot string) *SidecarManager {
	return &SidecarManager{
		mu:        sync.Mutex{},
		instances: make(map[string]*managedSidecar),
		appsRoot:  appsRoot,
		logger:    log.Default(),
	}
}

func (sm *SidecarManager) SetLogger(logger *log.Logger) {
	if logger == nil {
		logger = log.Default()
	}

	sm.logger = logger
}

// Upsert starts appName's sidecar for releaseDir, or hot-swaps the route table
// of the one already running, and returns the port it listens on.
func (sm *SidecarManager) Upsert(
	appName, releaseDir, sharedStaticDir string,
	nodePort int,
	meta *nextcore.NextCorePayload,
) (int, error) {
	err := validateAppName(appName)
	if err != nil {
		return 0, err
	}

	if meta == nil {
		return 0, errSidecarMetaRequired
	}

	release, err := filepath.Abs(releaseDir)
	if err != nil {
		return 0, fmt.Errorf("resolve sidecar release directory: %w", err)
	}

	imageCacheDir := filepath.Join(sm.appsRoot, appName, "cache", "images", filepath.Base(release))

	handler, err := NewSidecarHandler(release, sharedStaticDir, imageCacheDir, nodePort, meta)
	if err != nil {
		return 0, err
	}

	handler.logger = sm.logger

	key := sidecarInstanceKey(appName, release)

	sm.mu.Lock()
	defer sm.mu.Unlock()

	if existing, found := sm.instances[key]; found {
		old := existing.handler.Swap(handler)
		if old != nil {
			old.Close()
		}

		sm.logger.Printf("[gosidecar] hot-swapped route table for %s on 127.0.0.1:%d -> node 127.0.0.1:%d",
			appName, existing.port, nodePort)

		return existing.port, nil
	}

	return sm.startInstanceLocked(key, appName, release, handler, nodePort)
}

func (sm *SidecarManager) Stop(appName string) error {
	sm.mu.Lock()

	var stopped []*managedSidecar

	for key, instance := range sm.instances {
		if instance.appName == appName {
			stopped = append(stopped, instance)

			delete(sm.instances, key)
		}
	}
	sm.mu.Unlock()

	var errs []error

	for _, instance := range stopped {
		err := sm.stopInstance(instance)
		if err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (sm *SidecarManager) StopRelease(appName, releaseDir string) error {
	release, err := filepath.Abs(releaseDir)
	if err != nil {
		return fmt.Errorf("resolve sidecar release directory: %w", err)
	}

	key := sidecarInstanceKey(appName, release)

	sm.mu.Lock()

	instance, found := sm.instances[key]
	if found {
		delete(sm.instances, key)
	}
	sm.mu.Unlock()

	if !found {
		return nil
	}

	return sm.stopInstance(instance)
}

func (sm *SidecarManager) Shutdown() {
	sm.mu.Lock()

	instances := make([]*managedSidecar, 0, len(sm.instances))
	for key, instance := range sm.instances {
		instances = append(instances, instance)
		delete(sm.instances, key)
	}
	sm.mu.Unlock()

	for _, instance := range instances {
		err := instance.shutdown()
		if err != nil {
			sm.logger.Printf("[gosidecar] shutdown %s release %s: %v", instance.appName, instance.release, err)
		}
	}
}

// startInstanceLocked binds a listener (reusing the release's persisted port
// when there is one), records the instance and starts serving. sm.mu is held.
func (sm *SidecarManager) startInstanceLocked(
	key, appName, release string, handler *SidecarHandler, nodePort int,
) (int, error) {
	// The app directory already exists: Upsert's NewSidecarHandler created
	// the image cache under it.
	portPath := filepath.Join(release, ".nextdeploy", sidecarPortFile)

	err := os.MkdirAll(filepath.Dir(portPath), sidecarStateDirPerm)
	if err != nil {
		return 0, fmt.Errorf("create release sidecar state directory: %w", err)
	}

	listener, port, err := sm.listenSidecar(appName, portPath)
	if err != nil {
		return 0, err
	}

	err = writeSidecarPort(portPath, port)
	if err != nil {
		return 0, errors.Join(err, closeSidecarListener(listener))
	}

	instance := newManagedSidecar(appName, release, port, handler)
	sm.instances[key] = instance

	go sm.serveInstance(key, instance, listener, nodePort)

	return port, nil
}

// serveInstance runs instance's server until it is shut down. A listener
// failure drops the instance so the next Upsert starts a fresh one.
func (sm *SidecarManager) serveInstance(key string, instance *managedSidecar, listener net.Listener, nodePort int) {
	sm.logger.Printf("[gosidecar] started in-daemon sidecar for %s on 127.0.0.1:%d (node=127.0.0.1:%d)",
		instance.appName, instance.port, nodePort)

	err := instance.server.Serve(listener)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		sm.logger.Printf("[gosidecar] listener error for %s: %v", instance.appName, err)
		sm.removeFailedInstance(key, instance)
	}
}

func (sm *SidecarManager) removeFailedInstance(key string, failed *managedSidecar) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	if sm.instances[key] == failed {
		delete(sm.instances, key)
	}
}

func (sm *SidecarManager) stopInstance(instance *managedSidecar) error {
	err := instance.shutdown()
	if err != nil {
		return fmt.Errorf("shut down sidecar for %s release %s: %w", instance.appName, instance.release, err)
	}

	sm.logger.Printf("[gosidecar] stopped sidecar for %s release %s (port %d)",
		instance.appName, instance.release, instance.port)

	return nil
}

// newManagedSidecar wires an instance whose server routes through the
// instance's swappable handler.
func newManagedSidecar(appName, release string, port int, handler *SidecarHandler) *managedSidecar {
	instance := &managedSidecar{
		appName: appName,
		release: release,
		port:    port,
		server:  nil,
		handler: atomic.Pointer[SidecarHandler]{},
	}
	instance.handler.Store(handler)
	instance.server = &http.Server{
		Handler:           instance,
		ReadHeaderTimeout: sidecarReadHeaderTimeout,
		IdleTimeout:       sidecarIdleTimeout,
	}

	return instance
}

// ServeHTTP answers the health probe itself and hands everything else to the
// current route table.
func (instance *managedSidecar) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	if req.URL.Path == sidecarHealthURI {
		writer.WriteHeader(http.StatusOK)

		return
	}

	if handler := instance.handler.Load(); handler != nil {
		handler.ServeHTTP(writer, req)

		return
	}

	http.Error(writer, "sidecar initializing", http.StatusServiceUnavailable)
}

// shutdown gracefully stops the server, then releases the route table.
func (instance *managedSidecar) shutdown() error {
	ctx, cancel := context.WithTimeout(context.Background(), sidecarShutdownTimeout)
	defer cancel()

	err := instance.server.Shutdown(ctx)
	if handler := instance.handler.Load(); handler != nil {
		handler.Close()
	}

	if err != nil {
		return fmt.Errorf("shut down sidecar server: %w", err)
	}

	return nil
}

func sidecarInstanceKey(appName, releaseDir string) string {
	return appName + "\x00" + filepath.Clean(releaseDir)
}

// listenSidecar binds loopback on the port recorded at portPath, or on a
// fresh port when none is recorded yet, and returns the bound port. When the
// recorded port is in use by something else it binds a fresh port instead and
// logs the move; every Upsert caller renders Caddy from the returned port, so
// the route follows the sidecar to its new listener.
func (sm *SidecarManager) listenSidecar(appName, portPath string) (listener net.Listener, port int, err error) {
	persisted, err := readSidecarPort(portPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, 0, err
	}

	if err == nil {
		listener, port, err = bindSidecar(fmt.Sprintf("127.0.0.1:%d", persisted))
		if !errors.Is(err, syscall.EADDRINUSE) {
			return listener, port, err
		}
	}

	listener, port, err = bindSidecar("127.0.0.1:0")
	if err != nil {
		return nil, 0, err
	}

	if persisted != 0 {
		sm.logger.Printf("[gosidecar] persisted port %d for %s is taken; moved to %d", persisted, appName, port)
	}

	return listener, port, nil
}

// bindSidecar listens on address over TCP and returns the bound port.
func bindSidecar(address string) (listener net.Listener, port int, err error) {
	var config net.ListenConfig

	listener, err = config.Listen(context.Background(), "tcp", address)
	if err != nil {
		return nil, 0, fmt.Errorf("bind sidecar listener at %s: %w", address, err)
	}

	tcpAddr, isTCP := listener.Addr().(*net.TCPAddr)
	if !isTCP {
		return nil, 0, errors.Join(errSidecarListenerNotTCP, closeSidecarListener(listener))
	}

	return listener, tcpAddr.Port, nil
}

// closeSidecarListener closes a listener that will not be served.
func closeSidecarListener(listener net.Listener) error {
	err := listener.Close()
	if err != nil {
		return fmt.Errorf("close sidecar listener: %w", err)
	}

	return nil
}

func readSidecarPort(path string) (int, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return 0, fmt.Errorf("read sidecar port: %w", err)
	}

	port, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || port < 1 || port > sidecarMaxPort {
		return 0, fmt.Errorf("%w in %s", errSidecarPortInvalid, path)
	}

	return port, nil
}

func writeSidecarPort(path string, port int) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".sidecar-port-*")
	if err != nil {
		return fmt.Errorf("create sidecar port file: %w", err)
	}

	tmpPath := tmp.Name()

	defer func() {
		// After a successful rename the temp name is gone; that is expected.
		removeErr := os.Remove(tmpPath)
		if removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove sidecar port temp file: %w", removeErr))
		}
	}()

	err = writeSidecarPortTemp(tmp, port)
	if err != nil {
		return err
	}

	err = os.Rename(tmpPath, path)
	if err != nil {
		return fmt.Errorf("persist sidecar port: %w", err)
	}

	return nil
}

// writeSidecarPortTemp sets the mode, writes and syncs port, and closes tmp.
func writeSidecarPortTemp(tmp *os.File, port int) error {
	err := tmp.Chmod(sidecarPortFilePerm)
	if err != nil {
		return errors.Join(fmt.Errorf("set sidecar port file permissions: %w", err), tmp.Close())
	}

	_, err = fmt.Fprintf(tmp, "%d\n", port)
	if err != nil {
		return errors.Join(fmt.Errorf("write sidecar port file: %w", err), tmp.Close())
	}

	err = tmp.Sync()
	if err != nil {
		return errors.Join(fmt.Errorf("sync sidecar port file: %w", err), tmp.Close())
	}

	err = tmp.Close()
	if err != nil {
		return fmt.Errorf("close sidecar port file: %w", err)
	}

	return nil
}
