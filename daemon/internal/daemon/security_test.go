package daemon

import (
	"errors"
	"strconv"
	"testing"
	"time"
)

func TestNewRateLimiterIdleTTL(t *testing.T) {
	tests := []struct {
		name        string
		rate, burst float64
		want        time.Duration
	}{
		{name: "fast refill keeps the floor", rate: 10, burst: 20, want: rateLimiterMinIdleTTL},
		{name: "zero rate keeps the floor", rate: 0, burst: 20, want: rateLimiterMinIdleTTL},
		{name: "slow refill extends the TTL", rate: 0.01, burst: 10, want: 10000 * time.Second},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if got := NewRateLimiter(testCase.rate, testCase.burst).idleTTL; got != testCase.want {
				t.Errorf("idleTTL = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestRateLimiterAllowBurstThenRefill(t *testing.T) {
	limiter := NewRateLimiter(1, 2)
	clock := time.Unix(1_700_000_000, 0)
	limiter.now = func() time.Time { return clock }
	limiter.lastGC = clock

	for range 2 {
		if !limiter.Allow("client") {
			t.Fatal("burst of 2 was not allowed")
		}
	}

	if limiter.Allow("client") {
		t.Fatal("third request inside the burst window was allowed")
	}

	if !limiter.Allow("other") {
		t.Fatal("buckets must be per client")
	}

	clock = clock.Add(time.Second)

	if !limiter.Allow("client") {
		t.Fatal("one token should have refilled after a second")
	}
}

func TestReplayGuardErrors(t *testing.T) {
	guard := NewReplayGuard(time.Minute)
	nowSec := time.Now().Unix()

	tests := []struct {
		name      string
		timestamp int64
		nonce     string
		wantErr   error
	}{
		{name: "missing timestamp", timestamp: 0, nonce: "n1", wantErr: errReplayMissingTimestamp},
		{name: "missing nonce", timestamp: nowSec, nonce: "", wantErr: errReplayMissingNonce},
		{name: "too old", timestamp: nowSec - 3600, nonce: "n2", wantErr: errReplayTimestampOutside},
		{name: "too far ahead", timestamp: nowSec + 3600, nonce: "n3", wantErr: errReplayTimestampOutside},
		{name: "fresh", timestamp: nowSec, nonce: "n4", wantErr: nil},
		{name: "replayed", timestamp: nowSec, nonce: "n4", wantErr: errReplayNonceReused},
	}

	for _, testCase := range tests {
		err := guard.Check(testCase.timestamp, testCase.nonce)
		if !errors.Is(err, testCase.wantErr) {
			t.Errorf("%s: err = %v, want %v", testCase.name, err, testCase.wantErr)
		}
	}

	err := guard.Check(nowSec-3600, "n5")
	if err == nil || err.Error() != "command timestamp outside 1m0s window" {
		t.Errorf("message = %q, want the original wording", err)
	}
}

func TestReplayGuardForgetsExpiredNonces(t *testing.T) {
	guard := NewReplayGuard(time.Minute)
	guard.seen["old"] = time.Now().Add(-2 * time.Minute)

	err := guard.Check(time.Now().Unix(), "new")
	if err != nil {
		t.Fatal(err)
	}

	if _, found := guard.seen["old"]; found {
		t.Error("expired nonce was not swept")
	}
}

func TestIsIPAllowed(t *testing.T) {
	whitelist := []string{"10.0.0.0/8", "192.168.1.5", "not-a-cidr"}

	tests := []struct {
		address string
		list    []string
		want    bool
	}{
		{address: "1.2.3.4", list: nil, want: true},
		{address: "10.1.2.3", list: whitelist, want: true},
		{address: "10.1.2.3:5555", list: whitelist, want: true},
		{address: "192.168.1.5", list: whitelist, want: true},
		{address: "192.168.1.6", list: whitelist, want: false},
		{address: "garbage", list: whitelist, want: false},
	}

	for i, testCase := range tests {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			if got := IsIPAllowed(testCase.address, testCase.list); got != testCase.want {
				t.Errorf("IsIPAllowed(%q) = %v, want %v", testCase.address, got, testCase.want)
			}
		})
	}
}
