package shared

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func testMessageKey() []byte { return bytes.Repeat([]byte{3}, SharedKeySize) }

func TestEncryptDecryptMessage_RoundTrip(t *testing.T) {
	payload := map[string]string{"hello": "world"}

	data, err := EncryptMessage(testMessageKey(), 42, payload)
	if err != nil {
		t.Fatalf("EncryptMessage: %v", err)
	}

	var envelope SecureMessage

	err = json.Unmarshal(data, &envelope)
	if err != nil {
		t.Fatalf("envelope is not JSON: %v", err)
	}

	if len(envelope.IV) != NonceSize || len(envelope.Tag) != 16 || envelope.Sequence != 42 {
		t.Fatalf("unexpected envelope: %+v", envelope)
	}

	plaintext, seq, err := DecryptMessage(testMessageKey(), data)
	if err != nil {
		t.Fatalf("DecryptMessage: %v", err)
	}

	if seq != 42 || string(plaintext) != `{"hello":"world"}` {
		t.Fatalf("got seq=%d plaintext=%s", seq, plaintext)
	}
}

func TestEncryptMessage_Errors(t *testing.T) {
	_, err := EncryptMessage(testMessageKey(), 1, make(chan int))
	if err == nil {
		t.Fatal("expected marshal error for a channel payload")
	}

	_, err = EncryptMessage([]byte("short"), 1, "x")
	if err == nil {
		t.Fatal("expected cipher error for a bad key")
	}
}

// sealedMessage returns a valid encrypted envelope stamped at stamp.
func sealedMessage(t *testing.T, stamp time.Time) SecureMessage {
	t.Helper()

	data, err := EncryptMessage(testMessageKey(), 7, "payload")
	if err != nil {
		t.Fatal(err)
	}

	var msg SecureMessage

	err = json.Unmarshal(data, &msg)
	if err != nil {
		t.Fatal(err)
	}

	msg.Timestamp = stamp.Unix()

	return msg
}

func TestDecryptMessageAt(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)

	encode := func(msg *SecureMessage) []byte {
		t.Helper()

		data, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}

		return data
	}

	fresh := sealedMessage(t, now)
	stale := sealedMessage(t, now.Add(-maxMessageAge-time.Second))
	edge := sealedMessage(t, now.Add(-maxMessageAge))
	badIV := sealedMessage(t, now)
	badIV.IV = []byte("short")
	badTag := sealedMessage(t, now)
	badTag.Tag = make([]byte, len(badTag.Tag))

	tests := []struct {
		name    string
		key     []byte
		data    []byte
		wantErr bool
		wantIs  error
	}{
		{name: "fresh", key: testMessageKey(), data: encode(&fresh), wantErr: false, wantIs: nil},
		{name: "exactly max age", key: testMessageKey(), data: encode(&edge), wantErr: false, wantIs: nil},
		{name: "too old", key: testMessageKey(), data: encode(&stale), wantErr: true, wantIs: errMessageTooOld},
		{name: "not json", key: testMessageKey(), data: []byte("nope"), wantErr: true, wantIs: nil},
		{name: "bad key", key: []byte("short"), data: encode(&fresh), wantErr: true, wantIs: nil},
		{name: "bad nonce length", key: testMessageKey(), data: encode(&badIV), wantErr: true, wantIs: errBadNonceLength},
		{name: "tampered tag", key: testMessageKey(), data: encode(&badTag), wantErr: true, wantIs: nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plaintext, seq, err := decryptMessageAt(test.key, test.data, now)
			if test.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}

				if test.wantIs != nil && !errors.Is(err, test.wantIs) {
					t.Fatalf("got %v, want %v", err, test.wantIs)
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if seq != 7 || string(plaintext) != `"payload"` {
				t.Fatalf("got seq=%d plaintext=%s", seq, plaintext)
			}
		})
	}
}
