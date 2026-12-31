package preview

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func tarZstTestEntries(t *testing.T) (*os.Root, []fileEntry) {
	t.Helper()
	dir := t.TempDir()
	var entries []fileEntry
	for _, name := range []string{"index.html", "app.js"} {
		abs := filepath.Join(dir, name)
		body := []byte("content of " + name)
		if err := os.WriteFile(abs, body, 0o644); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, fileEntry{abs: abs, name: name, mode: 0o644, size: int64(len(body))})
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root, entries
}

func TestWriteTarZstReportsHashAndSizeOfWrittenBytes(t *testing.T) {
	root, entries := tarZstTestEntries(t)
	var buf bytes.Buffer
	sum, n, err := writeTarZst(&buf, root, entries, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(buf.Bytes())
	if sum != hex.EncodeToString(want[:]) {
		t.Fatalf("sum %s does not match written bytes", sum)
	}
	if n != int64(buf.Len()) || n == 0 {
		t.Fatalf("compressed size %d, written %d", n, buf.Len())
	}
	res, err := InspectTarZst(bytes.NewReader(buf.Bytes()), "index.html", Limits{MaxFiles: 10, MaxCompressed: 1 << 20, MaxExpanded: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if res.SHA256 != sum || res.CompressedSize != n || res.FileCount != len(entries) {
		t.Fatalf("inspect mismatch: %+v", res)
	}
}

func TestWriteTarZstEnforcesCompressedLimit(t *testing.T) {
	var buf bytes.Buffer
	root, entries := tarZstTestEntries(t)
	if _, _, err := writeTarZst(&buf, root, entries, 8); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded, got %v", err)
	}
}

func TestWriteTarZstPropagatesMissingSourceFile(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	entries := []fileEntry{{name: "gone.html", mode: 0o644, size: 1}}
	var buf bytes.Buffer
	if _, _, err := writeTarZst(&buf, root, entries, 0); err == nil {
		t.Fatal("expected error for missing source file")
	}
}

func TestInspectTarZstEnforcesExpandedLimit(t *testing.T) {
	root, entries := tarZstTestEntries(t)
	var total int64
	for _, entry := range entries {
		total += entry.size
	}
	var buf bytes.Buffer
	if _, _, err := writeTarZst(&buf, root, entries, 0); err != nil {
		t.Fatal(err)
	}
	limits := Limits{MaxFiles: 10, MaxCompressed: 1 << 20, MaxExpanded: total}
	if _, err := InspectTarZst(bytes.NewReader(buf.Bytes()), "index.html", limits); err != nil {
		t.Fatalf("expanded size equal to limit must pass: %v", err)
	}
	limits.MaxExpanded = total - 1
	_, err := InspectTarZst(bytes.NewReader(buf.Bytes()), "index.html", limits)
	if !errors.Is(err, ErrLimitExceeded) || !strings.Contains(err.Error(), "expanded size") {
		t.Fatalf("expected expanded size ErrLimitExceeded, got %v", err)
	}
}

func TestInspectTarZstRejectsDuplicateNormalizedPaths(t *testing.T) {
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(enc)
	for _, name := range []string{"index.html", "./index.html"} {
		body := []byte("<html>" + name + "</html>")
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = InspectTarZst(bytes.NewReader(buf.Bytes()), "index.html", Limits{MaxFiles: 10, MaxCompressed: 1 << 20, MaxExpanded: 1 << 20})
	if err == nil || !strings.Contains(err.Error(), "duplicate preview file") {
		t.Fatalf("expected duplicate file error, got %v", err)
	}
}

func TestInspectTarZstRejectsExcessiveTarHeaders(t *testing.T) {
	limits := Limits{MaxFiles: 1, MaxCompressed: 4 << 20, MaxExpanded: 1 << 20}
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(enc)
	for i := 0; i < tarHeaderLimit(limits)+1; i++ {
		if err := tw.WriteHeader(&tar.Header{Name: "d", Mode: 0o755, Typeflag: tar.TypeDir}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = InspectTarZst(bytes.NewReader(buf.Bytes()), "index.html", limits)
	if !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded, got %v", err)
	}
}

func TestInspectTarZstRejectsNegativeSizeHeader(t *testing.T) {
	var hdr [512]byte
	copy(hdr[0:100], "index.html")
	copy(hdr[100:108], "0000644\x00")
	copy(hdr[108:116], "0000000\x00")
	copy(hdr[116:124], "0000000\x00")
	// GNU base-256 negative size: high bit set in first byte, rest zero.
	for i := 124; i < 136; i++ {
		hdr[i] = 0xff
	}
	copy(hdr[136:148], "00000000000\x00")
	hdr[156] = '0'
	copy(hdr[257:263], "ustar\x00")
	copy(hdr[263:265], "00")
	for i := 148; i < 156; i++ {
		hdr[i] = ' '
	}
	sum := 0
	for _, b := range hdr {
		sum += int(b)
	}
	// Format unsigned octal checksum in 6 digits + NUL + space.
	checksum := []byte("000000\x00 ")
	for i := 5; i >= 0; i-- {
		checksum[i] = byte('0' + sum%8)
		sum /= 8
	}
	copy(hdr[148:156], checksum)

	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Write(hdr[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Write(make([]byte, 1024)); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectTarZst(bytes.NewReader(buf.Bytes()), "index.html", Limits{MaxFiles: 10, MaxCompressed: 1 << 20, MaxExpanded: 1 << 20}); err == nil {
		t.Fatal("expected negative size header to be rejected")
	}
}
