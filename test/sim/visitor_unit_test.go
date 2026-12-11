//go:build sim

package sim

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

var errDial = errors.New("dial refused")

func TestUnit_Classify(t *testing.T) {
	t.Parallel()

	notFoundAction := http.Header{}
	notFoundAction.Set(headerActionNF, "1")

	for _, testCase := range []struct {
		name string
		kind string
		resp response
		err  error
		want Class
	}{
		{"transport error", KindChunk, response{status: 0, header: nil, body: ""}, errDial, ClassConnError},
		{"chunk 200", KindChunk, response{status: 200, header: nil, body: ""}, nil, ClassOK},
		{"chunk 404", KindChunk, response{status: 404, header: nil, body: ""}, nil, ClassChunk404},
		{"chunk 502", KindChunk, response{status: 502, header: nil, body: ""}, nil, Class5xx},
		{"page 404 is not a chunk-404", KindPage, response{status: 404, header: nil, body: ""}, nil, ClassOther},
		{"action not found", KindAction, response{status: 400, header: notFoundAction, body: ""}, nil, ClassActionNotFound},
		{"action 500", KindAction, response{status: 500, header: notFoundAction, body: ""}, nil, Class5xx},
		{"rsc same release", KindRSC, response{status: 200, header: nil, body: "x sim-release:n y"}, nil, ClassOK},
		{"rsc other release", KindRSC, response{status: 200, header: nil, body: "sim-release:n1"}, nil, ClassRSCMismatch},
		{"banned", KindPage, response{status: 403, header: nil, body: ""}, nil, ClassOther},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if testCase.resp.header == nil {
				testCase.resp.header = http.Header{}
			}

			got := classify(testCase.kind, testCase.resp, testCase.err, "n")
			if got != testCase.want {
				t.Errorf("classify = %s, want %s", got, testCase.want)
			}
		})
	}
}

func TestUnit_ChunkURLs(t *testing.T) {
	t.Parallel()

	body := `<script src="/_next/static/chunks/a1.js"></script>` +
		`"static/chunks/b2.js" "/_next/static/chunks/a1.js" static/css/c3.css`

	got := chunkURLs(body)
	want := []string{"/_next/static/chunks/a1.js", "/_next/static/chunks/b2.js", "/_next/static/css/c3.css"}

	if !slices.Equal(got, want) {
		t.Errorf("chunkURLs = %v, want %v", got, want)
	}
}

func TestUnit_MixedWindow(t *testing.T) {
	t.Parallel()

	base := time.Now()
	releases := map[string]ReleaseSeen{
		"n":  {First: base, Last: base.Add(3 * time.Second), Count: 10},
		"n1": {First: base.Add(2 * time.Second), Last: base.Add(9 * time.Second), Count: 10},
	}

	if got := mixedWindow(releases); got != 1000 {
		t.Errorf("mixedWindow = %v ms, want 1000", got)
	}

	releases["n1"] = ReleaseSeen{First: base.Add(4 * time.Second), Last: base.Add(9 * time.Second), Count: 1}

	if got := mixedWindow(releases); got != 0 {
		t.Errorf("mixedWindow without overlap = %v ms, want 0", got)
	}
}

func TestUnit_HAProxyConfig(t *testing.T) {
	t.Parallel()

	cfg := haproxyConfig([]*Node{{
		Name: "web-01", Container: "ndsim-web-01", PublicIP: "198.51.100.11",
		CFIP: "", SSHAddr: "", HTTPSAddr: "",
	}})

	for _, want := range []string{"option forwardfor", "server web-01 198.51.100.11:443 check", "sni str(sim.internal)"} {
		if !strings.Contains(cfg, want) {
			t.Errorf("haproxy config missing %q:\n%s", want, cfg)
		}
	}
}
