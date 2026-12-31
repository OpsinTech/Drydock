package domain

import (
	"os"
	"path/filepath"
	"testing"
)

func writePrototypeFile(t *testing.T, root, rel, body string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDetectStaticHTMLPrototypeArtifactPriority(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writePrototypeFile(t, root, "prototype/index.html", "<!doctype html><html><body>named dir</body></html>")
	writePrototypeFile(t, root, "pages/signup.html", "<!doctype html><html><body>artifact page</body></html>")

	found, ok := DetectStaticHTMLPrototype(root, []string{"pages/signup.html"}, nil)
	if !ok {
		t.Fatal("expected artifact path to be detected")
	}
	if found.SourcePath != "pages" || found.IndexFile != "signup.html" {
		t.Fatalf("artifact should win over named dir, got %+v", found)
	}
}

func TestDetectStaticHTMLPrototypeNamedDirAndFallbackDirs(t *testing.T) {
	t.Parallel()
	named := t.TempDir()
	writePrototypeFile(t, named, "prototype/index.html", "<!doctype html><html><body>prototype</body></html>")
	found, ok := DetectStaticHTMLPrototype(named, nil, nil)
	if !ok || found.SourcePath != "prototype" || found.IndexFile != "index.html" {
		t.Fatalf("named prototype dir: ok=%v found=%+v", ok, found)
	}

	for _, dir := range []string{"dist", "site"} {
		root := t.TempDir()
		writePrototypeFile(t, root, dir+"/index.html", "<!doctype html><html><body>"+dir+"</body></html>")
		if found, ok := DetectStaticHTMLPrototype(root, nil, nil); !ok || found.SourcePath != dir {
			t.Fatalf("fallback dir %s without repos: ok=%v found=%+v", dir, ok, found)
		}
		repos := []RepositoryContext{{Name: "app", WorkspaceDir: "app"}}
		if found, ok := DetectStaticHTMLPrototype(root, nil, repos); ok || found.SourcePath != "" {
			t.Fatalf("fallback dir %s with a repo checkout must be skipped: ok=%v found=%+v", dir, ok, found)
		}
	}
}

func TestDetectStaticHTMLPrototypeRepoDirExcluded(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writePrototypeFile(t, root, "prototype/index.html", "<!doctype html><html><body>checkout</body></html>")
	repos := []RepositoryContext{{Name: "proto", WorkspaceDir: "prototype"}}
	if found, ok := DetectStaticHTMLPrototype(root, nil, repos); ok {
		t.Fatalf("repository checkout dir must be excluded, got %+v", found)
	}
}

func TestDetectStaticHTMLPrototypeRejectsGeneratedPages(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"bundler-marker":   `<!doctype html><html><body><script src="%PUBLIC_URL%/app.js"></script></body></html>`,
		"framework-script": `<!doctype html><html><body><script type="module" src="/src/main.tsx"></script></body></html>`,
	}
	for name, body := range cases {
		root := t.TempDir()
		writePrototypeFile(t, root, "prototype/index.html", body)
		if found, ok := DetectStaticHTMLPrototype(root, nil, nil); ok {
			t.Fatalf("%s page must be rejected, got %+v", name, found)
		}
	}
}

func TestDetectStaticHTMLPrototypeRejectsFrontendProject(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writePrototypeFile(t, root, "prototype/index.html", "<!doctype html><html><body>react</body></html>")
	writePrototypeFile(t, root, "prototype/package.json", `{"dependencies":{"react":"18.3.1","react-dom":"18.3.1"}}`)
	if found, ok := DetectStaticHTMLPrototype(root, nil, nil); ok {
		t.Fatalf("frontend project must be rejected, got %+v", found)
	}
}

