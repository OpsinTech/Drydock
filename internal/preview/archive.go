package preview

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
)

const tarEpoch = int64(0)

// ArchiveDir writes a normalized tar.zst of sourcePath, which must live inside
// workspace. The walker refuses symlinks, devices, sockets, FIFOs, and
// hardlinks, and it never shells out to tar.
func ArchiveDir(workspace, sourcePath, indexFile string, limits Limits, dst io.Writer) (Result, error) {
	workspace, err := filepath.Abs(workspace)
	if err != nil {
		return Result{}, fmt.Errorf("resolve workspace: %w", err)
	}
	rel, err := SanitizeSourcePath(sourcePath)
	if err != nil {
		return Result{}, err
	}
	indexFile, err = SanitizeRelPath(indexFile)
	if err != nil {
		return Result{}, err
	}
	root := workspace
	skipWorkspaceMeta := rel == "."
	for _, part := range strings.Split(rel, "/") {
		if part == "." {
			continue
		}
		root = filepath.Join(root, part)
		info, err := os.Lstat(root)
		if err != nil {
			return Result{}, fmt.Errorf("open preview source: %w", err)
		}
		if err := rejectSpecial(root, info); err != nil {
			return Result{}, err
		}
		if !info.IsDir() {
			return Result{}, fmt.Errorf("preview source %q is not a directory", rel)
		}
	}

	rootFS, err := os.OpenRoot(root)
	if err != nil {
		return Result{}, fmt.Errorf("open preview root: %w", err)
	}
	defer rootFS.Close()

	entries, expanded, err := collectRegularFiles(rootFS, limits, skipWorkspaceMeta)
	if err != nil {
		return Result{}, err
	}
	if !containsIndex(entries, indexFile) {
		return Result{}, fmt.Errorf("%w: %s", ErrMissingIndex, indexFile)
	}

	sum, compressed, err := writeTarZst(dst, rootFS, entries, limits.MaxCompressed)
	if err != nil {
		return Result{}, err
	}
	return Result{
		StorageKey:     ContentKey(sum),
		SHA256:         sum,
		CompressedSize: compressed,
		ExpandedSize:   expanded,
		FileCount:      len(entries),
		EntryFile:      indexFile,
	}, nil
}

// writeTarZst streams entries as a tar.zst into dst and returns the hex SHA-256
// and byte count of the compressed stream. maxCompressed > 0 caps that count.
func writeTarZst(dst io.Writer, rootFS *os.Root, entries []fileEntry, maxCompressed int64) (string, int64, error) {
	hash := sha256.New()
	counter := &countWriter{w: io.MultiWriter(dst, hash), limit: maxCompressed}
	enc, err := zstd.NewWriter(counter, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		return "", 0, fmt.Errorf("zstd encoder: %w", err)
	}
	tw := tar.NewWriter(enc)
	for _, item := range entries {
		if err := writeTarFile(tw, rootFS, item); err != nil {
			_ = tw.Close()
			_ = enc.Close()
			return "", 0, err
		}
	}
	if err := tw.Close(); err != nil {
		_ = enc.Close()
		return "", 0, err
	}
	if err := enc.Close(); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hash.Sum(nil)), counter.n, nil
}

type fileEntry struct {
	abs  string
	name string
	mode os.FileMode
	size int64
}

func collectRegularFiles(rootFS *os.Root, limits Limits, skipWorkspaceMeta bool) ([]fileEntry, int64, error) {
	var (
		entries  []fileEntry
		expanded int64
	)
	err := fs.WalkDir(rootFS.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if skipWorkspaceMeta && rel != "." && skipWorkspaceMetaEntry(d.Name(), d.IsDir()) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if rel == "." {
			return nil
		}
		rel = path.Clean(filepath.ToSlash(rel))
		if _, err := SanitizeArchiveMember(rel); err != nil {
			return err
		}
		info, err := rootFS.Lstat(rel)
		if err != nil {
			return err
		}
		if err := rejectSpecial(rel, info); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: %s", ErrUnsupportedEntry, rel)
		}
		if err := checkTarFileCount(len(entries)+1, limits); err != nil {
			return err
		}
		expanded, err = addExpandedSize(expanded, info.Size(), limits)
		if err != nil {
			return err
		}
		entries = append(entries, fileEntry{name: rel, mode: info.Mode(), size: info.Size()})
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
	return entries, expanded, nil
}

func containsIndex(entries []fileEntry, indexFile string) bool {
	return slices.ContainsFunc(entries, func(item fileEntry) bool { return item.name == indexFile })
}

