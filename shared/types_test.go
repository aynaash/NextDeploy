package shared

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestGetCurrentTimestamp(t *testing.T) {
	beforeSec := time.Now().Unix()
	got := GetCurrentTimestamp()

	afterSec := time.Now().Unix()
	if got < beforeSec || got > afterSec {
		t.Fatalf("timestamp %d not in [%d, %d]", got, beforeSec, afterSec)
	}
}

func TestNewCommandMessage(t *testing.T) {
	cmd := CommandPayload{Name: "restart", Args: []string{"--force"}, ID: "abc", Meta: nil}

	msg, err := NewCommandMessage("agent-9", cmd)
	if err != nil {
		t.Fatal(err)
	}

	if msg.Type != TypeCommand || msg.AgentID != "agent-9" || msg.Timestamp == 0 ||
		msg.Source != "" || msg.Target != "" || msg.Signature != "" || msg.Context != nil {
		t.Fatalf("unexpected message: %+v", msg)
	}

	var decoded CommandPayload

	err = json.Unmarshal(msg.Payload, &decoded)
	if err != nil {
		t.Fatal(err)
	}

	if decoded.Name != "restart" || decoded.ID != "abc" || len(decoded.Args) != 1 {
		t.Fatalf("payload round trip: %+v", decoded)
	}

	bad := CommandPayload{Name: "x", Args: nil, ID: "y", Meta: make(chan int)}

	_, err = NewCommandMessage("a", bad)
	if err == nil {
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

	bad := StatusPayload{
		Status:  "x",
		Metrics: map[string]any{"c": make(chan int)},
		Load:    SystemLoad{CPU: 0, Memory: 0, Disk: 0},
	}

	_, err = NewStatusMessage("a", bad)
	if err == nil {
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
			wantIs:  nil,
			wantErr: "",
		},
		{name: "empty", content: "", want: map[string]string{}, wantIs: nil, wantErr: ""},
		{
			name:    "missing equals",
			content: "FOO\n",
			want:    nil,
			wantIs:  errInvalidEnvLine,
			wantErr: "invalid line in .env file: FOO",
		},
		{
			name:    "empty value",
			content: "FOO=\n",
			want:    nil,
			wantIs:  errEmptyEnvKeyOrValue,
			wantErr: "empty key or value in .env file: FOO=",
		},
		{
			name:    "empty key",
			content: " =bar\n",
			want:    nil,
			wantIs:  errEmptyEnvKeyOrValue,
			wantErr: "empty key or value in .env file:  =bar",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ParseEnvFile([]byte(test.content))
			if test.wantIs != nil {
				if !errors.Is(err, test.wantIs) {
					t.Fatalf("got %v, want %v", err, test.wantIs)
				}

				if err.Error() != test.wantErr {
					t.Fatalf("error text = %q, want %q", err.Error(), test.wantErr)
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if string(got.Raw) != test.content {
				t.Fatalf("Raw = %q", got.Raw)
			}

			if len(got.Variables) != len(test.want) {
				t.Fatalf("variables = %v, want %v", got.Variables, test.want)
			}

			for key, value := range test.want {
				if got.Variables[key] != value {
					t.Fatalf("%s = %q, want %q", key, got.Variables[key], value)
				}
			}
		})
	}
}
