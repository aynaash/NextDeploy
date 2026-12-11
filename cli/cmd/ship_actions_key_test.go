package cmd

import (
	"bytes"
	"encoding/base64"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// actionsKeyOneServerYAML is a VPS app on one server.
const actionsKeyOneServerYAML = `version: "1"
app:
  name: shop
  port: 3000
servers:
  - name: web-01
    host: 203.0.113.11
    username: deploy
`

const (
	actionsKeyOtherFixture = "QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVowMTIzNDU="
	actionsKeyListCmd      = "--action=list"
	actionsKeyGetCmd       = "--action=get"
	actionsKeySetCmd       = "--action=set"
)

var errActionsKeyTest = errors.New("exit status 1")

// actionsKeySessions are servers whose secret stores hold the given key
// value ("" for none).
func actionsKeySessions(values map[string]string) map[string]*fakeSSHSession {
	sessions := map[string]*fakeSSHSession{}

	for name, value := range values {
		session := fleetTestSession(name, fleetTestReleaseOld)
		session.replies[actionsKeyListCmd] = "DATABASE_URL\n"

		if value != "" {
			session.replies[actionsKeyListCmd] = "DATABASE_URL\n" + fleet.ActionsKeyEnv + "\n"
			session.replies[actionsKeyGetCmd] = value + "\n"
		}

		sessions[name] = session
	}

	return sessions
}

// pinTest is a ship run in a project, with its config and output.
type pinTest struct {
	run     *shipRun
	cfg     *config.NextDeployConfig
	logBuf  *bytes.Buffer
	jsonBuf *bytes.Buffer
}

// pinTestRun is a ship run in a project with yaml, with the key unset (and
// restored after the test, since pinActionsKey exports it).
func pinTestRun(t *testing.T, yaml string, sessions map[string]*fakeSSHSession) pinTest {
	t.Helper()
	chdirWithNextDeployYAML(t, yaml)
	t.Setenv(fleet.ActionsKeyEnv, "")

	cfg := loadTestConfig(t)
	run, logBuf, jsonBuf := shipTestRunWith(shipTestJSONOptions())
	run.openSSH = fleetTestDeps(t, sessions).openSSH

	return pinTest{run: run, cfg: cfg, logBuf: logBuf, jsonBuf: jsonBuf}
}

// storedValues are the values written over stdin to each session.
func storedValues(sessions map[string]*fakeSSHSession) map[string][]string {
	out := map[string][]string{}

	for name, session := range sessions {
		if len(session.stdins) > 0 {
			out[name] = session.stdins
		}
	}

	return out
}

func TestPlanActionsKey(t *testing.T) {
	t.Parallel()

	generated := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, actionsKeyBytes))
	readFailure := actionsKeyRead{server: "web-03", value: "", present: false, err: errActionsKeyTest}
	have := func(name, value string) actionsKeyRead {
		return actionsKeyRead{server: name, value: value, present: true, err: nil}
	}
	none := func(name string) actionsKeyRead {
		return actionsKeyRead{server: name, value: "", present: false, err: nil}
	}

	cases := []struct {
		name     string
		reads    []actionsKeyRead
		generate bool
		want     actionsKeyPlan
		warns    bool
		err      error
	}{
		{
			name: "nothing anywhere: generate for every server", reads: []actionsKeyRead{none("web-01"), none("web-02")},
			generate: true, warns: false, err: nil,
			want: actionsKeyPlan{
				value: generated, source: actionsKeyGenerated, writeTo: []string{"web-01", "web-02"}, warning: "",
			},
		},
		{
			name: "one server has it: copy it to the others", reads: []actionsKeyRead{none("web-01"), have("web-02", "K")},
			generate: true, warns: false, err: nil,
			want: actionsKeyPlan{value: "K", source: actionsKeyFromServer, writeTo: []string{"web-01"}, warning: ""},
		},
		{
			name: "everyone agrees", reads: []actionsKeyRead{have("web-01", "K"), have("web-02", "K")},
			generate: true, warns: false, err: nil,
			want: actionsKeyPlan{value: "K", source: actionsKeyFromServer, writeTo: nil, warning: ""},
		},
		{
			name: "two keys: refuse", reads: []actionsKeyRead{have("web-01", "K"), have("web-02", "L")},
			generate: true, warns: false, err: errActionsKeysDiffer,
			want: actionsKeyPlan{value: "", source: actionsKeyNone, writeTo: nil, warning: ""},
		},
		{
			name: "unreadable and nothing found: never generate", reads: []actionsKeyRead{none("web-01"), readFailure},
			generate: true, warns: true, err: nil,
			want: actionsKeyPlan{value: "", source: actionsKeyNone, writeTo: nil, warning: ""},
		},
		{
			name: "unreadable but one key found: use it", reads: []actionsKeyRead{have("web-01", "K"), readFailure},
			generate: true, warns: true, err: nil,
			want: actionsKeyPlan{value: "K", source: actionsKeyFromServer, writeTo: nil, warning: ""},
		},
		{
			name: "one server of several: no new key", reads: []actionsKeyRead{none("web-01")},
			generate: false, warns: true, err: nil,
			want: actionsKeyPlan{value: "", source: actionsKeyNone, writeTo: nil, warning: ""},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got, err := planActionsKey(testCase.reads, testCase.generate, bytes.NewReader(bytes.Repeat([]byte{7}, 64)))
			if !errors.Is(err, testCase.err) {
				t.Fatalf("err = %v, want %v", err, testCase.err)
			}

			if (got.warning != "") != testCase.warns {
				t.Errorf("warning = %q, want one: %v", got.warning, testCase.warns)
			}

			got.warning = ""
			if testCase.err == nil && !reflect.DeepEqual(got, testCase.want) {
				t.Errorf("plan = %+v\nwant %+v", got, testCase.want)
			}
		})
	}
}