func TestDetectStaticHTMLPrototypeFingerprintChanges(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writePrototypeFile(t, root, "index.html", "<!doctype html><html><body>v1</body></html>")
	writePrototypeFile(t, root, "styles.css", "body{color:red}")

	first, ok := DetectStaticHTMLPrototype(root, nil, nil)
	if !ok {
		t.Fatal("expected workspace root prototype")
	}
	if first.SourcePath != "." || first.IndexFile != "index.html" {
		t.Fatalf("root prototype path: %+v", first)
	}
	again, ok := DetectStaticHTMLPrototype(root, nil, nil)
	if !ok || again.Fingerprint != first.Fingerprint {
		t.Fatalf("fingerprint must be stable: %q vs %q", first.Fingerprint, again.Fingerprint)
	}
	writePrototypeFile(t, root, "styles.css", "body{color:blue}")
	changed, ok := DetectStaticHTMLPrototype(root, nil, nil)
	if !ok {
		t.Fatal("expected prototype after edit")
	}
	if changed.Fingerprint == first.Fingerprint {
		t.Fatal("fingerprint must change when content changes")
	}
}

func TestDetectStaticHTMLPrototypeRejectsSymlinksAndAllowsDoubleDotFilename(t *testing.T) {
	t.Parallel()
	const doc = "<!doctype html><html><body>ok</body></html>"

	t.Run("symlinked index file rejected", func(t *testing.T) {
		root := t.TempDir()
		outside := filepath.Join(t.TempDir(), "outside.html")
		if err := os.WriteFile(outside, []byte(doc), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "prototype"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(root, "prototype", "index.html")); err != nil {
			t.Fatal(err)
		}
		if found, ok := DetectStaticHTMLPrototype(root, nil, nil); ok {
			t.Fatalf("symlinked prototype file detected: %+v", found)
		}
		if found, ok := DetectStaticHTMLPrototype(root, []string{"prototype/index.html"}, nil); ok {
			t.Fatalf("explicit symlinked prototype file detected: %+v", found)
		}
	})

	t.Run("symlinked dir rejected", func(t *testing.T) {
		root := t.TempDir()
		outsideDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(outsideDir, "index.html"), []byte(doc), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, filepath.Join(root, "prototype")); err != nil {
			t.Fatal(err)
		}
		if found, ok := DetectStaticHTMLPrototype(root, nil, nil); ok {
			t.Fatalf("symlinked prototype dir detected: %+v", found)
		}
		if found, ok := DetectStaticHTMLPrototype(root, []string{"prototype/index.html"}, nil); ok {
			t.Fatalf("explicit symlinked prototype dir detected: %+v", found)
		}
	})

	t.Run("double dot inside segment allowed", func(t *testing.T) {
		root := t.TempDir()
		writePrototypeFile(t, root, "v1..v2/index.html", doc)
		if found, ok := DetectStaticHTMLPrototype(root, []string{"v1..v2/index.html"}, nil); !ok || found.SourcePath != "v1..v2" || found.IndexFile != "index.html" {
			t.Fatalf("artifact v1..v2: ok=%v found=%+v", ok, found)
		}
		if found, ok := DetectStaticHTMLPrototype(root, nil, nil); !ok || found.SourcePath != "v1..v2" || found.IndexFile != "index.html" {
			t.Fatalf("detected v1..v2: ok=%v found=%+v", ok, found)
		}
	})

	t.Run("double dot filename allowed for explicit artifact", func(t *testing.T) {
		root := t.TempDir()
		writePrototypeFile(t, root, "prototype/a..b.html", doc)
		if found, ok := DetectStaticHTMLPrototype(root, []string{"prototype/a..b.html"}, nil); !ok || found.SourcePath != "prototype" || found.IndexFile != "a..b.html" {
			t.Fatalf("artifact a..b.html: ok=%v found=%+v", ok, found)
		}
	})

	t.Run("escaping and absolute artifacts rejected", func(t *testing.T) {
		root := t.TempDir()
		writePrototypeFile(t, root, "outside.html", doc)
		for _, artifact := range []string{"../outside.html", "/etc/passwd.html"} {
			if found, ok := DetectStaticHTMLPrototype(root, []string{artifact}, nil); ok {
				t.Fatalf("artifact %q should be rejected, got %+v", artifact, found)
			}
		}
	})
}
