package preview

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/repo"
)

func TestFailDoesNotOverwriteReadyPreview(t *testing.T) {
	store, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	svc := NewService(store, NewDBStore(store), Config{
		PublicScheme: "http", FinalizationTimeout: time.Minute,
		DefaultRetention: time.Hour, MaxFiles: 20, MaxCompressed: 1 << 20, MaxExpanded: 1 << 20,
	})
	preview := domain.RunPreview{
		ID: "preview-ready-cas", RunID: "run-ready-cas", Kind: domain.PreviewKindStatic,
		Status: domain.PreviewReady, SourcePath: "dist", EntryFile: "index.html",
		StorageKey: "abc", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := store.PutPreview(preview); err != nil {
		t.Fatal(err)
	}
	svc.Fail(preview, errors.New("stale archiver"))
	got, ok := store.Preview(preview.ID)
	if !ok || got.Status != domain.PreviewReady {
		t.Fatalf("ready preview overwritten: %+v", got)
	}
}

func TestAcceptUploadTransitionsPendingPreviewToReady(t *testing.T) {
	store, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	svc := NewService(store, NewDBStore(store), Config{
		PublicScheme: "http", FinalizationTimeout: time.Minute,
		DefaultRetention: time.Hour, MaxFiles: 20, MaxCompressed: 1 << 20, MaxExpanded: 1 << 20,
	})
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "dist", "index.html"), []byte("<html>pending</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if _, err := ArchiveDir(workspace, "dist", "index.html", svc.limits(), &archive); err != nil {
		t.Fatal(err)
	}
	run := domain.Run{ID: "run-upload-pending", Status: "succeeded"}
	if err := store.PutRun(run); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	preview := domain.RunPreview{
		ID: "preview-upload-pending", RunID: run.ID, Kind: domain.PreviewKindStatic,
		Status: domain.PreviewPending, EntryFile: "index.html",
		UploadTokenHash: hashToken("upload-token"),
		CreatedAt:       now, UpdatedAt: now,
	}
	if err := store.PutPreview(preview); err != nil {
		t.Fatal(err)
	}
	if err := svc.AcceptUpload(context.Background(), preview.ID, "", "upload-token", bytes.NewReader(archive.Bytes())); err != nil {
		t.Fatalf("AcceptUpload from pending: %v", err)
	}
	got, ok := store.Preview(preview.ID)
	if !ok || got.Status != domain.PreviewReady || got.StorageKey == "" {
		t.Fatalf("uploaded pending preview = ok:%v %+v", ok, got)
	}
	obj, _, err := svc.store.Open(context.Background(), got.StorageKey)
	if err != nil {
		t.Fatalf("stored blob missing: %v", err)
	}
	_ = obj.Close()
}

func TestConcurrentArchiveLocalKeepsReady(t *testing.T) {
	store, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	svc := NewService(store, NewDBStore(store), Config{
		PublicScheme: "http", FinalizationTimeout: time.Minute,
		DefaultRetention: time.Hour, MaxFiles: 20, MaxCompressed: 1 << 20, MaxExpanded: 1 << 20,
	})
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "dist", "index.html"), []byte("<html>ok</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	run := domain.Run{
		ID: "run-archive-cas", Status: "succeeded",
		WorkflowSnapshot: domain.WorkflowDefinition{Preview: &domain.PreviewContract{Enabled: true, Kind: "static", SourcePath: "dist"}},
	}
	if err := store.PutRun(run); err != nil {
		t.Fatal(err)
	}
	preview := domain.RunPreview{
		ID: repo.NewPreviewID(run.ID), RunID: run.ID, Kind: domain.PreviewKindStatic,
		Status: domain.PreviewPending, SourcePath: "dist", EntryFile: "index.html",
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := store.PutPreview(preview); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := svc.ArchiveLocal(context.Background(), run, preview, workspace)
			if err != nil {
				svc.Fail(preview, err)
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	got, ok := store.PreviewByRun(run.ID)
	if !ok || got.Status != domain.PreviewReady {
		t.Fatalf("concurrent archive lost ready state: %+v", got)
	}
	for err := range errs {
		if err != nil && err != ErrPreviewBusy && err != ErrPreviewGone {
			t.Fatalf("unexpected archive error: %v", err)
		}
	}
}

func TestOnArchiveTaskCompletedRejectsStaleToken(t *testing.T) {
	store, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	svc := NewService(store, NewDBStore(store), Config{
		PublicScheme: "http", FinalizationTimeout: time.Minute,
		DefaultRetention: time.Hour, MaxFiles: 20, MaxCompressed: 1 << 20, MaxExpanded: 1 << 20,
	})
	now := time.Now().UTC()
	preview := domain.RunPreview{
		ID: "preview-stale-token", RunID: "run-stale-token", Kind: domain.PreviewKindStatic,
		Status: domain.PreviewArchiving, SourcePath: "dist", EntryFile: "index.html",
		UploadTokenHash: hashToken("live-token"), CreatedAt: now, UpdatedAt: now,
	}
	if err := store.PutPreview(preview); err != nil {
		t.Fatal(err)
	}
	task := domain.RunnerTask{
		Action: domain.RunnerTaskActionArchivePreview,
		Status: domain.RunnerTaskFailed,
		RunID:  preview.RunID,
		Error:  "boom",
		PreviewArchive: &domain.RunnerPreviewArchiveSpec{
			PreviewID:   preview.ID,
			UploadToken: "stale-token",
		},
	}
	svc.OnArchiveTaskCompleted(task)
	if got, ok := store.Preview(preview.ID); !ok || got.Status != domain.PreviewArchiving {
		t.Fatalf("stale token changed preview: ok=%v %+v", ok, got)
	}
	task.PreviewArchive = nil
	svc.OnArchiveTaskCompleted(task)
	if got, ok := store.Preview(preview.ID); !ok || got.Status != domain.PreviewArchiving {
		t.Fatalf("missing token changed preview: ok=%v %+v", ok, got)
	}
}

func TestPublicOriginForwardedProtoAndFallback(t *testing.T) {
	store, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)

	svc := NewService(store, nil, Config{})
	req := httptest.NewRequest("GET", "http://app.example/x", nil)
	req.Host = "app.example"
	req.TLS = nil
	req.Header.Set("X-Forwarded-Proto", "https, http")
	if scheme, host := svc.publicOrigin(req); scheme != "https" || host != "app.example" {
		t.Fatalf("forwarded https publicOrigin = (%q, %q), want (https, app.example)", scheme, host)
	}

	cfgSvc := NewService(store, nil, Config{PublicScheme: "https", PublicHost: "preview.example"})
	req2 := httptest.NewRequest("GET", "http://app.example/x", nil)
	req2.Header.Set("X-Forwarded-Proto", "http")
	if scheme, host := cfgSvc.publicOrigin(req2); scheme != "http" || host != "preview.example" {
		t.Fatalf("forwarded http override = (%q, %q), want (http, preview.example)", scheme, host)
	}

	if scheme, host := svc.publicOrigin(nil); scheme != "https" || host != "127.0.0.1" {
		t.Fatalf("nil request fallback = (%q, %q), want (https, 127.0.0.1)", scheme, host)
	}
}

