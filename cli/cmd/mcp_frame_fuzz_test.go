package cmd

import (
	"bufio"
	"bytes"
	"io"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// mcpFrameAllocSlack is how much a framed read may allocate beyond the bytes
// it was actually sent. TotalAlloc is process-wide, so it leaves room for
// other goroutines; it is still far below the 1 GiB frames that must fail.
const mcpFrameAllocSlack = 64 << 20

// FuzzMCPReadFramedMessage feeds arbitrary Content-Length headers and bodies
// to the framed reader. An accepted message is exactly the declared bytes
// (trimmed) that followed the headers, and a frame never allocates far more
// than the input it was given: the declared length is client input.
func FuzzMCPReadFramedMessage(f *testing.F) {
	f.Add(" 2", []byte("\r\n\r\n{}"))
	f.Add(" 17", []byte("\r\nContent-Type: application/json\r\n\r\n{\"jsonrpc\":\"2.0\"}"))
	f.Add(" 500", []byte("\r\n\r\n{\"jsonrpc\":\"2.0\"}\n"))
	f.Add(" 0", []byte("\r\n\r\n"))
	f.Add(" abc", []byte("\r\n\r\n{}"))
	f.Add(" -1", []byte("\r\n\r\n{}"))
	f.Add(" 1073741824", []byte("\r\n\r\n{}"))
	f.Add(" 9223372036854775807", []byte("\r\n\r\n"))
	f.Add(" 99999999999999999999", []byte("\r\n\r\n"))

	f.Fuzz(func(t *testing.T, header string, rest []byte) {
		var out bytes.Buffer

		server := newMCPServer(&out)
		reader := bufio.NewReaderSize(bytes.NewReader(rest), mcpMaxLineBytes)

		var before, after runtime.MemStats

		runtime.ReadMemStats(&before)

		body, accepted := server.readFramedMessage(reader, []byte(mcpContentLengthHeader+header))

		runtime.ReadMemStats(&after)

		if grew := after.TotalAlloc - before.TotalAlloc; grew > uint64(len(rest))+mcpFrameAllocSlack {
			t.Fatalf("a %d-byte frame (Content-Length:%s) allocated %d bytes", len(rest), header, grew)
		}

		if !accepted {
			if !strings.Contains(out.String(), "Parse error") {
				t.Fatalf("rejected frame sent no parse error: %q", out.String())
			}

			return
		}

		declared, err := strconv.Atoi(strings.TrimSpace(header))
		if err != nil || declared <= 0 {
			t.Fatalf("accepted Content-Length:%s", header)
		}

		want := expectedFrameBody(rest, declared)
		if !bytes.Equal(body, want) {
			t.Fatalf("body = %q, want %q", body, want)
		}
	})
}

// expectedFrameBody is the trimmed body of a frame whose header lines are at
// the start of rest, read the way readFramedMessage does.
func expectedFrameBody(rest []byte, declared int) []byte {
	reader := bufio.NewReader(bytes.NewReader(rest))
	mcpSkipHeaders(reader)

	buf, err := io.ReadAll(io.LimitReader(reader, int64(declared)))
	if err != nil || len(buf) != declared {
		return nil
	}

	return bytes.TrimSpace(buf)
}

// Regression: a frame declaring 1 GiB with a two-byte body allocated the
// whole GiB before reading it.
func TestMCPReadFramedMessageDoesNotTrustContentLength(t *testing.T) {
	var out bytes.Buffer

	reader := bufio.NewReader(strings.NewReader("\r\n{}"))

	var before, after runtime.MemStats

	runtime.ReadMemStats(&before)

	_, ok := newMCPServer(&out).readFramedMessage(reader, []byte(mcpContentLengthHeader+" 1073741824"))

	runtime.ReadMemStats(&after)

	if ok {
		t.Fatal("a frame shorter than its Content-Length was accepted")
	}

	if grew := after.TotalAlloc - before.TotalAlloc; grew > mcpFrameAllocSlack {
		t.Fatalf("declaring 1 GiB allocated %d bytes", grew)
	}
}
