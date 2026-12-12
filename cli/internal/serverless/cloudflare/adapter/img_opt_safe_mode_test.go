package adapter

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestImgOptSafeModeOn(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		distDir string
		file    string // required-server-files.json under the written distDir; "" writes none.
		writeTo string
		want    bool
	}{
		{name: "on", distDir: "", writeTo: ".next", file: `{"config":{"experimental":{"imgOptSafeMode":true}}}`, want: true},
		{name: "off", distDir: "", writeTo: ".next", file: `{"config":{"experimental":{"imgOptSafeMode":false}}}`, want: false},
		{name: "unset", distDir: "", writeTo: ".next", file: `{"config":{"experimental":{}}}`, want: false},
		{name: "custom distDir", distDir: "build", writeTo: "build", file: `{"config":{"experimental":{"imgOptSafeMode":true}}}`, want: true},
		{name: "no file", distDir: "", writeTo: "", file: "", want: false},
		{name: "bad json", distDir: "", writeTo: ".next", file: `{"config":`, want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if test.writeTo != "" {
				writeTestFile(t, filepath.Join(dir, test.writeTo, requiredServerFilesName), test.file)
			}

			if got := imgOptSafeModeOn(dir, test.distDir); got != test.want {
				t.Errorf("imgOptSafeModeOn = %v, want %v", got, test.want)
			}
		})
	}
}

// A Cloudflare build of an app with experimental.imgOptSafeMode warns that
// the setting can't work in a Worker and that images go through Cloudflare
// Images; without it, nothing is printed.
func TestWarnImgOptSafeMode(t *testing.T) {
	t.Parallel()

	for _, enabled := range []bool{true, false} {
		dir := t.TempDir()
		value := "false"

		if enabled {
			value = "true"
		}

		writeTestFile(t, filepath.Join(dir, ".next", requiredServerFilesName),
			`{"config":{"experimental":{"imgOptSafeMode":`+value+`}}}`)

		log, buf := newCapturingLogger(t)
		warnImgOptSafeMode(log, dir, "")

		got := strings.Contains(buf.String(), "experimental.imgOptSafeMode") &&
			strings.Contains(buf.String(), "Cloudflare Images")
		if got != enabled {
			t.Errorf("imgOptSafeMode=%v: warned = %v\n%s", enabled, got, buf.String())
		}
	}
}
