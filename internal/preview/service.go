package preview

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"agentflow/internal/domain"
)

// Host is the engine-facing callback surface. The preview package never
// imports engine, so finish/cleanup stay on the existing engine paths.
type Host interface {
	RunWorkspace(runID string) string
	// RunWorkspaceFacts reports what the run's execution machine found in
	// its workspace; ok is false when RunWorkspace must be inspected instead.
	RunWorkspaceFacts(runID string) (domain.RunnerWorkspaceFacts, bool)
	QueuePreviewArchive(run domain.Run, spec domain.RunnerPreviewArchiveSpec) error
	CancelPreviewArchive(runID string)
	ReleaseWorkspace(runID string)
	AppendRunEvent(runID, typ, msg string)
}

type localWorkspaceHost interface {
	LocalRunWorkspace(run domain.Run) (string, string)
}

type Service struct {
	repo       Repository
	store      Store
	cfg        Config
	host       Host
	now        Clock
	finalizeMu sync.Mutex
	archiveMu  sync.Mutex
	archiving  map[string]struct{}
	// staticFingerprints remembers the prototype content last archived per run, so
	// an unchanged prototype is not re-archived after every node.
	staticFingerprints map[string]string
	routedMu           sync.Mutex
	routed             map[string]bool
}

func NewService(st Repository, store Store, cfg Config) *Service {
	if store == nil {
		store = NewDBStore(st)
	}
	return &Service{repo: st, store: store, cfg: cfg, now: utcNow}
}

func (s *Service) SetHost(h Host) { s.host = h }

func (s *Service) localArchiveWorkspace(run domain.Run) (string, bool) {
	if s.host == nil {
		return "", false
	}
	if localHost, ok := s.host.(localWorkspaceHost); ok {
		workspace, reason := localHost.LocalRunWorkspace(run)
		return workspace, reason == "" && strings.TrimSpace(workspace) != ""
	}
	return s.host.RunWorkspace(run.ID), true
}

func (s *Service) Enabled() bool { return s != nil }

func (s *Service) Config() Config {
	if s == nil {
		return Config{}
	}
	return s.cfg
}

func (s *Service) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return utcNow()
}

func (s *Service) limits() Limits {
	return Limits{MaxFiles: s.cfg.MaxFiles, MaxCompressed: s.cfg.MaxCompressed, MaxExpanded: s.cfg.MaxExpanded}
}

// BeginFinalization records a pending preview and holds workspace cleanup.
// It returns true when the caller must not delete the workspace yet.
// A preview that is already ready, skipped, or gone is left as it is.
func (s *Service) BeginFinalization(run domain.Run) bool {
	return s.beginFinalization(run, false)
}

// ArchiveBuiltPreview starts the static preview when the build node succeeds,
// including while a later human gate is still open. A new successful build
// replaces a finished bundle. An archive already in progress is left alone.
func (s *Service) ArchiveBuiltPreview(run domain.Run) bool {
	return s.beginFinalization(run, true)
}

