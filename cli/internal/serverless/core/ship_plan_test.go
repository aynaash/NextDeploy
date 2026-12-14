package core

import "testing"

func TestNameDiffChanges(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		diff NameDiff
		want bool
	}{
		{"nothing", NameDiff{Added: nil, Removed: nil, Unchanged: []string{"A"}, RemovedAction: RemovedDelete, Known: true, Note: ""}, false},
		{"added", NameDiff{Added: []string{"A"}, Removed: nil, Unchanged: nil, RemovedAction: RemovedKeep, Known: true, Note: ""}, true},
		{"removed and kept", NameDiff{Added: nil, Removed: []string{"A"}, Unchanged: nil, RemovedAction: RemovedKeep, Known: true, Note: ""}, false},
		{"removed and deleted", NameDiff{Added: nil, Removed: []string{"A"}, Unchanged: nil, RemovedAction: RemovedDelete, Known: true, Note: ""}, true},
	}

	for _, testCase := range cases {
		if got := testCase.diff.Changes(); got != testCase.want {
			t.Errorf("%s: Changes() = %v, want %v", testCase.name, got, testCase.want)
		}
	}
}
