package cmd

import "testing"

// TestOwnedExplanationsAreComplete checks the explain text of plan, creds,
// destroy, status, generate-ci, inspect and upgrade-daemon: each has a name,
// a synopsis, and phases numbered 1..n in order.
func TestOwnedExplanationsAreComplete(t *testing.T) {
	explanations := map[string]*explanation{
		"plan":           planExplanation(),
		"creds":          credsExplanation(),
		"destroy":        destroyExplanation(),
		"status":         statusExplanation(),
		"generate-ci":    generateCIExplanation(),
		"inspect":        inspectExplanation(),
		"upgrade-daemon": upgradeDaemonExplanation(),
	}

	for name, expl := range explanations {
		t.Run(name, func(t *testing.T) {
			if expl.Name == "" || expl.Synopsis == "" || len(expl.Phases) == 0 {
				t.Fatalf("explanation is incomplete: %+v", expl)
			}

			for i, step := range expl.Phases {
				if step.Num != i+1 || step.Title == "" {
					t.Errorf("phase %d = {Num: %d, Title: %q}", i, step.Num, step.Title)
				}
			}
		})
	}
}