func TestNewActionsKeyIsAValidAES256Key(t *testing.T) {
	t.Parallel()

	key, err := newActionsKey(bytes.NewReader(bytes.Repeat([]byte{1}, actionsKeyBytes)))
	if err != nil || fleet.ValidateActionsKey(key) != nil {
		t.Fatalf("newActionsKey = %q, %v", key, err)
	}

	_, err = newActionsKey(bytes.NewReader([]byte{1, 2}))
	if err == nil {
		t.Error("a short random source must fail")
	}
}

func TestPinActionsKeyGeneratesOneForANewApp(t *testing.T) {
	sessions := actionsKeySessions(map[string]string{"web-01": ""})
	pt := pinTestRun(t, actionsKeyOneServerYAML, sessions)
	run, cfg := pt.run, pt.cfg
	logBuf := pt.logBuf

	err := run.pinActionsKey(t.Context(), cfg)
	if err != nil {
		t.Fatalf("pinActionsKey = %v\n%s", err, logBuf.String())
	}

	key := os.Getenv(fleet.ActionsKeyEnv)
	if fleet.ValidateActionsKey(key) != nil {
		t.Fatalf("the build environment has no valid key: %q", key)
	}

	stored := storedValues(sessions)
	if !reflect.DeepEqual(stored, map[string][]string{"web-01": {key}}) {
		t.Errorf("stored = %v, want the exported key on web-01", stored)
	}

	if !strings.Contains(strings.Join(sessions["web-01"].commands, "\n"), actionsKeySetCmd) {
		t.Errorf("no set command: %q", sessions["web-01"].commands)
	}

	log := logBuf.String()
	if run.rep.ActionsKey != actionsKeyGenerated || !strings.Contains(log, "changes them once") {
		t.Errorf("actions_key = %q\nlog: %s", run.rep.ActionsKey, log)
	}

	if strings.Contains(log, key) {
		t.Error("the key must never be logged")
	}
}

