package main

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestRevalidateMessage_Unmarshal(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		wantTag  string
		wantPath string
		wantErr  bool
	}{
		{name: "tag and path", body: `{"tag":"post-1","path":"/blog/x"}`, wantTag: "post-1", wantPath: "/blog/x", wantErr: false},
		{name: "path only", body: `{"path":"/about"}`, wantTag: "", wantPath: "/about", wantErr: false},
		{name: "tag only", body: `{"tag":"home"}`, wantTag: "home", wantPath: "", wantErr: false},
		{name: "empty object", body: `{}`, wantTag: "", wantPath: "", wantErr: false},
		{name: "malformed", body: `{not json`, wantTag: "", wantPath: "", wantErr: true},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			var msg RevalidateMessage

			err := json.Unmarshal([]byte(testCase.body), &msg)
			if (err != nil) != testCase.wantErr {
				t.Fatalf("Unmarshal(%q) err = %v, wantErr %v", testCase.body, err, testCase.wantErr)
			}

			if testCase.wantErr {
				return
			}

			if msg.Tag != testCase.wantTag {
				t.Errorf("Tag = %q, want %q", msg.Tag, testCase.wantTag)
			}

			if msg.Path != testCase.wantPath {
				t.Errorf("Path = %q, want %q", msg.Path, testCase.wantPath)
			}
		})
	}
}

func TestTagPathMap_Unmarshal(t *testing.T) {
	body := `{"tags":{"t":["/a","/b"]},"intervals":{"t":60}}`

	var parsed TagPathMap

	err := json.Unmarshal([]byte(body), &parsed)
	if err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	if got := parsed.Tags["t"]; len(got) != 2 || got[0] != "/a" || got[1] != "/b" {
		t.Errorf(`Tags["t"] = %v, want ["/a" "/b"]`, got)
	}

	if parsed.Intervals["t"] != 60 {
		t.Errorf(`Intervals["t"] = %d, want 60`, parsed.Intervals["t"])
	}
}

func TestCollectPaths(t *testing.T) {
	tests := []struct {
		name   string
		bodies []string
		tagMap TagPathMap
		want   []string // compared as a set (sorted).
	}{
		{
			name:   "single path",
			bodies: []string{`{"path":"/a"}`},
			tagMap: emptyTagMap(),
			want:   []string{"/a"},
		},
		{
			name:   "tag expands",
			bodies: []string{`{"tag":"t"}`},
			tagMap: tagMapOf(map[string][]string{"t": {"/x", "/y"}}),
			want:   []string{"/x", "/y"},
		},
		{
			name:   "path and tag union",
			bodies: []string{`{"path":"/a","tag":"t"}`},
			tagMap: tagMapOf(map[string][]string{"t": {"/x"}}),
			want:   []string{"/a", "/x"},
		},
		{
			name:   "dedupe across records",
			bodies: []string{`{"path":"/a"}`, `{"path":"/a"}`},
			tagMap: emptyTagMap(),
			want:   []string{"/a"},
		},
		{
			name:   "dedupe path vs tag overlap",
			bodies: []string{`{"path":"/x","tag":"t"}`},
			tagMap: tagMapOf(map[string][]string{"t": {"/x"}}),
			want:   []string{"/x"},
		},
		{
			name:   "unknown tag",
			bodies: []string{`{"tag":"missing"}`},
			tagMap: tagMapOf(map[string][]string{"t": {"/x"}}),
			want:   []string{},
		},
		{
			name:   "nil tag map ignores tag without panic",
			bodies: []string{`{"tag":"t","path":"/a"}`},
			tagMap: emptyTagMap(), // Tags nil.
			want:   []string{"/a"},
		},
		{
			name:   "malformed record skipped",
			bodies: []string{`{bad`, `{"path":"/a"}`},
			tagMap: emptyTagMap(),
			want:   []string{"/a"},
		},
		{
			name:   "empty batch",
			bodies: []string{},
			tagMap: emptyTagMap(),
			want:   []string{},
		},
		{
			// CloudFront rejects the whole invalidation for one path without a
			// leading slash, and SQS would redeliver the batch until the
			// dead-letter limit, so the good paths would never be cleared.
			name:   "path without leading slash dropped",
			bodies: []string{`{"path":"blog/a"}`, `{"path":"/b","tag":"t"}`},
			tagMap: tagMapOf(map[string][]string{"t": {"x", "/y"}}),
			want:   []string{"/b", "/y"},
		},
		{
			name:   "empty path string ignored",
			bodies: []string{`{"path":""}`},
			tagMap: emptyTagMap(),
			want:   []string{},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			got := collectPaths(testCase.bodies, testCase.tagMap)
			// Map iteration order is random — compare as sets.
			slices.Sort(got)

			want := append([]string(nil), testCase.want...)
			slices.Sort(want)

			if len(got) != len(want) {
				t.Fatalf("collectPaths = %v, want %v", got, want)
			}

			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("collectPaths = %v, want %v", got, want)
				}
			}
		})
	}
}

func emptyTagMap() TagPathMap {
	return TagPathMap{Tags: nil, Intervals: nil}
}

func tagMapOf(tags map[string][]string) TagPathMap {
	return TagPathMap{Tags: tags, Intervals: nil}
}
