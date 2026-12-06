package main

import (
	"go/token"
	"testing"
)

func TestJudgeNewFunc(t *testing.T) {
	base := fn{
		key: "F", name: "F", recv: "", line: 3,
		start:  token.Position{Filename: "", Offset: 0, Line: 3, Column: 1},
		end:    token.Position{Filename: "", Offset: 0, Line: 5, Column: 2},
		ignore: "", hasIgnore: false, exemptName: false,
	}

	ran := []block{{startLine: 3, startCol: 10, endLine: 5, endCol: 2, stmts: 1, count: 1}}
	idle := []block{{startLine: 3, startCol: 10, endLine: 5, endCol: 2, stmts: 1, count: 0}}

	ignoredNoReason := base
	ignoredNoReason.hasIgnore = true

	ignoredWithReason := ignoredNoReason
	ignoredWithReason.ignore = "needs a live server"

	tests := []struct {
		name        string
		fun         fn
		blocks      []block
		inProfile   bool
		wantBad     int
		wantSkipped int
	}{
		{name: "covered", fun: base, blocks: ran, inProfile: true, wantBad: 0, wantSkipped: 0},
		{name: "uncovered", fun: base, blocks: idle, inProfile: true, wantBad: 1, wantSkipped: 0},
		{name: "no statements", fun: base, blocks: nil, inProfile: true, wantBad: 0, wantSkipped: 0},
		{name: "not built", fun: base, blocks: nil, inProfile: false, wantBad: 0, wantSkipped: 1},
		{name: "ignore without reason", fun: ignoredNoReason, blocks: idle, inProfile: true, wantBad: 1, wantSkipped: 0},
		{name: "ignore with reason", fun: ignoredWithReason, blocks: idle, inProfile: true, wantBad: 0, wantSkipped: 0},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			bad, skipped := judgeNewFunc("a.go", &testCase.fun, testCase.blocks, testCase.inProfile)
			if len(bad) != testCase.wantBad || len(skipped) != testCase.wantSkipped {
				t.Errorf("judgeNewFunc() bad=%v skipped=%v, want %d/%d",
					bad, skipped, testCase.wantBad, testCase.wantSkipped)
			}
		})
	}
}
