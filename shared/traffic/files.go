package traffic

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// DefaultAccessLog is the file every NextDeploy site block logs to.
const DefaultAccessLog = "/var/log/caddy/access.log"

const (
	// readBufferSize is the bufio buffer for replaying whole log files.
	readBufferSize = 256 << 10
	// followChunkSize is how much Follow reads per ReadAt call.
	followChunkSize = 64 << 10
	// defaultFollowPoll is Follow's poll interval when the caller passes <= 0.
	defaultFollowPoll = 500 * time.Millisecond
)

// joinClose closes closer and joins a failure onto err, so a deferred Close
// never silently drops an error:
//
//	defer func() { err = joinClose(err, file, "close log") }()
func joinClose(err error, closer io.Closer, what string) error {
	closeErr := closer.Close()
	if closeErr != nil {
		return errors.Join(err, fmt.Errorf("%s: %w", what, closeErr))
	}

	return err
}

// rotatedLog is one logrotate sibling (access.log.N or access.log.N.gz).
type rotatedLog struct {
	path string
	n    int
}

// DiscoverLogs returns base plus its logrotate siblings (base.1, base.2.gz, …)
// oldest first, skipping rotations last written before since — every line in
// such a file is older than the window.
func DiscoverLogs(base string, since time.Time) ([]string, error) {
	matches, err := filepath.Glob(base + ".*")
	if err != nil {
		return nil, fmt.Errorf("list rotated logs of %s: %w", base, err)
	}

	rotated := rotatedSiblings(base, matches, since)

	out := make([]string, 0, len(rotated)+1)
	for _, log := range rotated {
		out = append(out, log.path)
	}

	_, statErr := os.Stat(base)

	switch {
	case statErr == nil:
		out = append(out, base)
	case len(out) == 0:
		return nil, fmt.Errorf("locate access log: %w", statErr)
	default:
		// base is missing but rotations exist (e.g. mid-rotation): use them.
	}

	return out, nil
}

// rotatedSiblings keeps the numbered rotations of base among matches that
// may hold lines newer than since, oldest (highest number) first.
func rotatedSiblings(base string, matches []string, since time.Time) []rotatedLog {
	var rotated []rotatedLog

	for _, match := range matches {
		suffix := strings.TrimSuffix(strings.TrimPrefix(match, base+"."), ".gz")

		num, err := strconv.Atoi(suffix)
		if err != nil {
			continue
		}

		if writtenBefore(match, since) {
			continue
		}

		rotated = append(rotated, rotatedLog{path: match, n: num})
	}

	slices.SortFunc(rotated, func(a, b rotatedLog) int { return cmp.Compare(b.n, a.n) })

	return rotated
}

// writtenBefore reports whether path was last modified before since. A zero
// since, or a file that cannot be stat'ed, never counts as too old.
func writtenBefore(path string, since time.Time) bool {
	if since.IsZero() {
		return false
	}

	info, err := os.Stat(path)

	return err == nil && info.ModTime().Before(since)
}

// FileSource replays a list of (optionally gzipped) Caddy JSON log files.
type FileSource struct {
	Paths       []string
	ParseErrors int64
	counting    bool
}

// Source adapts the files to traffic.Source. Parse errors are counted on the
// first pass only so they aren't double-reported.
func (f *FileSource) Source() Source {
	pass := 0

	return func(emit func(Entry) error) error {
		pass++

		f.counting = pass == 1
		for _, path := range f.Paths {
			err := f.readFile(path, emit)
			if err != nil {
				return err
			}
		}

		return nil
	}
}

func (f *FileSource) readFile(path string, emit func(Entry) error) (err error) {
	file, err := os.Open(path) // #nosec G304 — operator-chosen log path
	if err != nil {
		return fmt.Errorf("open access log: %w", err)
	}

	defer func() { err = joinClose(err, file, "close "+path) }()

	var reader io.Reader = file

	if strings.HasSuffix(path, ".gz") {
		gzReader, gzErr := gzip.NewReader(file)
		if gzErr != nil {
			return fmt.Errorf("decompress %s: %w", path, gzErr)
		}

		defer func() { err = joinClose(err, gzReader, "close gzip stream of "+path) }()

		reader = gzReader
	}

	return f.readLines(reader, emit)
}

func (f *FileSource) readLines(reader io.Reader, emit func(Entry) error) error {
	buffered := bufio.NewReaderSize(reader, readBufferSize)

	for {
		line, err := buffered.ReadBytes('\n')

		emitErr := f.handleLine(line, emit)
		if emitErr != nil {
			return emitErr
		}

		if err != nil {
			return endOfInput(err)
		}
	}
}

