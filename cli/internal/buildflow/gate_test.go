package buildflow

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/nextcompile"
)

var errFakeRCE = errors.New("fake remote code execution")

// Regression: only the Cloudflare adapter ran the CVE gate, so AWS and VPS
// shipped Next releases with remote code execution advisories.
func TestRun_GateRefusesBeforeDeploy(t *testing.T) {
	for name, cfgFor := range map[string]func() Opts{
		"vps": func() Opts {
			log, _ := testLogger()

			return opts(vpsConfig(), log)
		},
		"aws": func() Opts {
			log, _ := testLogger()

			return opts(serverlessConfig("aws", ""), log)
		},
	} {
		t.Run(name, func(t *testing.T) {
			inTempProject(t)
			writeFile(t, metadataSource, `{"app_name":"demo"}`)
			makeStandalone(t)

			fake := newFake()
			fake.judgeErr = errFakeRCE

			_, err := fake.deps().run(context.Background(), cfgFor())
			if !errors.Is(err, errFakeRCE) {
				t.Fatalf("err = %v, want the gate's refusal", err)
			}

			if len(fake.judged) != 1 || fake.judged[0] != ".next/standalone" {
				t.Errorf("judged = %v, want the standalone dir once", fake.judged)
			}
		})
	}
}

func TestRun_GateWarningsAreLoggedAndCloudflareIsSkipped(t *testing.T) {
	inTempProject(t)
	makeStandalone(t)

	fake := newFake()
	fake.judgeWarn = []string{"VULNERABLE: next 1.2.3 test banner"}
	log, buf := testLogger()

	_, err := fake.deps().run(context.Background(), opts(serverlessConfig("aws", ""), log))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(buf.String(), "VULNERABLE: next 1.2.3 test banner") {
		t.Errorf("banner not logged:\n%s", buf.String())
	}

	cf := newFake()
	cf.judgeErr = errFakeRCE

	_, err = cf.deps().run(context.Background(), opts(serverlessConfig("cloudflare", "nextserver"), log))
	if err != nil || len(cf.judged) != 0 {
		t.Errorf("cloudflare judged here (err=%v judged=%v); nextcompile.Compile owns its gate", err, cf.judged)
	}
}

func TestRun_GateRunsOnIncrementalSkip(t *testing.T) {
	inTempProject(t)
	makeStandalone(t)

	fake := newFake()
	fake.stateErr = nil
	fake.judgeErr = errFakeRCE
	log, _ := testLogger()

	_, err := fake.deps().run(context.Background(), opts(serverlessConfig("aws", ""), log))
	if !errors.Is(err, errFakeRCE) {
		t.Fatalf("err = %v, want the refusal on a cached build too", err)
	}
}

// End to end with the real gate: an installed next 16.0.10 is refused on
// both targets, 16.4.6 passes.
func TestRun_RealGateJudgesInstalledNext(t *testing.T) {
	for _, testCase := range []struct {
		version string
		refuse  bool
	}{{"16.0.10", true}, {"16.4.6", false}} {
		for _, target := range []string{"vps", "aws"} {
			t.Run(testCase.version+"/"+target, func(t *testing.T) {
				inTempProject(t)
				writeFile(t, metadataSource, `{"app_name":"demo"}`)
				makeStandalone(t)
				writeFile(t, "node_modules/next/package.json", `{"name":"next","version":"`+testCase.version+`"}`)

				fake := newFake()
				dep := fake.deps()
				dep.judgeNext = nextcompile.JudgeInstalledNext
				log, _ := testLogger()

				cfg := vpsConfig()
				if target == "aws" {
					cfg = serverlessConfig("aws", "")
				}

				_, err := dep.run(context.Background(), opts(cfg, log))
				if refused := errors.Is(err, nextcompile.ErrVulnerableRSCPackage); refused != testCase.refuse {
					t.Fatalf("err = %v, want refused=%v", err, testCase.refuse)
				}
			})
		}
	}
}
