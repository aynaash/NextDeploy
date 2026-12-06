package cloudflare

import (
	"errors"
	"net/http"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6"
)

// slicePager is an in-memory cfListAutoPager.
type slicePager struct {
	items []string
	pos   int
	err   error
}

func (s *slicePager) Next() bool {
	if s.pos >= len(s.items) {
		return false
	}

	s.pos++

	return true
}

func (s *slicePager) Current() string { return s.items[s.pos-1] }

func (s *slicePager) Err() error { return s.err }

var errPagerTestTransport = errors.New("connection reset")

func TestFindIDInCFListPager(t *testing.T) {
	matchName := func(want string) func(string) (string, bool) {
		return func(item string) (string, bool) { return "id-" + item, item == want }
	}

	cases := []struct {
		name    string
		pager   *slicePager
		want    string
		wantErr error
	}{
		{
			name:    "found",
			pager:   &slicePager{items: []string{"a", "b"}, pos: 0, err: nil},
			want:    "id-b",
			wantErr: nil,
		},
		{
			name:    "absent",
			pager:   &slicePager{items: []string{"a"}, pos: 0, err: nil},
			want:    "",
			wantErr: nil,
		},
		{
			name:    "404 means absent",
			pager:   &slicePager{items: nil, pos: 0, err: &cloudflare.Error{StatusCode: http.StatusNotFound}},
			want:    "",
			wantErr: nil,
		},
		{
			name:    "other errors are returned",
			pager:   &slicePager{items: nil, pos: 0, err: errPagerTestTransport},
			want:    "",
			wantErr: errPagerTestTransport,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := findIDInCFListPager[string](testCase.pager, matchName("b"))
			if got != testCase.want {
				t.Errorf("id = %q, want %q", got, testCase.want)
			}

			if testCase.wantErr == nil && err != nil {
				t.Errorf("unexpected error %v", err)
			}

			if testCase.wantErr != nil && !errors.Is(err, testCase.wantErr) {
				t.Errorf("err = %v, want wrapping %v", err, testCase.wantErr)
			}
		})
	}
}