func (s *Service) beginFinalization(run domain.Run, fromBuild bool) bool {
	if !s.Enabled() {
		return false
	}
	contract := run.WorkflowSnapshot.Preview
	if !contract.Static() {
		return false
	}
	s.finalizeMu.Lock()
	defer s.finalizeMu.Unlock()
	runnerID := strings.TrimSpace(run.ExecutionContext.ExecutionRunnerID)
	isRunner := runnerID != "" && run.ExecutionContext.ExecutionMode == domain.ExecutionModeRunner
	localWorkspace := ""
	if !isRunner && s.host != nil {
		workspace, owned := s.localArchiveWorkspace(run)
		if !owned {
			return false
		}
		localWorkspace = workspace
	}
	source := run.BuiltPreviewSource()
	if _, err := SanitizeRelPath(source); err != nil {
		s.failNew(run, contract, err)
		return false
	}
	if _, err := SanitizeRelPath(contract.Index()); err != nil {
		s.failNew(run, contract, err)
		return false
	}
	now := s.clock()
	preview := domain.RunPreview{
		ID:            domain.PreviewID(run.ID),
		RunID:         run.ID,
		ProjectID:     run.WorkflowSnapshot.ProjectID,
		Kind:          contract.KindOrStatic(),
		Status:        domain.PreviewPending,
		SourcePath:    source,
		EntryFile:     contract.Index(),
		SPAFallback:   contract.SPAFallback,
		OwnerRunnerID: runnerID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	baseStatus := ""
	if existing, ok := s.repo.PreviewByRun(run.ID); ok {
		switch existing.Status {
		case domain.PreviewPending, domain.PreviewArchiving:
			return existing.ActiveHold()
		case domain.PreviewReady, domain.PreviewSkipped, domain.PreviewDeleted, domain.PreviewDeleting, domain.PreviewExpired:
			if !fromBuild {
				return false
			}
		}
		baseStatus = existing.Status
		preview = existing
		if existing.Status == domain.PreviewReady && existing.StorageKey != "" {
			preview.ReplacedStorageKey, preview.ReplacedPreviewJSON = marshalReplacedPreview(existing)
		} else {
			preview.ReplacedStorageKey = ""
			preview.ReplacedPreviewJSON = ""
		}
		preview.Status = domain.PreviewPending
		preview.SourcePath = source
		preview.EntryFile = contract.Index()
		preview.SPAFallback = contract.SPAFallback
		preview.OwnerRunnerID = runnerID
		preview.ErrorText = ""
		preview.StorageKey = ""
		preview.ContentSHA256 = ""
		preview.CompressedSize = 0
		preview.ExpandedSize = 0
		preview.FileCount = 0
		preview.UploadTokenHash = ""
		preview.UploadExpiresAt = time.Time{}
		preview.ArchiveLeaseUntil = time.Time{}
		preview.CreatedAt = now
		preview.UpdatedAt = now
	}
	// The build node already decided this workspace has a frontend. Runner
	// workspaces are not on the control plane, so a missing local checkout
	// must not turn a finished build into a skip.
	if !fromBuild && !preview.HasRepositorySites() && s.host != nil {
		skip := false
		if facts, ok := s.host.RunWorkspaceFacts(run.ID); ok {
			skip = !facts.Frontend
		} else {
			skip = s.shouldSkipNonFrontend(run, localWorkspace)
		}
		if skip {
			s.Skip(run, "工作区没有前端工程，已跳过预览")
			return false
		}
	}
	if err := s.commitPreview(preview, baseStatus); err != nil {
		log.Printf("preview create %s: %v", run.ID, err)
		return false
	}
	until := now.Add(s.cfg.FinalizationTimeout)
	if err := s.repo.SetRunWorkspaceCleanupHold(run.ID, until); err != nil {
		log.Printf("preview hold %s: %v", run.ID, err)
		s.Fail(preview, err)
		return false
	}
	s.event(run.ID, "preview.archive.queued", "preview finalizer queued for "+source)
	if s.host == nil {
		return true
	}
	if isRunner {
		token, hash, err := newOpaqueToken()
		if err != nil {
			s.Fail(preview, err)
			return false
		}
		preview.Status = domain.PreviewArchiving
		preview.UploadTokenHash = hash
		preview.UploadMaxBytes = s.cfg.MaxCompressed
		preview.UploadExpiresAt = until
		preview.OwnerRunnerID = runnerID
		if err := s.commitPreview(preview, domain.PreviewPending); err != nil {
			s.Fail(preview, err)
			return false
		}
		spec := domain.RunnerPreviewArchiveSpec{
			PreviewID:   preview.ID,
			RunID:       run.ID,
			SourcePath:  source,
			IndexFile:   contract.Index(),
			SPAFallback: contract.SPAFallback,
			MaxFiles:    s.cfg.MaxFiles,
			MaxBytes:    s.cfg.MaxCompressed,
			UploadURL:   "/runners/previews/" + preview.ID + "/content",
			UploadToken: token,
		}
		if err := s.host.QueuePreviewArchive(run, spec); err != nil {
			s.Fail(preview, err)
			return false
		}
		s.event(run.ID, "preview.archive.started", "waiting for runner to archive "+source)
		return true
	}
	go s.finalizeLocal(run, preview)
	return true
}

// ArchiveStaticPreview publishes a hand-written HTML prototype that needs no
// build step, so a design LOOP serves its page without a preview build node.
// It returns true while the preview still holds the workspace.
func (s *Service) ArchiveStaticPreview(run domain.Run, sourcePath, indexFile, fingerprint string) bool {
	if !s.Enabled() || run.WorkflowSnapshot.Preview.Static() {
		return false
	}
	s.finalizeMu.Lock()
	defer s.finalizeMu.Unlock()
	runnerID := strings.TrimSpace(run.ExecutionContext.ExecutionRunnerID)
	isRunner := runnerID != "" && run.ExecutionContext.ExecutionMode == domain.ExecutionModeRunner
	if !isRunner && s.host != nil {
		if _, owned := s.localArchiveWorkspace(run); !owned {
			return false
		}
	}
	source, err := SanitizeSourcePath(sourcePath)
	if err != nil {
		return false
	}
	index, err := SanitizeRelPath(indexFile)
	if err != nil {
		return false
	}
	now := s.clock()
	preview := domain.RunPreview{
		ID:            domain.PreviewID(run.ID),
		RunID:         run.ID,
		ProjectID:     cmp.Or(strings.TrimSpace(run.ExecutionContext.ProjectID), strings.TrimSpace(run.WorkflowSnapshot.ProjectID)),
		Kind:          domain.PreviewKindStatic,
		Status:        domain.PreviewPending,
		SourcePath:    source,
		EntryFile:     index,
		OwnerRunnerID: runnerID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	baseStatus := ""
	if existing, ok := s.repo.PreviewByRun(run.ID); ok {
		switch existing.Status {
		case domain.PreviewPending, domain.PreviewArchiving:
			return existing.ActiveHold()
		case domain.PreviewDeleted, domain.PreviewDeleting, domain.PreviewExpired:
			// A deleted or expired preview stays gone; only an explicit run
			// retry revives it through the normal finalizer.
			return false
		case domain.PreviewReady:
			if fingerprint != "" && existing.SourcePath == source && existing.EntryFile == index && s.staticFingerprint(run.ID) == fingerprint {
				return false
			}
		}
		baseStatus = existing.Status
		if existing.Status == domain.PreviewReady && existing.StorageKey != "" {
			existing.ReplacedStorageKey, existing.ReplacedPreviewJSON = marshalReplacedPreview(existing)
		} else {
			existing.ReplacedStorageKey, existing.ReplacedPreviewJSON = "", ""
		}
		existing.Status = domain.PreviewPending
		existing.Kind = domain.PreviewKindStatic
		existing.SourcePath = source
		existing.EntryFile = index
		existing.SPAFallback = false
		existing.OwnerRunnerID = runnerID
		existing.StorageKey = ""
		existing.ContentSHA256 = ""
		existing.CompressedSize = 0
		existing.ExpandedSize = 0
		existing.FileCount = 0
		existing.ErrorText = ""
		existing.UploadTokenHash = ""
		existing.UploadExpiresAt = time.Time{}
		existing.ArchiveLeaseUntil = time.Time{}
		existing.CreatedAt = now
		existing.UpdatedAt = now
		preview = existing
	}
	if err := s.commitPreview(preview, baseStatus); err != nil {
		log.Printf("preview static create %s: %v", run.ID, err)
		return false
	}
	s.rememberStaticFingerprint(run.ID, fingerprint)
	// The archive reads the workspace, so hold it for this run even when the
	// caller detected the prototype after a node rather than at settle time.
	until := now.Add(s.cfg.FinalizationTimeout)
	if err := s.repo.SetRunWorkspaceCleanupHold(run.ID, until); err != nil {
		log.Printf("preview hold %s: %v", run.ID, err)
		s.Fail(preview, err)
		return false
	}
	s.event(run.ID, "preview.archive.queued", "preview finalizer queued for "+source)
	if s.host == nil {
		return true
	}
	if isRunner {
		token, hash, err := newOpaqueToken()
		if err != nil {
			s.Fail(preview, err)
			return false
		}
		preview.Status = domain.PreviewArchiving
		preview.UploadTokenHash = hash
		preview.UploadMaxBytes = s.cfg.MaxCompressed
		preview.UploadExpiresAt = until
		preview.OwnerRunnerID = runnerID
		if err := s.commitPreview(preview, domain.PreviewPending); err != nil {
			s.Fail(preview, err)
			return false
		}
		spec := domain.RunnerPreviewArchiveSpec{
			PreviewID:   preview.ID,
			RunID:       run.ID,
			SourcePath:  source,
			IndexFile:   index,
			MaxFiles:    s.cfg.MaxFiles,
			MaxBytes:    s.cfg.MaxCompressed,
			UploadURL:   "/runners/previews/" + preview.ID + "/content",
			UploadToken: token,
		}
		if err := s.host.QueuePreviewArchive(run, spec); err != nil {
			s.Fail(preview, err)
			return false
		}
		s.event(run.ID, "preview.archive.started", "waiting for runner to archive "+source)
		return true
	}
	go s.finalizeLocal(run, preview)
	return true
}

func (s *Service) staticFingerprint(runID string) string {
	s.archiveMu.Lock()
	defer s.archiveMu.Unlock()
	return s.staticFingerprints[runID]
}

func (s *Service) rememberStaticFingerprint(runID, fingerprint string) {
	s.archiveMu.Lock()
	defer s.archiveMu.Unlock()
	if s.staticFingerprints == nil {
		s.staticFingerprints = map[string]string{}
	}
	if fingerprint == "" {
		delete(s.staticFingerprints, runID)
		return
	}
	s.staticFingerprints[runID] = fingerprint
}

func (s *Service) clearStaticFingerprint(runID string) {
	s.archiveMu.Lock()
	defer s.archiveMu.Unlock()
	delete(s.staticFingerprints, runID)
}

func marshalReplacedPreview(prev domain.RunPreview) (string, string) {
	prev.ReplacedStorageKey = ""
	prev.ReplacedPreviewJSON = ""
	prev.UploadTokenHash = ""
	prev.UploadExpiresAt = time.Time{}
	prev.ArchiveLeaseUntil = time.Time{}
	raw, err := json.Marshal(prev)
	if err != nil {
		return prev.StorageKey, ""
	}
	return prev.StorageKey, string(raw)
}

func (s *Service) deleteBlobIfUnreferenced(key string) {
	if key == "" || s.store == nil {
		return
	}
	if _, isDB := s.store.(*DBStore); isDB {
		if _, err := s.repo.DeletePreviewBlobIfUnreferenced(key, ContentKey(key)); err != nil {
			log.Printf("preview delete blob %s: %v", key, err)
		}
		return
	}
	if n, err := s.repo.CountReadyStorageKey(key); err == nil && n == 0 {
		if delErr := s.store.Delete(context.Background(), key); delErr != nil {
			log.Printf("preview delete blob %s: %v", key, delErr)
		}
	}
}

func (s *Service) commitPreview(preview domain.RunPreview, expectedStatus string) error {
	if expectedStatus == "" {
		ok, err := s.repo.CASPreviewIfStatus(preview)
		if err != nil {
			return err
		}
		if !ok {
			return ErrPreviewGone
		}
		return nil
	}
	ok, err := s.repo.CASPreviewIfStatus(preview, expectedStatus)
	if err != nil {
		return err
	}
	if !ok {
		return ErrPreviewGone
	}
	return nil
}

func (s *Service) tryLocalArchive(id string) bool {
	s.archiveMu.Lock()
	defer s.archiveMu.Unlock()
	if s.archiving == nil {
		s.archiving = map[string]struct{}{}
	}
	if _, ok := s.archiving[id]; ok {
		return false
	}
	s.archiving[id] = struct{}{}
	return true
}

func (s *Service) endLocalArchive(id string) {
	s.archiveMu.Lock()
	delete(s.archiving, id)
	s.archiveMu.Unlock()
}

func (s *Service) finalizeLocal(run domain.Run, preview domain.RunPreview) {
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.FinalizationTimeout)
	defer cancel()
	workspace, owned := s.localArchiveWorkspace(run)
	if !owned {
		return
	}
	if err := s.ArchiveLocal(ctx, run, preview, workspace); err != nil && !errors.Is(err, ErrPreviewBusy) && !errors.Is(err, ErrPreviewGone) {
		s.Fail(preview, err)
	}
}

func (s *Service) ArchiveLocal(ctx context.Context, run domain.Run, preview domain.RunPreview, workspace string) error {
	if strings.TrimSpace(workspace) == "" {
		return errors.New("run workspace is not available for preview archive")
	}
	if !s.tryLocalArchive(preview.ID) {
		return ErrPreviewBusy
	}
	defer s.endLocalArchive(preview.ID)
	lease := s.cfg.FinalizationTimeout
	if lease <= 0 {
		lease = DefaultFinalizeAfter
	}
	live, claimed, err := s.repo.ClaimPreviewArchive(preview.ID, s.clock(), s.clock().Add(lease))
	if err != nil {
		return err
	}
	if !claimed {
		return ErrPreviewBusy
	}
	preview = live
	s.event(run.ID, "preview.archive.started", "archiving "+preview.SourcePath)
	tmp, err := os.CreateTemp("", "preview-*.tar.zst")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}()
	result, err := ArchiveDir(workspace, preview.SourcePath, preview.EntryFile, s.limits(), tmp)
	if err != nil {
		if run.WorkflowSnapshot.Preview.Static() && !preview.HasRepositorySites() && s.skipIfNonFrontend(run, workspace, err) {
			return nil
		}
		return err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	updated, err := s.repo.SetPreviewArchivingStorageKeyIfToken(preview.ID, result.StorageKey, preview.UploadTokenHash)
	if err != nil {
		return err
	}
	if !updated {
		return ErrPreviewGone
	}
	if err := s.store.Put(ctx, result.StorageKey, tmp, result.CompressedSize, result.SHA256); err != nil {
		return err
	}
	return s.markReady(preview, result, run)
}

func (s *Service) AcceptUpload(ctx context.Context, previewID, runnerID, token string, body io.Reader) error {
	preview, ok := s.repo.Preview(previewID)
	if !ok {
		return errors.New("preview not found")
	}
	if preview.OwnerRunnerID != "" && preview.OwnerRunnerID != runnerID {
		return errors.New("preview upload runner mismatch")
	}
	if preview.UploadTokenHash == "" || !tokenHashEqual(token, preview.UploadTokenHash) {
		return errors.New("preview upload token mismatch")
	}
	now := s.clock()
	if !preview.UploadExpiresAt.IsZero() && now.After(preview.UploadExpiresAt) {
		return errors.New("preview upload token expired")
	}
	if preview.Status != domain.PreviewPending && preview.Status != domain.PreviewArchiving {
		return errors.New("preview is not accepting uploads")
	}
	s.event(preview.RunID, "preview.archive.uploading", "receiving preview bundle")
	tmp, err := os.CreateTemp("", "preview-upload-*.tar.zst")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}()
	limited := &countWriter{w: tmp, limit: preview.UploadMaxBytes}
	if limited.limit <= 0 {
		limited.limit = s.cfg.MaxCompressed
	}
	if _, err := io.Copy(limited, body); err != nil {
		return err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	result, err := InspectTarZst(tmp, preview.EntryFile, s.limits())
	if err != nil {
		return err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	updated, err := s.repo.SetPreviewArchivingStorageKeyIfToken(preview.ID, result.StorageKey, preview.UploadTokenHash)
	if err != nil {
		return err
	}
	if !updated {
		return ErrPreviewGone
	}
	if err := s.store.Put(ctx, result.StorageKey, tmp, result.CompressedSize, result.SHA256); err != nil {
		return err
	}
	run, _ := s.repo.Run(preview.RunID)
	return s.markReady(preview, result, run)
}

func (s *Service) markReady(preview domain.RunPreview, result Result, run domain.Run) error {
	now := s.clock()
	retention := s.cfg.DefaultRetention
	if run.WorkflowSnapshot.Preview != nil {
		if custom := run.WorkflowSnapshot.Preview.Retention(); custom > 0 {
			retention = custom
		}
	}
	if retention <= 0 || retention > MaxRetention {
		retention = DefaultRetention
	}
	live, _ := s.repo.Preview(preview.ID)
	oldKey := cmp.Or(live.ReplacedStorageKey, preview.ReplacedStorageKey)
	expectedTokenHash := preview.UploadTokenHash
	preview.Status = domain.PreviewReady
	preview.StorageKey = result.StorageKey
	preview.ReplacedStorageKey = ""
	preview.ReplacedPreviewJSON = ""
	preview.ContentSHA256 = result.SHA256
	preview.CompressedSize = result.CompressedSize
	preview.ExpandedSize = result.ExpandedSize
	preview.FileCount = result.FileCount
	preview.EntryFile = result.EntryFile
	preview.ErrorText = ""
	preview.UploadTokenHash = ""
	preview.ArchiveLeaseUntil = time.Time{}
	preview.ExpiresAt = now.Add(retention)
	preview.UpdatedAt = now
	ok, err := s.repo.MarkPreviewReadyIfArchivingWithToken(preview, expectedTokenHash)
	if err != nil {
		return err
	}
	if !ok {
		s.deleteBlobIfUnreferenced(result.StorageKey)
		return ErrPreviewGone
	}
	if oldKey != "" && oldKey != result.StorageKey {
		s.deleteBlobIfUnreferenced(oldKey)
	}
	_ = s.repo.ClearRunWorkspaceCleanupHold(preview.RunID)
	s.event(preview.RunID, "preview.archive.ready", "static preview ready")
	if s.host != nil {
		s.host.ReleaseWorkspace(preview.RunID)
	}
	return nil
}

func (s *Service) shouldSkipNonFrontend(run domain.Run, workspace string) bool {
	if strings.TrimSpace(workspace) == "" {
		return false
	}
	if found, _ := domain.DetectFrontendProject(workspace); found {
		return false
	}
	return !previewEntryExists(workspace, run.WorkflowSnapshot.Preview)
}

func (s *Service) skipIfNonFrontend(run domain.Run, workspace string, err error) bool {
	if err == nil || !errors.Is(err, ErrMissingIndex) {
		return false
	}
	if found, _ := domain.DetectFrontendProject(workspace); found {
		return false
	}
	s.Skip(run, "工作区没有前端工程，已跳过预览")
	if s.host != nil {
		s.host.ReleaseWorkspace(run.ID)
	}
	return true
}

func previewEntryExists(workspace string, contract *domain.PreviewContract) bool {
	if strings.TrimSpace(workspace) == "" || contract == nil {
		return false
	}
	source, err := SanitizeRelPath(contract.SourceOrDist())
	if err != nil {
		return false
	}
	index, err := SanitizeRelPath(contract.Index())
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(workspace, filepath.FromSlash(source), filepath.FromSlash(index)))
	return err == nil
}

// Skip records that preview was intentionally not produced. The run stays
// succeeded; the finalizer must not revive this row as pending.
func (s *Service) Skip(run domain.Run, reason string) {
	if !s.Enabled() {
		return
	}
	contract := run.WorkflowSnapshot.Preview
	now := s.clock()
	reason = clipPreviewError(reason)
	if reason == "" {
		reason = "工作区没有前端工程，已跳过预览"
	}
	s.clearStaticFingerprint(run.ID)
	preview := domain.RunPreview{
		ID:          domain.PreviewID(run.ID),
		RunID:       run.ID,
		ProjectID:   run.WorkflowSnapshot.ProjectID,
		Kind:        contract.KindOrStatic(),
		Status:      domain.PreviewSkipped,
		SourcePath:  contractSourcePath(contract),
		EntryFile:   contract.Index(),
		SPAFallback: contractSPAFallback(contract),
		ErrorText:   reason,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	oldKey, replacedKey, ok, err := s.repo.SkipPreviewIfOpen(preview)
	if err != nil {
		log.Printf("preview skip %s: %v", run.ID, err)
		return
	}
	if !ok {
		return
	}
	s.deleteBlobIfUnreferenced(oldKey)
	if replacedKey != "" && replacedKey != oldKey {
		s.deleteBlobIfUnreferenced(replacedKey)
	}
	_ = s.repo.ClearRunWorkspaceCleanupHold(preview.RunID)
	if s.host != nil {
		s.host.CancelPreviewArchive(preview.RunID)
	}
	s.event(preview.RunID, "preview.skipped", reason)
}

func (s *Service) Fail(preview domain.RunPreview, err error) {
	if err == nil || errors.Is(err, ErrPreviewBusy) || errors.Is(err, ErrPreviewGone) {
		return
	}
	s.clearStaticFingerprint(preview.RunID)
	live, exists := s.repo.Preview(preview.ID)
	if !exists || (live.Status != domain.PreviewPending && live.Status != domain.PreviewArchiving) {
		return
	}
	newKey := live.StorageKey
	if live.ReplacedPreviewJSON != "" {
		var restored domain.RunPreview
		if json.Unmarshal([]byte(live.ReplacedPreviewJSON), &restored) == nil && restored.Status == domain.PreviewReady && restored.StorageKey != "" {
			restoredOK, putErr := s.repo.RestorePreviewIfOpen(live.ID, restored, s.clock())
			if putErr != nil {
				log.Printf("preview restore %s: %v", preview.ID, putErr)
				return
			}
			if !restoredOK {
				return
			}
			if newKey != "" && newKey != restored.StorageKey {
				s.deleteBlobIfUnreferenced(newKey)
			}
			_ = s.repo.ClearRunWorkspaceCleanupHold(preview.RunID)
			s.event(preview.RunID, "preview.archive.failed", clipPreviewError(err.Error()))
			if s.host != nil {
				s.host.ReleaseWorkspace(preview.RunID)
			}
			return
		}
	}
	msg := clipPreviewError(err.Error())
	ok, putErr := s.repo.FailPreviewIfOpen(live.ID, msg, s.clock())
	if putErr != nil {
		log.Printf("preview fail persist %s: %v", preview.ID, putErr)
		return
	}
	if !ok {
		return
	}
	s.deleteBlobIfUnreferenced(newKey)
	if live.ReplacedStorageKey != "" && live.ReplacedStorageKey != newKey {
		s.deleteBlobIfUnreferenced(live.ReplacedStorageKey)
	}
	_ = s.repo.ClearRunWorkspaceCleanupHold(preview.RunID)
	s.event(preview.RunID, "preview.archive.failed", msg)
	if s.host != nil {
		s.host.ReleaseWorkspace(preview.RunID)
	}
}

func (s *Service) failNew(run domain.Run, contract *domain.PreviewContract, err error) {
	preview := domain.RunPreview{
		ID: domain.PreviewID(run.ID), RunID: run.ID, ProjectID: run.WorkflowSnapshot.ProjectID,
		Kind: contract.KindOrStatic(), Status: domain.PreviewFailed, SourcePath: contractSourcePath(contract),
		EntryFile: contract.Index(), ErrorText: clipPreviewError(err.Error()),
		CreatedAt: s.clock(), UpdatedAt: s.clock(),
	}
	_ = s.repo.PutPreview(preview)
	s.event(run.ID, "preview.archive.failed", preview.ErrorText)
}

func contractSourcePath(contract *domain.PreviewContract) string {
	if contract == nil {
		return ""
	}
	return contract.SourcePath
}

func contractSPAFallback(contract *domain.PreviewContract) bool {
	return contract != nil && contract.SPAFallback
}

func (s *Service) OnArchiveTaskCompleted(task domain.RunnerTask) {
	if task.Action != domain.RunnerTaskActionArchivePreview || task.Status == domain.RunnerTaskCanceled {
		return
	}
	preview, ok := s.repo.PreviewByRun(task.RunID)
	if !ok {
		return
	}
	if task.PreviewArchive != nil {
		if task.PreviewArchive.PreviewID != "" && task.PreviewArchive.PreviewID != preview.ID {
			return
		}
		if task.PreviewArchive.UploadToken != "" && preview.UploadTokenHash != "" && !tokenHashEqual(task.PreviewArchive.UploadToken, preview.UploadTokenHash) {
			return
		}
	}
	if preview.UploadTokenHash != "" {
		if task.PreviewArchive == nil || task.PreviewArchive.UploadToken == "" || !tokenHashEqual(task.PreviewArchive.UploadToken, preview.UploadTokenHash) {
			return
		}
	}
	if preview.Status == domain.PreviewReady {
		_ = s.repo.ClearRunWorkspaceCleanupHold(preview.RunID)
		if s.host != nil {
			s.host.ReleaseWorkspace(preview.RunID)
		}
		return
	}
	if task.Status == domain.RunnerTaskSuccess {
		return
	}
	s.Fail(preview, errors.New(strings.TrimSpace(task.Error)))
}

func (s *Service) Reconcile() {
	if !s.Enabled() {
		return
	}
	now := s.clock()
	for _, preview := range s.repo.PreviewsByStatus(domain.PreviewPending) {
		s.reconcileOne(preview, now)
	}
	for _, preview := range s.repo.PreviewsByStatus(domain.PreviewArchiving) {
		s.reconcileOne(preview, now)
	}
	for _, preview := range s.repo.ExpiredReadyPreviews(now) {
		s.expire(preview)
	}
	s.sweepOrphans(now)
}

func (s *Service) reconcileOne(preview domain.RunPreview, now time.Time) {
	run, ok := s.repo.Run(preview.RunID)
	if !ok {
		s.Fail(preview, errors.New("run missing during preview reconcile"))
		return
	}
	timeoutAt := preview.CreatedAt.Add(s.cfg.FinalizationTimeout)
	if !preview.UploadExpiresAt.IsZero() && preview.UploadExpiresAt.Before(timeoutAt) {
		timeoutAt = preview.UploadExpiresAt
	}
	if now.After(timeoutAt) {
		s.Fail(preview, errors.New("preview finalization timed out"))
		return
	}
	if preview.OwnerRunnerID != "" && run.ExecutionContext.ExecutionMode == domain.ExecutionModeRunner {
		return
	}
	if s.host == nil {
		return
	}
	workspace, owned := s.localArchiveWorkspace(run)
	if !owned {
		return
	}
	timeout := s.cfg.FinalizationTimeout
	if timeout <= 0 {
		timeout = DefaultFinalizeAfter
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := s.ArchiveLocal(ctx, run, preview, workspace); err != nil {
		if errors.Is(err, ErrPreviewBusy) || errors.Is(err, ErrPreviewGone) {
			return
		}
		s.Fail(preview, err)
	}
}

func (s *Service) expire(preview domain.RunPreview) {
	s.clearStaticFingerprint(preview.RunID)
	oldKey, replacedKey, ok, err := s.repo.ExpireReadyPreview(preview.ID, s.clock())
	if err != nil || !ok {
		return
	}
	s.deleteBlobIfUnreferenced(oldKey)
	if replacedKey != "" && replacedKey != oldKey {
		s.deleteBlobIfUnreferenced(replacedKey)
	}
	s.event(preview.RunID, "preview.expired", "preview bundle expired")
}

func (s *Service) sweepOrphans(now time.Time) {
	_ = now
}

func serveablePreview(p domain.RunPreview) bool {
	return p.Serveable() || (p.ActiveHold() && strings.TrimSpace(p.ReplacedPreviewJSON) != "")
}

// effectivePreview returns the preview document/bundle that should be served
// for p. While a replacement archive is pending or archiving, p itself has no
// StorageKey yet, so the previously ready snapshot in ReplacedPreviewJSON keeps
// serving until the new archive becomes ready.
func effectivePreview(p domain.RunPreview, now time.Time) (domain.RunPreview, bool) {
	if p.Serveable() {
		if !p.ExpiresAt.IsZero() && !p.ExpiresAt.After(now) {
			return domain.RunPreview{}, false
		}
		return p, true
	}
	if !p.ActiveHold() {
		return domain.RunPreview{}, false
	}
	raw := strings.TrimSpace(p.ReplacedPreviewJSON)
	if raw == "" {
		return domain.RunPreview{}, false
	}
	var replaced domain.RunPreview
	if err := json.Unmarshal([]byte(raw), &replaced); err != nil || !replaced.Serveable() {
		return domain.RunPreview{}, false
	}
	if !replaced.ExpiresAt.IsZero() && !replaced.ExpiresAt.After(now) {
		return domain.RunPreview{}, false
	}
	// Keep the live row identity so sessions and access bookkeeping continue to
	// point at the active preview row.
	replaced.ID = p.ID
	replaced.RunID = p.RunID
	replaced.ProjectID = p.ProjectID
	return replaced, true
}

func (s *Service) CreateSession(preview domain.RunPreview, req *http.Request, backendURL string) (domain.PreviewSession, string, error) {
	return s.CreateSessionWithBackend(preview, req, backendURL, false)
}

// CreateSessionWithBackend creates a preview session. By default an empty
// backendURL inherits the preview's persisted BackendURL; callers that want to
// explicitly clear the backend (or pass "" from a request that already resolved
// the effective URL) set explicit=true.
func (s *Service) CreateSessionWithBackend(preview domain.RunPreview, req *http.Request, backendURL string, explicit bool) (domain.PreviewSession, string, error) {
	effective, ok := effectivePreview(preview, s.clock())
	if !ok {
		return domain.PreviewSession{}, "", errors.New("preview is not ready")
	}
	preview = effective
	backendURL = strings.TrimSpace(backendURL)
	if !explicit && backendURL == "" {
		backendURL = strings.TrimSpace(preview.BackendURL)
	}
	backendURL, err := domain.NormalizePreviewBackendURL(backendURL)
	if err != nil {
		return domain.PreviewSession{}, "", err
	}
	token, hash, err := newOpaqueToken()
	if err != nil {
		return domain.PreviewSession{}, "", err
	}
	now := s.clock()
	session := domain.PreviewSession{
		PreviewID:  preview.ID,
		TokenHash:  hash,
		BackendURL: backendURL,
		ExpiresAt:  now.Add(s.cfg.SessionTTL),
		CreatedAt:  now,
	}
	if err := s.repo.PutPreviewSession(session); err != nil {
		return domain.PreviewSession{}, "", err
	}
	stored, ok := s.repo.PreviewSessionByTokenHash(hash)
	if ok {
		session = stored
	}
	_ = s.repo.MarkPreviewAccessed(preview.ID, now)
	return session, s.PublicURL(token, req), nil
}

func (s *Service) SetPreviewBackend(previewID, backendURL string) (domain.RunPreview, error) {
	preview, ok := s.repo.Preview(previewID)
	if !ok {
		return domain.RunPreview{}, ErrPreviewNotFound
	}
	normalized, err := domain.NormalizePreviewBackendURL(backendURL)
	if err != nil {
		return domain.RunPreview{}, err
	}
	if err := s.repo.UpdatePreviewBackendURL(preview.ID, normalized); err != nil {
		return domain.RunPreview{}, err
	}
	preview.BackendURL = normalized
	return preview, nil
}

var ErrPreviewSiteNotFound = errors.New("preview site not found")

func (s *Service) SetPreviewSiteBackend(ctx context.Context, p domain.RunPreview, site, backendURL string) (domain.RunPreview, error) {
	if !p.HasRepositorySites() || site == "" || repositoryPreviewSite(site) != site {
		return domain.RunPreview{}, ErrPreviewSiteNotFound
	}
	if !p.Serveable() {
		return domain.RunPreview{}, errors.New("preview is not ready")
	}
	normalized, err := domain.NormalizePreviewBackendURL(backendURL)
	if err != nil {
		return domain.RunPreview{}, err
	}
	if _, err := s.readMember(ctx, p, path.Join(site, p.EntryFile)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return domain.RunPreview{}, ErrPreviewSiteNotFound
		}
		return domain.RunPreview{}, err
	}
	return s.repo.UpdatePreviewSiteBackend(p, site, normalized)
}

func (s *Service) LookupSession(token string) (domain.PreviewSession, domain.RunPreview, bool) {
	hash := hashToken(token)
	session, ok := s.repo.PreviewSessionByTokenHash(hash)
	if !ok || !session.Live(s.clock()) {
		return domain.PreviewSession{}, domain.RunPreview{}, false
	}
	preview, ok := s.repo.Preview(session.PreviewID)
	if !ok {
		return domain.PreviewSession{}, domain.RunPreview{}, false
	}
	effective, ok := effectivePreview(preview, s.clock())
	if !ok {
		return domain.PreviewSession{}, domain.RunPreview{}, false
	}
	preview = effective
	if _, runOK := s.repo.Run(preview.RunID); !runOK {
		return domain.PreviewSession{}, domain.RunPreview{}, false
	}
	return session, preview, true
}

func (s *Service) RenewSession(session domain.PreviewSession) {
	now := s.clock()
	_ = s.repo.TouchPreviewSession(session.ID, now.Add(s.cfg.SessionTTL), now)
	_ = s.repo.MarkPreviewAccessed(session.PreviewID, now)
}

func (s *Service) RevokeSession(id string) error {
	return s.repo.RevokePreviewSession(id, s.clock())
}

func (s *Service) DeletePreview(preview domain.RunPreview) error {
	s.clearStaticFingerprint(preview.RunID)
	oldKey, replacedKey, ok, err := s.repo.DeletePreviewAtomic(preview.ID)
	if err != nil {
		return err
	}
	if ok {
		s.deleteBlobIfUnreferenced(oldKey)
		if replacedKey != "" && replacedKey != oldKey {
			s.deleteBlobIfUnreferenced(replacedKey)
		}
		s.event(preview.RunID, "preview.deleted", "preview deleted")
	}
	return nil
}

func (s *Service) DeleteForRun(runID string) error {
	if !s.Enabled() {
		return nil
	}
	preview, ok := s.repo.PreviewByRun(runID)
	if !ok {
		return nil
	}
	if s.host != nil {
		s.host.CancelPreviewArchive(runID)
	}
	_ = s.repo.ClearRunWorkspaceCleanupHold(runID)
	return s.DeletePreview(preview)
}

func (s *Service) PublicURL(token string, req *http.Request) string {
	scheme, host := s.publicOrigin(req)
	return scheme + "://" + host + PreviewBasePath(token) + "/"
}

func (s *Service) publicOrigin(req *http.Request) (scheme, host string) {
	cfgScheme := strings.TrimSpace(s.cfg.PublicScheme)
	cfgHost := strings.TrimSpace(s.cfg.PublicHost)
	scheme = cfgScheme
	if scheme == "" {
		scheme = "https"
	}
	if req != nil {
		proto := strings.ToLower(strings.TrimSpace(strings.Split(req.Header.Get("X-Forwarded-Proto"), ",")[0]))
		if proto == "http" || proto == "https" {
			scheme = proto
		} else if req.TLS == nil && cfgScheme == "" && cfgHost == "" {
			scheme = "http"
		}
	}
	host = cfgHost
	if host == "" && req != nil {
		host = req.Host
	}
	if host == "" {
		host = "127.0.0.1"
	}
	return scheme, host
}

func (s *Service) event(runID, typ, msg string) {
	if s.host != nil {
		s.host.AppendRunEvent(runID, typ, msg)
	}
}

func newOpaqueToken() (plain, hash string, err error) {
	raw := make([]byte, 16)
	if _, err = rand.Read(raw); err != nil {
		return "", "", err
	}
	plain = hex.EncodeToString(raw)
	return plain, hashToken(plain), nil
}

func hashToken(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

func tokenHashEqual(plain, hash string) bool {
	return subtle.ConstantTimeCompare([]byte(hashToken(plain)), []byte(hash)) == 1
}

func clipPreviewError(msg string) string {
	msg = strings.TrimSpace(msg)
	if len(msg) > 800 {
		return msg[:800]
	}
	return msg
}