func TestPinActionsKeyReusesAndSpreadsTheServersKey(t *testing.T) {
	sessions := actionsKeySessions(map[string]string{"web-01": "", "web-02": actionsKeyFixture, "web-03": ""})
	pt := pinTestRun(t, fleetTestYAML, sessions)
	run, cfg := pt.run, pt.cfg
	logBuf := pt.logBuf
	run.opts.all = true

	err := run.pinActionsKey(t.Context(), cfg)
	if err != nil {
		t.Fatalf("pinActionsKey = %v\n%s", err, logBuf.String())
	}

	if got := os.Getenv(fleet.ActionsKeyEnv); got != actionsKeyFixture {
		t.Errorf("exported %q, want the servers' key", got)
	}

	want := map[string][]string{"web-01": {actionsKeyFixture}, "web-03": {actionsKeyFixture}}
	if got := storedValues(sessions); !reflect.DeepEqual(got, want) {
		t.Errorf("stored = %v, want %v", got, want)
	}

	if run.rep.ActionsKey != actionsKeyFromServer {
		t.Errorf("actions_key = %q", run.rep.ActionsKey)
	}
}

func TestPinActionsKeySkipsServersThePreflightSkipped(t *testing.T) {
	sessions := actionsKeySessions(map[string]string{"web-01": "", "web-03": ""})
	pt := pinTestRun(t, fleetTestYAML, sessions)
	run, cfg := pt.run, pt.cfg
	logBuf := pt.logBuf
	run.opts.all, run.opts.allowPartial = true, true

	nodes := []*sshNode{
		newSSHNode("web-01", "shop", nil), newSSHNode("web-02", "shop", nil), newSSHNode("web-03", "shop", nil),
	}
	plan := &fleet.Plan{App: "shop", Tarball: "", ReleaseID: "", BatchSize: 1, OnFailure: "", AllowPartial: true, Traffic: nil, DrainWait: 0, Sleep: nil}
	run.rep.Fleet = fleet.NewReport(asFleetNodes(nodes), plan)
	run.rep.Fleet.Nodes[1].Skipped = true

	err := run.pinActionsKey(t.Context(), cfg)
	if err != nil || run.rep.ActionsKey != actionsKeyGenerated {
		t.Fatalf("pinActionsKey = %v, actions_key %q\n%s", err, run.rep.ActionsKey, logBuf.String())
	}

	if got := storedValues(sessions); len(got) != 2 || got["web-01"] == nil || got["web-03"] == nil {
		t.Errorf("stored = %v, want web-01 and web-03", got)
	}
}

func TestPinActionsKeyRefusesTwoKeys(t *testing.T) {
	sessions := actionsKeySessions(map[string]string{
		"web-01": actionsKeyFixture, "web-02": actionsKeyOtherFixture, "web-03": actionsKeyFixture,
	})
	pt := pinTestRun(t, fleetTestYAML, sessions)
	run, cfg := pt.run, pt.cfg
	jsonBuf := pt.jsonBuf
	run.opts.all = true

	wantExitCode(t, run.pinActionsKey(t.Context(), cfg), 1)

	rep := decodeShipReport(t, jsonBuf)
	if rep.Stage != "config" || !strings.Contains(rep.Error, "different") {
		t.Errorf("stage %q, error %q", rep.Stage, rep.Error)
	}

	if strings.Contains(rep.Error, actionsKeyFixture) || len(storedValues(sessions)) != 0 {
		t.Error("nothing may be written, and no value shown")
	}
}

