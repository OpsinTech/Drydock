package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// StaticHTMLPrototype is a hand-written static page directory that can be
// served as-is, without a build step. SourcePath is workspace-relative and may
// be "." for a prototype written at the workspace root.
type StaticHTMLPrototype struct {
	SourcePath  string `json:"sourcePath"`
	IndexFile   string `json:"indexFile"`
	Fingerprint string `json:"fingerprint"`
}

const (
	maxPrototypeDetectDepth = 4
	maxPrototypeHTMLBytes   = 256 << 10
	maxPrototypeFingerprint = 2000
	maxPrototypeHashBytes   = 256 << 10
)

// prototypeDirNames are directories an agent uses for a disposable design
// prototype. They are never a real frontend project.
var prototypeDirNames = map[string]bool{
	"prototype":  true,
	"prototypes": true,
	"proto":      true,
	"mockup":     true,
	"mockups":    true,
	"mock-up":    true,
	"demo-page":  true,
}

// prototypeFallbackDirNames are only considered when the run has no repository
// checkout: with a repository bound these names belong to the real project.
var prototypeFallbackDirNames = map[string]bool{
	"preview": true,
	"html":    true,
	"demo":    true,
	"site":    true,
	"static":  true,
	"dist":    true,
	"public":  true,
}

var prototypeIndexNames = []string{"index.html", "index.htm", "main.html", "app.html", "home.html"}

// prototypeBundlerMarkers are template/hydration leftovers of a frontend
// toolchain. A page carrying them is build output, not a hand-written
// prototype, and must never be archived as a static preview.
var prototypeBundlerMarkers = []string{
	"%PUBLIC_URL%",
	"<%= ",
	"<%- ",
	"htmlWebpackPlugin",
	"webpackJsonp",
	"/@vite/client",
	"/@react-refresh",
	"__NEXT_DATA__",
	"import.meta.env",
	"__NUXT__",
}

var prototypeFrameworkScriptExts = map[string]bool{
	".ts": true, ".tsx": true, ".jsx": true, ".vue": true, ".svelte": true, ".coffee": true,
}

// DetectStaticHTMLPrototype finds a servable static prototype in workspace
// root. artifactPaths are the node's declared artifact paths, which win over
// directory heuristics. repos are the run's frozen checkouts: their
// directories are never mistaken for the prototype, and a run with a
// checkout only trusts explicit artifacts and dedicated prototype folders.
func DetectStaticHTMLPrototype(root string, artifactPaths []string, repos []RepositoryContext) (StaticHTMLPrototype, bool) {
	root = strings.TrimSpace(root)
	if root == "" {
		return StaticHTMLPrototype{}, false
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return StaticHTMLPrototype{}, false
	}
	skip := repositoryWorkspaceDirs(repos)
	if found, ok := prototypeFromArtifacts(root, artifactPaths, skip, len(repos) > 0); ok {
		return found, true
	}
	if found, ok := prototypeFromNamedDirs(root, skip, len(repos) == 0); ok {
		return found, true
	}
	if len(repos) == 0 {
		if found, ok := prototypeFromWalk(root, skip); ok {
			return found, true
		}
	}
	return StaticHTMLPrototype{}, false
}