// workspaceMetaDirs and workspaceMetaFiles are workspace bookkeeping that must
// never be published. They are only pruned when the archive root is the
// workspace itself, because a nested site may legitimately contain them.
var workspaceMetaDirs = map[string]bool{
	".git":         true,
	".svn":         true,
	".hg":          true,
	".agentflow":   true,
	".vscode":      true,
	".idea":        true,
	"node_modules": true,
	"vendor":       true,
	"__pycache__":  true,
	"venv":         true,
	".venv":        true,
	"target":       true,
}

var workspaceMetaFiles = map[string]bool{
	".env":              true,
	".gitignore":        true,
	".gitmodules":       true,
	".npmrc":            true,
	".DS_Store":         true,
	"thumbs.db":         true,
	"package-lock.json": true,
	"yarn.lock":         true,
	"pnpm-lock.yaml":    true,
	"go.sum":            true,
}

func skipWorkspaceMetaEntry(name string, isDir bool) bool {
	lower := strings.ToLower(name)
	if isDir {
		return workspaceMetaDirs[lower] || strings.HasPrefix(name, ".")
	}
	return workspaceMetaFiles[lower] || strings.HasPrefix(name, ".")
}

func writeTarFile(tw *tar.Writer, rootFS *os.Root, item fileEntry) error {
	src, err := rootFS.Open(filepath.FromSlash(item.name))
	if err != nil {
		return err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s", ErrUnsupportedEntry, item.name)
	}
	if err := rejectSpecial(item.name, info); err != nil {
		return err
	}
	mode := int64(0o644)
	if item.mode&0o111 != 0 {
		mode = 0o755
	}
	hdr := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     item.name,
		Mode:     mode,
		Size:     item.size,
		ModTime:  time.Unix(tarEpoch, 0).UTC(),
		Uid:      0,
		Gid:      0,
		Uname:    "",
		Gname:    "",
		Format:   tar.FormatUSTAR,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		hdr.Format = tar.FormatPAX
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
	}
	n, err := io.Copy(tw, io.LimitReader(src, item.size+1))
	if err != nil {
		return err
	}
	if n != item.size {
		return fmt.Errorf("preview file %s changed during archive", item.name)
	}
	return nil
}

func rejectSpecial(path string, info os.FileInfo) error {
	mode := info.Mode()
	if mode&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: symlink %s", ErrUnsupportedEntry, path)
	}
	if mode&(os.ModeDevice|os.ModeNamedPipe|os.ModeSocket|os.ModeCharDevice) != 0 {
		return fmt.Errorf("%w: special file %s", ErrUnsupportedEntry, path)
	}
	if info.IsDir() {
		return nil
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink > 1 {
		return fmt.Errorf("%w: hardlink %s", ErrUnsupportedEntry, path)
	}
	return nil
}

type countWriter struct {
	w     io.Writer
	n     int64
	limit int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	if c.limit > 0 && c.n+int64(len(p)) > c.limit {
		return 0, fmt.Errorf("%w: compressed size", ErrLimitExceeded)
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// InspectTarZst validates a runner-uploaded bundle before it is committed.
func InspectTarZst(src io.Reader, indexFile string, limits Limits) (Result, error) {
	indexFile, err := SanitizeRelPath(indexFile)
	if err != nil {
		return Result{}, err
	}
	hash := sha256.New()
	counter := &countWriter{w: hash, limit: limits.MaxCompressed}
	tee := io.TeeReader(src, counter)
	dec, err := newPreviewZstdDecoder(tee)
	if err != nil {
		return Result{}, fmt.Errorf("zstd decoder: %w", err)
	}
	defer dec.Close()
	limited := io.LimitReader(dec, tarDecompressLimit(limits))
	tr := tar.NewReader(limited)
	var (
		headers  int
		files    int
		expanded int64
		found    bool
	)
	seen := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Result{}, fmt.Errorf("read preview tar: %w", err)
		}
		headers++
		if headers > tarHeaderLimit(limits) {
			return Result{}, fmt.Errorf("%w: too many tar headers", ErrLimitExceeded)
		}
		if hdr.Size < 0 {
			return Result{}, fmt.Errorf("%w: negative size %s", ErrUnsupportedEntry, hdr.Name)
		}
		name, skip, err := tarRegularMember(hdr)
		if err != nil {
			return Result{}, err
		}
		if skip {
			continue
		}
		if hdr.Linkname != "" {
			return Result{}, fmt.Errorf("%w: link %s", ErrUnsupportedEntry, name)
		}
		if seen[name] {
			return Result{}, fmt.Errorf("duplicate preview file %q", name)
		}
		files++
		if err := checkTarFileCount(files, limits); err != nil {
			return Result{}, err
		}
		expanded, err = addExpandedSize(expanded, hdr.Size, limits)
		if err != nil {
			return Result{}, err
		}
		seen[name] = true
		copied, err := io.Copy(io.Discard, io.LimitReader(tr, hdr.Size+1))
		if err != nil {
			return Result{}, err
		}
		if copied != hdr.Size {
			return Result{}, fmt.Errorf("tar member %s size mismatch", name)
		}
		if name == indexFile {
			found = true
		}
	}
	if _, err := io.Copy(io.Discard, limited); err != nil && !errors.Is(err, io.EOF) {
		return Result{}, err
	}
	if !found {
		return Result{}, fmt.Errorf("%w: %s", ErrMissingIndex, indexFile)
	}
	sum := hex.EncodeToString(hash.Sum(nil))
	return Result{
		StorageKey:     ContentKey(sum),
		SHA256:         sum,
		CompressedSize: counter.n,
		ExpandedSize:   expanded,
		FileCount:      files,
		EntryFile:      indexFile,
	}, nil
}