// handleLine parses one line and hands access entries to emit. Malformed
// lines are counted (first pass only) and skipped.
func (f *FileSource) handleLine(line []byte, emit func(Entry) error) error {
	if len(line) == 0 {
		return nil
	}

	entry, isAccess, parseErr := ParseLine(line)

	switch {
	case parseErr != nil:
		if f.counting {
			f.ParseErrors++
		}
	case isAccess:
		return emit(entry)
	default:
		// Blank line or a non-access logger's entry.
	}

	return nil
}

// endOfInput maps the error that ended a read to the caller's result: EOF is
// success, and so is a truncated .gz (rotation mid-write), whose lines up to
// the cut were still useful.
func endOfInput(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return nil
	}

	return fmt.Errorf("read access log: %w", err)
}

// Follow tails path from its end, calling emit for each new entry until ctx is
// canceled. It survives logrotate's copytruncate (file shrinks → restart at
// 0) and rename-style rotation (inode changes → reopen).
func Follow(ctx context.Context, path string, poll time.Duration, emit func(Entry) error) (err error) {
	if poll <= 0 {
		poll = defaultFollowPoll
	}

	tail := newTailer(path, emit)

	err = tail.open()
	if err != nil {
		return err
	}

	tail.offset = tail.info.Size() // start at the end: only new lines.

	defer func() { err = joinClose(err, tail, "stop following "+path) }()

	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		err = tail.poll()
		if err != nil {
			return err
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// tailer is Follow's state: the open file, how far it has been read, and
// the unterminated tail of the last read.
type tailer struct {
	path    string
	emit    func(Entry) error
	file    *os.File
	info    os.FileInfo
	offset  int64
	partial []byte
	buf     []byte
}

func newTailer(path string, emit func(Entry) error) *tailer {
	return &tailer{
		path:    path,
		emit:    emit,
		file:    nil,
		info:    nil,
		offset:  0,
		partial: nil,
		buf:     make([]byte, followChunkSize),
	}
}

// Close closes the current file, if any.
func (t *tailer) Close() error {
	if t.file == nil {
		return nil
	}

	err := t.file.Close()
	t.file = nil

	if err != nil {
		return fmt.Errorf("close %s: %w", t.path, err)
	}

	return nil
}

// open (re)opens the log and reads it from the start.
func (t *tailer) open() error {
	err := t.Close()
	if err != nil {
		return err
	}

	file, err := os.Open(t.path) // #nosec G304 — operator-chosen log path
	if err != nil {
		return fmt.Errorf("open access log: %w", err)
	}

	info, err := file.Stat()
	if err != nil {
		return errors.Join(fmt.Errorf("stat %s: %w", t.path, err), file.Close())
	}

	t.file, t.info, t.offset = file, info, 0

	return nil
}

// poll handles rotation, then emits every complete line appended since the
// last poll.
func (t *tailer) poll() error {
	err := t.checkRotation()
	if err != nil {
		return err
	}

	return t.drain()
}

// checkRotation reopens the log after rename-style rotation and rewinds after
// copytruncate. A log that is briefly missing mid-rotation is left alone. Any
// other stat failure (EACCES after a rotation changed permissions, say) is
// returned: carrying on would keep reading a stale handle forever, silently.
func (t *tailer) checkRotation() error {
	cur, statErr := os.Stat(t.path)
	if errors.Is(statErr, fs.ErrNotExist) {
		return nil // between rename and create: keep reading the open handle.
	}

	if statErr != nil {
		return fmt.Errorf("stat %s: %w", t.path, statErr)
	}

	if !os.SameFile(cur, t.info) {
		err := t.open()
		if err != nil {
			return err
		}

		t.partial = nil

		return nil
	}

	if cur.Size() < t.offset {
		t.offset = 0 // copytruncate.
		t.partial = nil
	}

	return nil
}

// drain reads from the current offset to the end of the file.
func (t *tailer) drain() error {
	for {
		read, readErr := t.file.ReadAt(t.buf, t.offset)
		if read > 0 {
			t.offset += int64(read)
			t.partial = append(t.partial, t.buf[:read]...)

			err := t.emitLines()
			if err != nil {
				return err
			}
		}

		if caughtUp(read, len(t.buf), readErr) {
			return nil
		}
	}
}

// caughtUp reports whether a ReadAt reached the end of the data for now. A
// short read or any error (io.EOF included) ends this poll; the next poll
// retries from the same offset.
func caughtUp(read, size int, readErr error) bool {
	return readErr != nil || read < size
}

// emitLines hands every complete line in partial to emit, keeping the
// unterminated remainder for the next read.
func (t *tailer) emitLines() error {
	for {
		newline := bytes.IndexByte(t.partial, '\n')
		if newline < 0 {
			return nil
		}

		line := t.partial[:newline+1]
		t.partial = t.partial[newline+1:]

		entry, isAccess, parseErr := ParseLine(line)
		if parseErr != nil || !isAccess {
			continue
		}

		err := t.emit(entry)
		if err != nil {
			return err
		}
	}
}
