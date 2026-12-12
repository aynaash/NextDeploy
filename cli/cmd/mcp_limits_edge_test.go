package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
)

// mcpLimitPing is a request whose reply proves the server kept reading.
const mcpLimitPing = `{"jsonrpc":"2.0","id":9,"method":"ping"}`

// TestMCPOversizedContentLengthIsRefused sends Content-Length values over the
// cap: each gets a parse error naming the limit, and the message after a
// fully sent oversized body is still served.
func TestMCPOversizedContentLengthIsRefused(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, input string
		wantPing    bool
	}{
		{name: "huge header, short body", wantPing: false, input: "Content-Length: 99999999999\r\n\r\n{}\n"},
		{name: "one over the cap, full body", wantPing: true, input: fmt.Sprintf("Content-Length: %d\r\n\r\n%s",
			mcpMaxLineBytes+1, strings.Repeat(" ", mcpMaxLineBytes+1)) + mcpTestFrame(mcpLimitPing)},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			replies := mcpTestServe(t, tcase.input)
			if len(replies) == 0 || replies[0].Error == nil || replies[0].Error.Code != mcpCodeParseError ||
				!strings.Contains(replies[0].Error.Message, "exceeds") {
				t.Fatalf("replies = %+v, want a size parse error first", replies)
			}

			gotPing := len(replies) == 2 && string(replies[1].ID) == "9" && replies[1].Error == nil
			if gotPing != tcase.wantPing {
				t.Errorf("replies = %+v, want ping served = %v", replies, tcase.wantPing)
			}
		})
	}
}

// TestMCPOversizedContentLengthDoesNotAllocate checks the declared length is
// never allocated up front: a 1 GiB header with a tiny body must not cost
// anything near 1 GiB.
func TestMCPOversizedContentLengthDoesNotAllocate(t *testing.T) {
	const declared = 1 << 30

	var before, after runtime.MemStats

	runtime.ReadMemStats(&before)

	replies := mcpTestServe(t, fmt.Sprintf("Content-Length: %d\r\n\r\n{}\n", declared))

	runtime.ReadMemStats(&after)

	if len(replies) != 1 || replies[0].Error == nil {
		t.Fatalf("replies = %+v, want one parse error", replies)
	}

	if grew := after.TotalAlloc - before.TotalAlloc; grew > declared/16 {
		t.Errorf("serving the header allocated %d bytes, want far below the declared %d", grew, declared)
	}
}

// TestMCPOverlongLineIsRefused sends a newline-delimited message longer than
// the cap: it is refused by size, not buffered and JSON-parsed, and the next
// line is still served.
func TestMCPOverlongLineIsRefused(t *testing.T) {
	t.Parallel()

	input := strings.Repeat("x", 3*mcpMaxLineBytes) + "\n" + mcpLimitPing + "\n"

	replies := mcpTestServe(t, input)
	if len(replies) != 2 {
		t.Fatalf("replies = %+v, want a size error and the ping reply", replies)
	}

	if replies[0].Error == nil || !strings.Contains(replies[0].Error.Message, "exceeds") {
		t.Errorf("first reply = %+v, want a size parse error", replies[0])
	}

	if string(replies[1].ID) != "9" || replies[1].Error != nil {
		t.Errorf("second reply = %+v, want the ping result", replies[1])
	}
}

// TestMCPReadLineBounds covers mcpReadLine directly: a line at the cap is
// returned whole, an overlong one is dropped through its newline, and an
// overlong final line without a newline reports EOF.
func TestMCPReadLineBounds(t *testing.T) {
	t.Parallel()

	exact := strings.Repeat("a", mcpMaxLineBytes-1) + "\n"
	reader := bufio.NewReaderSize(strings.NewReader(exact+strings.Repeat("b", mcpMaxLineBytes+5)+"\nnext\n"+
		strings.Repeat("c", mcpMaxLineBytes+1)), mcpMaxLineBytes)

	line, tooLong, err := mcpReadLine(reader)
	if string(line) != exact || tooLong || err != nil {
		t.Fatalf("exact line: len %d, tooLong %v, err %v", len(line), tooLong, err)
	}

	line, tooLong, err = mcpReadLine(reader)
	if line != nil || !tooLong || err != nil {
		t.Fatalf("overlong line: %q, tooLong %v, err %v", line, tooLong, err)
	}

	line, tooLong, err = mcpReadLine(reader)
	if string(line) != "next\n" || tooLong || err != nil {
		t.Fatalf("next line: %q, tooLong %v, err %v", line, tooLong, err)
	}

	_, tooLong, err = mcpReadLine(reader)
	if !tooLong || !errors.Is(err, io.EOF) {
		t.Fatalf("overlong tail: tooLong %v, err %v, want true and io.EOF", tooLong, err)
	}
}

func TestMCPTooLargeMsg(t *testing.T) {
	t.Parallel()

	if got := mcpTooLargeMsg(nil); !strings.HasPrefix(got, "Parse error: message exceeds") || strings.Contains(got, "skipping") {
		t.Errorf("mcpTooLargeMsg(nil) = %q", got)
	}

	if got := mcpTooLargeMsg(io.ErrUnexpectedEOF); !strings.Contains(got, "skipping its body: unexpected EOF") {
		t.Errorf("mcpTooLargeMsg(EOF) = %q", got)
	}
}
