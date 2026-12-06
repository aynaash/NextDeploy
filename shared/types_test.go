package shared

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestGetCurrentTimestamp(t *testing.T) {
	before := time.Now().Unix()
	got := GetCurrentTimestamp()

	after := time.Now().Unix()
	if got < before || got > after {
		t.Fatalf("timestamp %d not in [%d, %d]", got, before, after)
	}
}

func TestNewCommandMessage(t *testing.T) {
	cmd := CommandPayload{Name: "restart", Args: []string{"--force"}, ID: "abc", Meta: nil}

	msg, err := NewCommandMessage("agent-9", cmd)
	if err != nil {
		t.Fatal(err)
	}

	if msg.Type != TypeCommand || msg.AgentID != "agent-9" || msg.Timestamp == 0 {
		t.Fatalf("unexpected message: %+v", msg)
	}

	var decoded CommandPayload
	if err := json.Unmarshal(msg.Payload, &decoded); err != nil {
		t.Fatal(err)
	}

	if decoded.Name != "restart" || decoded.ID != "abc" || len(decoded.Args) != 1 {
		t.Fatalf("payload round trip: %+v", decoded)
	}

	bad := CommandPayload{Name: "x", Args: nil, ID: "y", Meta: make(chan int)}
	if _, err := NewCommandMessage("a", bad); err == nil {
		t.Fatal("expected marshal error")
	}
}

func TestNewStatusMessage(t *testing.T) {
	status := StatusPayload{
		Status:  "ok",
		Metrics: map[string]any{"uptime": 5},
		Load:    SystemLoad{CPU: 0.5, Memory: 0.25, Disk: 0.75},
	}

	msg, err := NewStatusMessage("agent-1", status)
	if err != nil {
		t.Fatal(err)
	}

	if msg.Type != TypeStatus {
		t.Fatalf("type = %q", msg.Type)
	}
	// The wire format is part of the CLI<->daemon contract.
	want := `{"status":"ok","metrics":{"uptime":5},"load":{"cpu":0.5,"memory":0.25,"disk":0.75}}`
	if string(msg.Payload) != want {
		t.Fatalf("payload = %s, want %s", msg.Payload, want)
	}

	bad := StatusPayload{Status: "x", Metrics: map[string]any{"c": make(chan int)}, Load: SystemLoad{}}
	if _, err := NewStatusMessage("a", bad); err == nil {
		t.Fatal("expected marshal error")
	}
}

func TestParseEnvFile(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    map[string]string
		wantIs  error
		wantErr string
	}{
		{
			name:    "valid with comments and blanks",
			content: "# comment\nFOO=bar\n\n BAZ = qux \nURL=http://x/?a=b\n",
			want:    map[string]string{"FOO": "bar", "BAZ": "qux", "URL": "http://x/?a=b"},
		},
		{name: "empty", content: "", want: map[string]string{}},
		{
			name:    "missing equals",
			content: "FOO\n",
			wantIs:  errInvalidEnvLine,
			wantErr: "invalid line in .env file: FOO",
		},
		{
			name:    "empty value",
			content: "FOO=\n",
			wantIs:  errEmptyEnvKeyOrValue,
			wantErr: "empty key or value in .env file: FOO=",
		},
		{
			name:    "empty key",
			content: " =bar\n",
			wantIs:  errEmptyEnvKeyOrValue,
			wantErr: "empty key or value in .env file:  =bar",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseEnvFile([]byte(tc.content))
			if tc.wantIs != nil {
				if !errors.Is(err, tc.wantIs) {
					t.Fatalf("got %v, want %v", err, tc.wantIs)
				}

				if err.Error() != tc.wantErr {
					t.Fatalf("error text = %q, want %q", err.Error(), tc.wantErr)
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if string(got.Raw) != tc.content {
				t.Fatalf("Raw = %q", got.Raw)
			}

			if len(got.Variables) != len(tc.want) {
				t.Fatalf("variables = %v, want %v", got.Variables, tc.want)
			}

			for key, value := range tc.want {
				if got.Variables[key] != value {
					t.Fatalf("%s = %q, want %q", key, got.Variables[key], value)
				}
			}
		})
	}
}
