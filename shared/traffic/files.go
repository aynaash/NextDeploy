package traffic

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DefaultAccessLog is the file every NextDeploy site block logs to.
const DefaultAccessLog = "/var/log/caddy/access.log"

// DiscoverLogs returns base plus its logrotate siblings (base.1, base.2.gz, …)
// oldest first, skipping rotations last written before since — every line in
// such a file is older than the window.
func DiscoverLogs(base string, since time.Time) ([]string, error) {
	matches, err := filepath.Glob(base + ".*")
	if err != nil {
		return nil, err
	}

	type rotated struct {
		path string
		n    int
	}

	var rs []rotated

	for _, m := range matches {
		suffix := strings.TrimSuffix(strings.TrimPrefix(m, base+"."), ".gz")

		n, err := strconv.Atoi(suffix)
		if err != nil {
			continue
		}

		if !since.IsZero() {
			if info, err := os.Stat(m); err == nil && info.ModTime().Before(since) {
				continue
			}
		}

		rs = append(rs, rotated{m, n})
	}

	sort.Slice(rs, func(i, j int) bool { return rs[i].n > rs[j].n })

	out := make([]string, 0, len(rs)+1)
	for _, r := range rs {
		out = append(out, r.path)
	}

	if _, err := os.Stat(base); err == nil {
		out = append(out, base)
	} else if len(out) == 0 {
		return nil, err
	}

	return out, nil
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

	return func(fn func(Entry) error) error {
		pass++

		f.counting = pass == 1
		for _, p := range f.Paths {
			err := f.readFile(p, fn)
			if err != nil {
				return err
			}
		}

		return nil
	}
}

func (f *FileSource) readFile(path string, fn func(Entry) error) error {
	file, err := os.Open(path) // #nosec G304 — operator-chosen log path
	if err != nil {
		return err
	}
	defer file.Close()

	var r io.Reader = file
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(file)
		if err != nil {
			return err
		}
		defer gz.Close()

		r = gz
	}

	return f.readLines(r, fn)
}

func (f *FileSource) readLines(r io.Reader, fn func(Entry) error) error {
	br := bufio.NewReaderSize(r, 256*1024)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			e, ok, perr := ParseLine(line)
			if perr != nil {
				if f.counting {
					f.ParseErrors++
				}
			} else if ok {
				ferr := fn(e)
				if ferr != nil {
					return ferr
				}
			}
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			// A truncated .gz (rotation mid-write) still yields useful lines.
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return nil
			}

			return err
		}
	}
}

// Follow tails path from its end, calling fn for each new entry until ctx is
// canceled. It survives logrotate's copytruncate (file shrinks → restart at
// 0) and rename-style rotation (inode changes → reopen).
func Follow(ctx context.Context, path string, poll time.Duration, fn func(Entry) error) error {
	if poll <= 0 {
		poll = 500 * time.Millisecond
	}

	var (
		file   *os.File
		offset int64
		info   os.FileInfo
	)

	open := func(seekEnd bool) error {
		if file != nil {
			_ = file.Close()
		}

		f, err := os.Open(path) // #nosec G304
		if err != nil {
			return err
		}

		file = f
		info, _ = f.Stat()

		offset = 0
		if seekEnd && info != nil {
			offset = info.Size()
		}

		return nil
	}
	err := open(true)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()

	var partial []byte

	buf := make([]byte, 64*1024)

	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		cur, err := os.Stat(path)
		if err == nil {
			if !os.SameFile(cur, info) {
				err := open(false)
				if err != nil {
					return err
				}

				partial = nil
			} else if cur.Size() < offset {
				offset = 0 // copytruncate.
				partial = nil
			}
		}

		for {
			n, rerr := file.ReadAt(buf, offset)
			if n > 0 {
				offset += int64(n)

				partial = append(partial, buf[:n]...)
				for {
					i := bytes.IndexByte(partial, '\n')
					if i < 0 {
						break
					}

					line := partial[:i+1]
					partial = partial[i+1:]

					if e, ok, perr := ParseLine(line); perr == nil && ok {
						ferr := fn(e)
						if ferr != nil {
							return ferr
						}
					}
				}
			}

			if rerr != nil || n < len(buf) {
				break
			}
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