// repositoryWorkspaceDirs returns the workspace-relative checkout directories
// of the run. A repository checked out at the workspace root contributes
// nothing, because the whole workspace is then project code.
func repositoryWorkspaceDirs(repos []RepositoryContext) map[string]bool {
	if len(repos) == 0 {
		return nil
	}
	dirs := map[string]bool{}
	for _, repo := range repos {
		rel := strings.Trim(strings.ReplaceAll(repo.WorkspaceDir, `\`, "/"), "/")
		if rel == "" || rel == "." {
			continue
		}
		dirs[rel] = true
	}
	if len(dirs) == 0 {
		return nil
	}
	return dirs
}

func prototypeUnderSkip(rel string, skip map[string]bool) bool {
	for dir := range skip {
		if rel == dir || strings.HasPrefix(rel, dir+"/") {
			return true
		}
	}
	return false
}

func cleanPrototypeRelPath(raw string) (string, bool) {
	rel := strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
	if rel == "" || strings.HasPrefix(rel, "/") || strings.ContainsAny(rel, "\x00\r\n") {
		return "", false
	}
	parts := make([]string, 0, 4)
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return "", false
		}
		parts = append(parts, seg)
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, "/"), true
}

func resolveNoSymlink(root, rel string) (string, bool) {
	if rel == "" || rel == "." {
		info, err := os.Lstat(root)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", false
		}
		return root, true
	}
	cur := root
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return "", false
		}
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return "", false
		}
	}
	return cur, true
}

func prototypeFromArtifacts(root string, artifactPaths []string, skip map[string]bool, hasRepos bool) (StaticHTMLPrototype, bool) {
	for _, raw := range artifactPaths {
		rel, ok := cleanPrototypeRelPath(raw)
		if !ok || !isHTMLName(rel) {
			continue
		}
		dir := path.Dir(rel)
		if dir == "/" || dir == "" {
			dir = "."
		}
		if prototypeUnderSkip(rel, skip) || prototypeUnderSkip(dir, skip) || (hasRepos && dir == ".") {
			continue
		}
		if found, ok := prototypeAt(root, dir, path.Base(rel)); ok {
			return found, true
		}
	}
	return StaticHTMLPrototype{}, false
}

func prototypeFromNamedDirs(root string, skip map[string]bool, allowFallback bool) (StaticHTMLPrototype, bool) {
	var candidates []string
	_ = filepath.WalkDir(root, func(abs string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if abs != root {
			name := strings.ToLower(d.Name())
			if previewDetectSkipDirs[name] || strings.HasPrefix(d.Name(), ".") {
				return fs.SkipDir
			}
		}
		rel, err := filepath.Rel(root, abs)
		if err != nil {
			return nil
		}
		rel = strings.Trim(filepath.ToSlash(rel), "/")
		if rel != "." {
			depth := strings.Count(rel, "/") + 1
			if depth > maxPrototypeDetectDepth {
				return fs.SkipDir
			}
			if prototypeUnderSkip(rel, skip) {
				return fs.SkipDir
			}
			lower := strings.ToLower(path.Base(rel))
			if prototypeDirNames[lower] || (allowFallback && prototypeFallbackDirNames[lower]) {
				candidates = append(candidates, rel)
			}
		}
		return nil
	})
	sort.Strings(candidates)
	for _, dir := range candidates {
		index, ok := prototypeIndexIn(root, dir)
		if !ok {
			continue
		}
		if found, ok := prototypeAt(root, dir, index); ok {
			return found, true
		}
	}
	return StaticHTMLPrototype{}, false
}

func prototypeFromWalk(root string, skip map[string]bool) (StaticHTMLPrototype, bool) {
	var candidates []string
	_ = filepath.WalkDir(root, func(abs string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		name := strings.ToLower(d.Name())
		if d.IsDir() {
			if abs != root {
				if previewDetectSkipDirs[name] || strings.HasPrefix(d.Name(), ".") {
					return fs.SkipDir
				}
			}
			rel, err := filepath.Rel(root, abs)
			if err != nil {
				return nil
			}
			rel = strings.Trim(filepath.ToSlash(rel), "/")
			if rel != "." {
				if strings.Count(rel, "/")+1 > maxPrototypeDetectDepth {
					return fs.SkipDir
				}
				if prototypeUnderSkip(rel, skip) {
					return fs.SkipDir
				}
			}
			return nil
		}
		if name != "index.html" && name != "index.htm" {
			return nil
		}
		rel, err := filepath.Rel(root, abs)
		if err != nil {
			return nil
		}
		rel = strings.Trim(filepath.ToSlash(rel), "/")
		if prototypeUnderSkip(path.Dir(rel), skip) {
			return nil
		}
		candidates = append(candidates, rel)
		return nil
	})
	sort.Strings(candidates)
	for _, rel := range candidates {
		dir := path.Dir(rel)
		if found, ok := prototypeAt(root, dir, path.Base(rel)); ok {
			return found, true
		}
	}
	return StaticHTMLPrototype{}, false
}

// prototypeAt validates dir/index as a static prototype: the page must exist,
// must not be toolchain output, and its directory must not be a real frontend
// project.
func prototypeAt(root, dir, index string) (StaticHTMLPrototype, bool) {
	if dir == "" || dir == "." {
		dir = "."
	} else {
		cleaned, ok := cleanPrototypeRelPath(dir)
		if !ok {
			return StaticHTMLPrototype{}, false
		}
		dir = cleaned
	}
	cleanedIndex, ok := cleanPrototypeRelPath(index)
	if !ok || strings.Contains(cleanedIndex, "/") {
		return StaticHTMLPrototype{}, false
	}
	index = cleanedIndex
	dirAbs, ok := resolveNoSymlink(root, dir)
	if !ok {
		return StaticHTMLPrototype{}, false
	}
	dirInfo, err := os.Lstat(dirAbs)
	if err != nil || dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return StaticHTMLPrototype{}, false
	}
	indexAbs, ok := resolveNoSymlink(dirAbs, index)
	if !ok {
		return StaticHTMLPrototype{}, false
	}
	info, err := os.Lstat(indexAbs)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return StaticHTMLPrototype{}, false
	}
	if dir != "." && prototypeIsFrontendProject(dirAbs) {
		return StaticHTMLPrototype{}, false
	}
	if dir == "." && prototypeIsFrontendProject(root) {
		return StaticHTMLPrototype{}, false
	}
	if prototypeLooksGenerated(indexAbs) {
		return StaticHTMLPrototype{}, false
	}
	fingerprint := prototypeFingerprint(dirAbs)
	if fingerprint == "" {
		return StaticHTMLPrototype{}, false
	}
	return StaticHTMLPrototype{SourcePath: dir, IndexFile: index, Fingerprint: fingerprint}, true
}

func prototypeIndexIn(root, dir string) (string, bool) {
	dirAbs := filepath.Join(root, filepath.FromSlash(dir))
	entries, err := os.ReadDir(dirAbs)
	if err != nil {
		return "", false
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || entry.IsDir() {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	for _, want := range prototypeIndexNames {
		for _, name := range names {
			if strings.EqualFold(name, want) {
				return name, true
			}
		}
	}
	for _, name := range names {
		if isHTMLName(name) {
			return name, true
		}
	}
	return "", false
}

// prototypeIsFrontendProject reports whether dir holds a build-toolchain
// project. Such a directory is a real frontend, handled by the preview build
// node instead.
func prototypeIsFrontendProject(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := strings.ToLower(entry.Name())
		if frontendConfigFiles[name] {
			return true
		}
		if name == "package.json" {
			if hit, _ := packageJSONFrontend(filepath.Join(dir, entry.Name())); hit {
				return true
			}
		}
	}
	return false
}

// prototypeLooksGenerated rejects pages produced by a templating or bundler
// pipeline. Those pages only work after a build, so serving them as a static
// preview would show a broken page.
func prototypeLooksGenerated(page string) bool {
	f, err := os.Open(page)
	if err != nil {
		return true
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxPrototypeHTMLBytes))
	if err != nil {
		return true
	}
	body := string(raw)
	for _, marker := range prototypeBundlerMarkers {
		if strings.Contains(body, marker) {
			return true
		}
	}
	for _, attr := range []string{`src="`, `src='`} {
		rest := body
		for {
			idx := strings.Index(rest, attr)
			if idx < 0 {
				break
			}
			rest = rest[idx+len(attr):]
			end := strings.IndexAny(rest, `"'`)
			if end < 0 {
				break
			}
			src := rest[:end]
			if cut := strings.IndexAny(src, "?#"); cut >= 0 {
				src = src[:cut]
			}
			if prototypeFrameworkScriptExts[strings.ToLower(path.Ext(src))] {
				return true
			}
		}
	}
	return false
}

func isHTMLName(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".html", ".htm":
		return true
	default:
		return false
	}
}

// prototypeFingerprint hashes the prototype directory so a repeat detection of
// unchanged files does not archive the bundle again. Small files are hashed by
// content so a copied workspace keeps its fingerprint; larger ones fall back to
// size and modification time.
func prototypeFingerprint(dirAbs string) string {
	hash := sha256.New()
	files := 0
	_ = filepath.WalkDir(dirAbs, func(abs string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if abs != dirAbs && (previewDetectSkipDirs[strings.ToLower(name)] || strings.HasPrefix(name, ".")) {
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(name, ".") {
			return nil
		}
		info, err := os.Lstat(abs)
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(dirAbs, abs)
		if err != nil {
			return nil
		}
		files++
		if files > maxPrototypeFingerprint {
			return fs.SkipAll
		}
		fmt.Fprintf(hash, "%s\x00%d\x00", filepath.ToSlash(rel), info.Size())
		if info.Size() <= maxPrototypeHashBytes {
			if file, err := os.Open(abs); err == nil {
				_, _ = io.Copy(hash, file)
				_ = file.Close()
			}
		} else {
			fmt.Fprintf(hash, "%d", info.ModTime().UnixNano())
		}
		fmt.Fprint(hash, "\n")
		return nil
	})
	if files == 0 {
		return ""
	}
	return hex.EncodeToString(hash.Sum(nil))
}