func TestPreviewsRepoCASAndBlobGC(t *testing.T) {
	store, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	now := time.Now().UTC()

	t.Run("MarkPreviewReadyIfArchivingWithToken preserves backend URL and checks token", func(t *testing.T) {
		p := domain.RunPreview{
			ID: "cas-ready", RunID: "cas-ready-run", Kind: domain.PreviewKindStatic,
			Status: domain.PreviewArchiving, BackendURL: "https://keep.example",
			UploadTokenHash: hashToken("tok"), CreatedAt: now, UpdatedAt: now,
		}
		if err := store.PutPreview(p); err != nil {
			t.Fatal(err)
		}
		ready := p
		ready.Status = domain.PreviewReady
		ready.BackendURL = ""
		if ok, err := store.MarkPreviewReadyIfArchivingWithToken(ready, hashToken("wrong")); err != nil || ok {
			t.Fatalf("wrong token ok=%v err=%v, want false nil", ok, err)
		}
		if got, _ := store.Preview(p.ID); got.Status != domain.PreviewArchiving {
			t.Fatalf("wrong token mutated status = %q", got.Status)
		}
		if ok, err := store.MarkPreviewReadyIfArchivingWithToken(ready, hashToken("tok")); err != nil || !ok {
			t.Fatalf("matching token ok=%v err=%v, want true nil", ok, err)
		}
		got, ok := store.Preview(p.ID)
		if !ok || got.Status != domain.PreviewReady || got.BackendURL != "https://keep.example" || got.UploadTokenHash != "" {
			t.Fatalf("updated preview = ok:%v %+v", ok, got)
		}
	})

	t.Run("ExpireReadyPreview expires only due ready rows", func(t *testing.T) {
		p := domain.RunPreview{
			ID: "cas-expire", RunID: "cas-expire-run", Kind: domain.PreviewKindStatic,
			Status: domain.PreviewReady, StorageKey: "k1", ReplacedStorageKey: "k2",
			ExpiresAt: now.Add(time.Hour), CreatedAt: now, UpdatedAt: now,
		}
		if err := store.PutPreview(p); err != nil {
			t.Fatal(err)
		}
		if _, _, ok, err := store.ExpireReadyPreview(p.ID, now); err != nil || ok {
			t.Fatalf("future expire ok=%v err=%v, want false nil", ok, err)
		}
		p.ExpiresAt = now.Add(-time.Minute)
		if err := store.PutPreview(p); err != nil {
			t.Fatal(err)
		}
		oldKey, replacedKey, ok, err := store.ExpireReadyPreview(p.ID, now)
		if err != nil || !ok || oldKey != "k1" || replacedKey != "k2" {
			t.Fatalf("due expire = (%q, %q, %v, %v), want (k1, k2, true, nil)", oldKey, replacedKey, ok, err)
		}
		if got, _ := store.Preview(p.ID); got.Status != domain.PreviewExpired {
			t.Fatalf("status = %q, want expired", got.Status)
		}
	})

	t.Run("SkipPreviewIfOpen handles absent, open, and settled statuses", func(t *testing.T) {
		oldKey, replacedKey, ok, err := store.SkipPreviewIfOpen(domain.RunPreview{
			ID: "cas-skip-absent", RunID: "cas-skip-absent-run", Kind: domain.PreviewKindStatic,
		})
		if err != nil || !ok || oldKey != "" || replacedKey != "" {
			t.Fatalf("absent skip = (%q,%q,%v,%v)", oldKey, replacedKey, ok, err)
		}
		got, exists := store.Preview("cas-skip-absent")
		if !exists || got.Status != domain.PreviewSkipped {
			t.Fatalf("inserted skipped row = exists:%v %+v", exists, got)
		}

		arch := domain.RunPreview{
			ID: "cas-skip-arch", RunID: "cas-skip-arch-run", Kind: domain.PreviewKindStatic,
			Status: domain.PreviewArchiving, StorageKey: "sk-arch", ReplacedStorageKey: "sk-rep",
			CreatedAt: now, UpdatedAt: now,
		}
		if err := store.PutPreview(arch); err != nil {
			t.Fatal(err)
		}
		oldKey, replacedKey, ok, err = store.SkipPreviewIfOpen(domain.RunPreview{
			ID: arch.ID, RunID: arch.RunID, Kind: domain.PreviewKindStatic, ErrorText: "skipped",
		})
		if err != nil || !ok || oldKey != "sk-arch" || replacedKey != "sk-rep" {
			t.Fatalf("archiving skip = (%q,%q,%v,%v)", oldKey, replacedKey, ok, err)
		}
		if got, _ := store.Preview(arch.ID); got.Status != domain.PreviewSkipped || got.StorageKey != "" || got.ErrorText != "skipped" {
			t.Fatalf("skipped archiving = %+v", got)
		}

		settled := []string{
			domain.PreviewReady, domain.PreviewSkipped, domain.PreviewDeleted,
			domain.PreviewDeleting, domain.PreviewExpired,
		}
		for i, st := range settled {
			p := domain.RunPreview{
				ID: "cas-settle-" + string(rune('a'+i)), RunID: "cas-settle-run-" + string(rune('a'+i)),
				Kind: domain.PreviewKindStatic, Status: st, StorageKey: "keep-" + st,
				CreatedAt: now, UpdatedAt: now,
			}
			if err := store.PutPreview(p); err != nil {
				t.Fatal(err)
			}
			if _, _, ok, err := store.SkipPreviewIfOpen(domain.RunPreview{
				ID: p.ID, RunID: p.RunID, Kind: domain.PreviewKindStatic,
			}); err != nil || ok {
				t.Fatalf("status %q skip ok=%v err=%v, want false nil", st, ok, err)
			}
			if got, _ := store.Preview(p.ID); got.Status != st {
				t.Fatalf("status %q changed to %q", st, got.Status)
			}
		}
	})

	t.Run("DeletePreviewBlobIfUnreferenced respects storage_key and replaced_storage_key references", func(t *testing.T) {
		sha := strings.Repeat("a", 64)
		key := "blob-key-1"
		if err := store.PutPreviewBlob(sha, []byte("bundle")); err != nil {
			t.Fatal(err)
		}
		p := domain.RunPreview{
			ID: "cas-blob-1", RunID: "cas-blob-run-1", Kind: domain.PreviewKindStatic,
			Status: domain.PreviewReady, StorageKey: key, CreatedAt: now, UpdatedAt: now,
		}
		if err := store.PutPreview(p); err != nil {
			t.Fatal(err)
		}
		if deleted, err := store.DeletePreviewBlobIfUnreferenced(key, sha); err != nil || deleted {
			t.Fatalf("referenced by storage_key deleted=%v err=%v", deleted, err)
		}
		if _, _, ok := store.PreviewBlob(sha); !ok {
			t.Fatal("blob removed while referenced by storage_key")
		}

		// Move reference to replaced_storage_key on a pending row.
		p.Status = domain.PreviewPending
		p.StorageKey = "other-key"
		p.ReplacedStorageKey = key
		if err := store.PutPreview(p); err != nil {
			t.Fatal(err)
		}
		if deleted, err := store.DeletePreviewBlobIfUnreferenced(key, sha); err != nil || deleted {
			t.Fatalf("referenced by replaced_storage_key deleted=%v err=%v", deleted, err)
		}
		if _, _, ok := store.PreviewBlob(sha); !ok {
			t.Fatal("blob removed while referenced by replaced_storage_key")
		}

		// Unreference and confirm deletion.
		p.ReplacedStorageKey = ""
		if err := store.PutPreview(p); err != nil {
			t.Fatal(err)
		}
		if deleted, err := store.DeletePreviewBlobIfUnreferenced(key, sha); err != nil || !deleted {
			t.Fatalf("unreferenced delete deleted=%v err=%v, want true nil", deleted, err)
		}
		if _, _, ok := store.PreviewBlob(sha); ok {
			t.Fatal("unreferenced blob still exists")
		}
	})
}