// ExtractTarZst materializes a validated archive into dest. dest is replaced
// atomically when the extract succeeds.
func ExtractTarZst(src io.Reader, dest string, limits Limits) error {
	parent := filepath.Dir(dest)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, "expand-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	dec, err := newPreviewZstdDecoder(src)
	if err != nil {
		return err
	}
	defer dec.Close()
	limited := io.LimitReader(dec, tarDecompressLimit(limits))
	tr := tar.NewReader(limited)
	var (
		headers  int
		files    int
		expanded int64
	)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		headers++
		if headers > tarHeaderLimit(limits) {
			return fmt.Errorf("%w: too many tar headers", ErrLimitExceeded)
		}
		if hdr.Size < 0 {
			return fmt.Errorf("%w: negative size %s", ErrUnsupportedEntry, hdr.Name)
		}
		name, skip, err := tarRegularMember(hdr)
		if err != nil {
			return err
		}
		if skip {
			continue
		}
		files++
		if err := checkTarFileCount(files, limits); err != nil {
			return err
		}
		expanded, err = addExpandedSize(expanded, hdr.Size, limits)
		if err != nil {
			return err
		}
		if err := extractTarMember(tr, tmp, name, hdr.Size); err != nil {
			return err
		}
	}
	_ = os.RemoveAll(dest)
	if err := os.Rename(tmp, dest); err != nil {
		return err
	}
	return nil
}

// extractTarMember writes one sanitized regular member of size bytes from r to
// root/name, creating parent directories. The file must not already exist, and
// a short body is reported as a size mismatch.
func extractTarMember(r io.Reader, root, name string, size int64) error {
	full := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(full, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	copied, copyErr := io.Copy(out, io.LimitReader(r, size))
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if copied != size {
		return fmt.Errorf("extracted %s size mismatch", name)
	}
	return nil
}

// tarRegularMember validates one entry read from a preview tar. Directories are
// reported as skip; anything other than a regular file is rejected with
// ErrUnsupportedEntry. For regular files it returns the sanitized member name.
func tarRegularMember(hdr *tar.Header) (name string, skip bool, err error) {
	switch hdr.Typeflag {
	case tar.TypeDir:
		return "", true, nil
	case tar.TypeReg, tar.TypeRegA:
	default:
		return "", false, fmt.Errorf("%w: tar type %v", ErrUnsupportedEntry, hdr.Typeflag)
	}
	name, err = SanitizeArchiveMember(hdr.Name)
	if err != nil {
		return "", false, err
	}
	return name, false, nil
}

// checkTarFileCount enforces limits.MaxFiles (0 means unlimited) after files
// regular members have been seen.
func checkTarFileCount(files int, limits Limits) error {
	if limits.MaxFiles > 0 && files > limits.MaxFiles {
		return fmt.Errorf("%w: more than %d files", ErrLimitExceeded, limits.MaxFiles)
	}
	return nil
}

// checkExpandedSize enforces limits.MaxExpanded (0 means unlimited) against the
// uncompressed byte total seen so far.
func checkExpandedSize(expanded int64, limits Limits) error {
	if limits.MaxExpanded > 0 && expanded > limits.MaxExpanded {
		return fmt.Errorf("%w: expanded size", ErrLimitExceeded)
	}
	return nil
}

func newPreviewZstdDecoder(r io.Reader) (*zstd.Decoder, error) {
	return zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(8<<20), zstd.WithDecoderMaxMemory(64<<20))
}

func tarHeaderLimit(limits Limits) int {
	base := limits.MaxFiles
	if base <= 0 {
		base = DefaultMaxFiles
	}
	return max(base*4, 4096)
}

