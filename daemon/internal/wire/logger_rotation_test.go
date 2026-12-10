package wire_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

// Regression (D22): LoggerConfig.MaxFileSize/MaxBackups and
// DaemonConfig.LogMaxSize/LogMaxBackups promised in-process log rotation
// (the daemon set 10 MiB and 5 backups), but SetupLogger only ever appends.
// Rotation is logrotate's job (prepare's /etc/logrotate.d/nextdeployd,
// copytruncate), so no config type may carry a rotation knob that nothing
// reads.
func TestNoUnusedLogRotationSettings(t *testing.T) {
	t.Parallel()

	for _, typ := range []reflect.Type{reflect.TypeFor[wire.LoggerConfig](), reflect.TypeFor[wire.DaemonConfig]()} {
		for field := range typ.Fields() {
			name := strings.ToLower(field.Name)
			if strings.Contains(name, "maxsize") || strings.Contains(name, "maxfilesize") ||
				strings.Contains(name, "maxbackups") {
				t.Errorf("%s.%s is a log rotation setting nothing reads", typ.Name(), field.Name)
			}
		}
	}
}
