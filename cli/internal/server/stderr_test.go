package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func TestTailBufferKeepsLastBytes(t *testing.T) {
	tail := &tailBuffer{buf: nil, limit: 8}

	steps := []struct {
		name  string
		write string
		want  string
	}{
		{name: "under limit", write: "abc", want: "abc"},
		// Growing past the limit across several writes keeps the tail.
		{name: "across writes", write: "defghijk", want: "defghijk"},
		// A single write larger than the limit is truncated from the front.
		{name: "oversized write", write: "0123456789", want: "23456789"},
	}

	for _, step := range steps {
		_, err := tail.Write([]byte(step.write))
		if err != nil {
			t.Fatalf("%s: Write: %v", step.name, err)
		}

		if got := tail.String(); got != step.want {
			t.Errorf("%s = %q, want %q", step.name, got, step.want)
		}
	}
}

func TestTailBufferReportsFullWriteLength(t *testing.T) {
	// io.Copy treats a short write as an error, so Write must report len(p)
	// even when it retains less.
	tail := &tailBuffer{buf: nil, limit: 4}

	written, err := tail.Write([]byte("hello world"))
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	if written != len("hello world") {
		t.Errorf("written = %d, want %d", written, len("hello world"))
	}
}

func TestTailBufferBoundedUnderStreaming(t *testing.T) {
	tail := &tailBuffer{buf: nil, limit: stderrTailLimit}

	line := strings.Repeat("x", 512) + "\n"
	for range 1000 {
		_, err := tail.Write([]byte(line))
		if err != nil {
			t.Fatalf("Write: %v", err)
		}
	}

	if len(tail.buf) > stderrTailLimit {
		t.Errorf("buffer grew to %d bytes, limit %d", len(tail.buf), stderrTailLimit)
	}
}

func TestContextReaderStopsCopyWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var dst bytes.Buffer

	_, err := io.Copy(&dst, contextReader{ctxErr: ctx.Err, reader: strings.NewReader("archive")})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("copy error = %v, want context.Canceled", err)
	}

	if dst.Len() != 0 {
		t.Errorf("copied %d bytes after cancellation", dst.Len())
	}
}

func TestCloseOnContextCancellationClosesConnection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	closed := make(chan struct{})

	stopWatcher := closeOnContextCancellation(ctx, 0, func() error {
		close(closed)

		return nil
	})
	defer stopWatcher()

	cancel()

	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("connection was not closed after context cancellation")
	}
}

func TestUploadPercent(t *testing.T) {
	if got := uploadPercent(5, 20); got != 25 {
		t.Errorf("uploadPercent(5, 20) = %v, want 25", got)
	}

	if got := uploadPercent(5, 0); got != 0 {
		t.Errorf("uploadPercent(5, 0) = %v, want 0", got)
	}
}
