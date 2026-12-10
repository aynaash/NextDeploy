package server

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// benchUploadSize is the tarball each benchmark iteration uploads: 32 SFTP
// packets, so a serial upload pays 32 round trips. Small enough that the
// slowest case (20 ms, one request in flight) stays well under a second.
const benchUploadSize = 1 << 20

// BenchmarkUploadFile measures the SFTP upload of a release tarball against
// the in-process server, at LAN (0 ms) and WAN-like (20 ms) round trips, with
// one write in flight (what io.Copy did) and with 64 (what UploadFile does:
// pkg/sftp's default for ReadFromWithConcurrency(r, 0)). MB/s is the number
// a user waits on during `nextdeploy ship`.
func BenchmarkUploadFile(b *testing.B) {
	for _, latency := range []time.Duration{0, testSFTPLatency} {
		for _, inflight := range []int{1, 64} {
			name := fmt.Sprintf("latency=%dms/inflight=%d", latency.Milliseconds(), inflight)
			b.Run(name, func(b *testing.B) {
				benchmarkUpload(b, latency, inflight)
			})
		}
	}
}

func benchmarkUpload(b *testing.B, latency time.Duration, inflight int) {
	b.Helper()

	fake := startFakeSSHServer(b)
	fake.setSFTPLatency(latency)
	srv := connectTestServer(b, fake)

	client, err := srv.getSSHClient(testServerName)
	if err != nil {
		b.Fatalf("getSSHClient: %v", err)
	}

	payload := make([]byte, benchUploadSize)

	_, err = rand.Read(payload)
	if err != nil {
		b.Fatalf("random payload: %v", err)
	}

	dir := b.TempDir()
	localPath := filepath.Join(dir, "artifact.tar.gz")
	remotePath := filepath.ToSlash(filepath.Join(dir, "remote.tar.gz"))

	err = os.WriteFile(localPath, payload, knownHostsPerm)
	if err != nil {
		b.Fatalf("write local file: %v", err)
	}

	b.SetBytes(benchUploadSize)
	b.ReportAllocs()

	for b.Loop() {
		uploadOnce(b, client, localPath, remotePath, inflight)
	}
}

// uploadOnce is UploadFile's transfer with the concurrency made explicit.
func uploadOnce(b *testing.B, client *SSHClient, localPath, remotePath string, inflight int) {
	b.Helper()

	localFile, err := os.Open(filepath.Clean(localPath))
	if err != nil {
		b.Fatalf("open local file: %v", err)
	}
	defer closeQuietly("local file", localFile)

	remoteFile, err := client.SFTPClient.OpenFile(remotePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		b.Fatalf("open remote file: %v", err)
	}

	progress := &uploadProgressReader{
		source: contextReader{ctxErr: b.Context().Err, reader: localFile},
		read:   atomic.Int64{},
	}

	sent, err := remoteFile.ReadFromWithConcurrency(progress, inflight)
	if err != nil {
		b.Fatalf("ReadFromWithConcurrency: %v", err)
	}

	err = remoteFile.Close()
	if err != nil {
		b.Fatalf("close remote file: %v", err)
	}

	if sent != benchUploadSize {
		b.Fatalf("sent %d bytes, want %d", sent, benchUploadSize)
	}
}
