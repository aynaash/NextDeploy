package cmd

import (
	"strings"
	"testing"
	"time"
)

func TestTrafficHosts(t *testing.T) {
	if got := strings.Join(trafficHosts("", "Example.com"), ","); got != "example.com,www.example.com" {
		t.Errorf("apex: %s", got)
	}

	if got := strings.Join(trafficHosts("", "www.example.com"), ","); got != "www.example.com,example.com" {
		t.Errorf("www: %s", got)
	}

	if got := strings.Join(trafficHosts(" a.com, B.com ", "x.com"), ","); got != "a.com,b.com" {
		t.Errorf("flag: %s", got)
	}
}

func TestParseSince(t *testing.T) {
	for in, want := range map[string]time.Duration{"": 24 * time.Hour, "90m": 90 * time.Minute, "7d": 168 * time.Hour} {
		got, err := parseSince(in)
		if err != nil || got != want {
			t.Errorf("%q → %v %v", in, got, err)
		}
	}

	for _, bad := range []string{"-1h", "xd", "0d", "soon"} {
		_, err := parseSince(bad)
		if err == nil {
			t.Errorf("%q should fail", bad)
		}
	}
}

func TestBuildTrafficCommandQuotesHosts(t *testing.T) {
	cmd := buildTrafficCommand(&logsTrafficRequest{
		since:    time.Hour,
		hosts:    []string{"a.com", "x.com;rm -rf /"},
		top:      5,
		follow:   false,
		noVerify: false,
		asJSON:   true,
	})
	if !strings.Contains(cmd, `'--host=a.com,x.com;rm -rf /'`) {
		t.Errorf("host arg not quoted: %s", cmd)
	}

	if !strings.HasPrefix(cmd, "sudo /usr/local/bin/nextdeployd traffic --since=1h0m0s") || !strings.HasSuffix(cmd, "--json") {
		t.Errorf("cmd = %s", cmd)
	}
}
