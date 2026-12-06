package updater

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// extractBinary extracts the specific binary from the downloaded archive.
func extractBinary(archivePath, binaryName, destPath string) error {
	if strings.HasSuffix(archivePath, ".zip") {
		return extractZipBinary(archivePath, binaryName, destPath)
	}

	return extractTarGzBinary(archivePath, binaryName, destPath)
}

// matchesBinary reports whether an archive entry is the binary we want.
func matchesBinary(entryName, binaryName string) bool {
	base := filepath.Base(entryName)

	return base == binaryName || base == binaryName+".exe"
}

func extractZipBinary(archivePath, binaryName, destPath string) error {
	reader, err := zip.OpenReader(filepath.Clean(archivePath))
	if err != nil {
		return fmt.Errorf("open zip %s: %w", archivePath, err)
	}
	defer closeBestEffort(reader)

	for _, entry := range reader.File {
		if entry.FileInfo().IsDir() || !matchesBinary(entry.Name, binaryName) {
			continue
		}

		return extractZipEntry(entry, destPath)
	}

	return fmt.Errorf("%w: %s (zip)", errBinaryNotInArchive, binaryName)
}

// extractZipEntry writes one zip entry to destPath as an executable.
func extractZipEntry(entry *zip.File, destPath string) error {
	src, err := entry.Open()
	if err != nil {
		return fmt.Errorf("open zip entry %s: %w", entry.Name, err)
	}
	defer closeBestEffort(src)

	return writeExecutable(destPath, src)
}

func extractTarGzBinary(archivePath, binaryName, destPath string) error {
	file, err := os.Open(filepath.Clean(archivePath))
	if err != nil {
		return fmt.Errorf("open %s: %w", archivePath, err)
	}
	defer closeBestEffort(file)

	gzReader, err := gzip.NewReader(file)
	if err != nil {
		return fmt.Errorf("gunzip %s: %w", archivePath, err)
	}
	defer closeBestEffort(gzReader)

	return extractFromTar(tar.NewReader(gzReader), binaryName, destPath)
}

// extractFromTar writes the first regular file named binaryName to destPath.
func extractFromTar(tarReader *tar.Reader, binaryName, destPath string) error {
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: %s (tar.gz)", errBinaryNotInArchive, binaryName)
		}

		if err != nil {
			return fmt.Errorf("read tar: %w", err)
		}

		if header.Typeflag == tar.TypeReg && matchesBinary(header.Name, binaryName) {
			return writeExecutable(destPath, tarReader)
		}
	}
}

// writeExecutable writes at most maxBinarySize bytes of src to destPath with
// mode 0755. A failed Close is reported: it can mean a truncated binary.
func writeExecutable(destPath string, src io.Reader) (err error) {
	out, err := openExecutable(destPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return err
	}
	defer func() { err = joinClose(err, out) }()

	return copyBounded(out, src)
}

// copyBounded copies from src to dst, refusing more than maxBinarySize bytes.
// Used when extracting a binary from an untrusted/remote archive (gosec G110).
func copyBounded(dst io.Writer, src io.Reader) error {
	return copyBoundedLimit(dst, src, maxBinarySize)
}

// copyBoundedLimit is copyBounded with the ceiling injected, so the bomb guard
// can be exercised against a small limit instead of pushing 512MiB through the
// copy on every unit-test run.
func copyBoundedLimit(dst io.Writer, src io.Reader, limit int64) error {
	copied, err := io.Copy(dst, io.LimitReader(src, limit+1))
	if err != nil {
		return fmt.Errorf("copy binary: %w", err)
	}

	if copied > limit {
		return fmt.Errorf("%w: more than %d bytes; refusing (possible decompression bomb)", errBinaryTooLarge, limit)
	}

	return nil
}