func tarDecompressLimit(limits Limits) int64 {
	maxExpanded := limits.MaxExpanded
	if maxExpanded <= 0 {
		maxExpanded = HardMaxExpanded
	}
	maxFiles := limits.MaxFiles
	if maxFiles <= 0 {
		maxFiles = HardMaxFiles
	}
	overhead := int64(maxFiles)*4096 + (1 << 20)
	if overhead < 0 || maxExpanded > math.MaxInt64-overhead {
		return math.MaxInt64
	}
	return maxExpanded + overhead
}

func addExpandedSize(expanded, size int64, limits Limits) (int64, error) {
	if size < 0 {
		return 0, fmt.Errorf("%w: negative size", ErrUnsupportedEntry)
	}
	if limits.MaxExpanded > 0 && size > limits.MaxExpanded-expanded {
		return 0, fmt.Errorf("%w: expanded size", ErrLimitExceeded)
	}
	if size > math.MaxInt64-expanded {
		return 0, fmt.Errorf("%w: expanded size", ErrLimitExceeded)
	}
	return expanded + size, nil
}

// ReadTarZstMember extracts one regular file from a compressed archive into
// memory. The rest of the tree is never written to disk.
func ReadTarZstMember(src io.Reader, name string, limits Limits) ([]byte, error) {
	want, err := SanitizeArchiveMember(name)
	if err != nil {
		return nil, err
	}
	dec, err := newPreviewZstdDecoder(src)
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	limited := io.LimitReader(dec, tarDecompressLimit(limits))
	tr := tar.NewReader(limited)
	var (
		headers int
		files   int
	)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		headers++
		if headers > tarHeaderLimit(limits) {
			return nil, fmt.Errorf("%w: too many tar headers", ErrLimitExceeded)
		}
		if hdr.Size < 0 {
			return nil, fmt.Errorf("%w: negative size %s", ErrUnsupportedEntry, hdr.Name)
		}
		member, skip, err := tarRegularMember(hdr)
		if err != nil {
			return nil, err
		}
		if skip {
			continue
		}
		files++
		if err := checkTarFileCount(files, limits); err != nil {
			return nil, err
		}
		if member != want {
			if _, err := io.Copy(io.Discard, io.LimitReader(tr, hdr.Size+1)); err != nil {
				return nil, err
			}
			continue
		}
		if err := checkExpandedSize(hdr.Size, limits); err != nil {
			return nil, err
		}
		body, err := io.ReadAll(io.LimitReader(tr, hdr.Size+1))
		if err != nil {
			return nil, err
		}
		if int64(len(body)) != hdr.Size {
			return nil, fmt.Errorf("extracted %s size mismatch", member)
		}
		return body, nil
	}
	return nil, os.ErrNotExist
}

var historyCalls = [][]byte{[]byte("pushState"), []byte("replaceState")}

// UsesHistoryAPI reports whether any page or script in the archive calls
// history.pushState/replaceState, which every client-side router does.
func UsesHistoryAPI(src io.Reader, limits Limits) (bool, error) {
	return usesHistoryAPI(src, limits, "")
}

func usesHistoryAPI(src io.Reader, limits Limits, site string) (bool, error) {
	dec, err := newPreviewZstdDecoder(src)
	if err != nil {
		return false, err
	}
	defer dec.Close()
	limited := io.LimitReader(dec, tarDecompressLimit(limits))
	tr := tar.NewReader(limited)
	var (
		headers int
		files   int
	)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		headers++
		if headers > tarHeaderLimit(limits) {
			return false, fmt.Errorf("%w: too many tar headers", ErrLimitExceeded)
		}
		if hdr.Size < 0 {
			return false, fmt.Errorf("%w: negative size %s", ErrUnsupportedEntry, hdr.Name)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}
		files++
		if err := checkTarFileCount(files, limits); err != nil {
			return false, err
		}
		if site != "" && !strings.HasPrefix(hdr.Name, site+"/") {
			continue
		}
		switch strings.ToLower(path.Ext(hdr.Name)) {
		case ".js", ".mjs", ".cjs", ".html", ".htm":
		default:
			continue
		}
		if found, err := containsAny(io.LimitReader(tr, hdr.Size), historyCalls); err != nil || found {
			return found, err
		}
	}
}

func containsAny(r io.Reader, needles [][]byte) (bool, error) {
	overlap := 0
	for _, needle := range needles {
		overlap = max(overlap, len(needle)-1)
	}
	buf := make([]byte, 64<<10)
	kept := 0
	for {
		n, err := r.Read(buf[kept:])
		chunk := buf[:kept+n]
		for _, needle := range needles {
			if bytes.Contains(chunk, needle) {
				return true, nil
			}
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		kept = copy(buf, chunk[max(0, len(chunk)-overlap):])
	}
}