func TestPinActionsKeyLeavesOneServerOfAFleetAlone(t *testing.T) {
	sessions := actionsKeySessions(map[string]string{"web-01": "", "web-02": "", "web-03": ""})
	pt := pinTestRun(t, fleetTestYAML, sessions)
	run, cfg := pt.run, pt.cfg
	logBuf := pt.logBuf
	run.opts.server = "web-02"

	err := run.pinActionsKey(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	if run.rep.ActionsKey != actionsKeyNone || os.Getenv(fleet.ActionsKeyEnv) != "" ||
		len(storedValues(sessions)) != 0 || !strings.Contains(logBuf.String(), "ship --all") {
		t.Errorf("actions_key %q, stored %v\nlog: %s", run.rep.ActionsKey, storedValues(sessions), logBuf.String())
	}

	for _, name := range []string{"web-01", "web-03"} {
		if len(sessions[name].commands) != 0 {
			t.Errorf("%s was contacted: %q", name, sessions[name].commands)
		}
	}
}

func TestPinActionsKeyFromTheEnvironmentWins(t *testing.T) {
	pt := pinTestRun(t, actionsKeyOneServerYAML, map[string]*fakeSSHSession{})
	run, cfg := pt.run, pt.cfg
	logBuf := pt.logBuf

	t.Setenv(fleet.ActionsKeyEnv, actionsKeyFixture)

	err := run.pinActionsKey(t.Context(), cfg)
	if err != nil || run.rep.ActionsKey != actionsKeyFromEnv {
		t.Fatalf("pinActionsKey = %v, actions_key %q\n%s", err, run.rep.ActionsKey, logBuf.String())
	}

	t.Setenv(fleet.ActionsKeyEnv, "not base64!")
	wantExitCode(t, run.pinActionsKey(t.Context(), cfg), 1)
}

func TestPinActionsKeyBuildsUnpinnedWhenTheServerCantSay(t *testing.T) {
	cases := map[string]func(*fakeSSHSession){
		"list fails":          func(s *fakeSSHSession) { s.failOn = map[string]error{actionsKeyListCmd: errActionsKeyTest} },
		"stored key unusable": func(s *fakeSSHSession) { s.replies[actionsKeyGetCmd] = "c2hvcnQ=\n" },
	}

	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			sessions := actionsKeySessions(map[string]string{"web-01": actionsKeyFixture})
			breakIt(sessions["web-01"])

			pt := pinTestRun(t, actionsKeyOneServerYAML, sessions)
			run, cfg := pt.run, pt.cfg
			logBuf := pt.logBuf

			err := run.pinActionsKey(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}

			log := logBuf.String()
			if run.rep.ActionsKey != actionsKeyNone || len(storedValues(sessions)) != 0 ||
				!strings.Contains(log, "could not read the key on web-01") || strings.Contains(log, "c2hvcnQ=") {
				t.Errorf("actions_key %q\nlog: %s", run.rep.ActionsKey, log)
			}
		})
	}
}

func TestPinActionsKeyFailsWhenTheKeyCantBeStored(t *testing.T) {
	sessions := actionsKeySessions(map[string]string{"web-01": ""})
	sessions["web-01"].failOn = map[string]error{actionsKeySetCmd: errActionsKeyTest}
	pt := pinTestRun(t, actionsKeyOneServerYAML, sessions)
	run, cfg := pt.run, pt.cfg
	jsonBuf := pt.jsonBuf

	wantExitCode(t, run.pinActionsKey(t.Context(), cfg), 1)

	if rep := decodeShipReport(t, jsonBuf); rep.Stage != "connect" || !strings.Contains(rep.Error, "Nothing was deployed") {
		t.Errorf("stage %q, error %q", rep.Stage, rep.Error)
	}

	if os.Getenv(fleet.ActionsKeyEnv) != "" {
		t.Error("a key that was not stored must not be built in")
	}
}

func TestPinActionsKeyIgnoresServerless(t *testing.T) {
	pt := pinTestRun(t, remoteTestCloudflareYAML, map[string]*fakeSSHSession{})
	run, cfg := pt.run, pt.cfg

	err := run.pinActionsKey(t.Context(), cfg)
	if err != nil || run.rep.ActionsKey != "" || os.Getenv(fleet.ActionsKeyEnv) != "" {
		t.Fatalf("pinActionsKey = %v, actions_key %q", err, run.rep.ActionsKey)
	}
}
