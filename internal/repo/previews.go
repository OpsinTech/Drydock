package repo

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"agentflow/internal/domain"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type PreviewsRepo struct {
	*deps
}

func previewFromRow(row runPreviewRow) domain.RunPreview {
	p := domain.RunPreview{
		ID: row.ID, RunID: row.RunID, ProjectID: row.ProjectID, Kind: row.Kind, Status: row.Status,
		SourcePath: row.SourcePath, StorageKey: row.StorageKey,
		ReplacedStorageKey: row.ReplacedStorageKey, ReplacedPreviewJSON: row.ReplacedPreviewJSON,
		ContentSHA256:  row.ContentSHA256,
		CompressedSize: row.CompressedSize, ExpandedSize: row.ExpandedSize, FileCount: row.FileCount,
		EntryFile: row.EntryFile, SPAFallback: row.SPAFallback, BackendURL: row.BackendURL, OwnerRunnerID: row.OwnerRunnerID,
		ScreenshotKey: row.ScreenshotKey, ErrorText: row.ErrorText, UploadTokenHash: row.UploadTokenHash,
		UploadMaxBytes: row.UploadMaxBytes,
	}
	if len(row.SiteBackends) > 0 {
		_ = json.Unmarshal(row.SiteBackends, &p.SiteBackends)
	}
	if row.UploadExpiresAt != nil {
		p.UploadExpiresAt = *row.UploadExpiresAt
	}
	if row.ArchiveLeaseUntil != nil {
		p.ArchiveLeaseUntil = *row.ArchiveLeaseUntil
	}
	if row.LastAccessedAt != nil {
		p.LastAccessedAt = *row.LastAccessedAt
	}
	if row.ExpiresAt != nil {
		p.ExpiresAt = *row.ExpiresAt
	}
	if row.Created != nil {
		p.CreatedAt = *row.Created
	}
	if row.Updated != nil {
		p.UpdatedAt = *row.Updated
	}
	return p
}

func previewRowValues(p domain.RunPreview) map[string]any {
	// Site backends are written only by UpdatePreviewSiteBackend. Archive and
	// lifecycle writes may be based on a snapshot taken before a site edit.
	return map[string]any{
		"id": p.ID, "run_id": p.RunID, "project_id": p.ProjectID, "kind": p.Kind, "status": p.Status,
		"source_path": p.SourcePath, "storage_key": p.StorageKey,
		"replaced_storage_key": p.ReplacedStorageKey, "replaced_preview": p.ReplacedPreviewJSON,
		"content_sha256":  p.ContentSHA256,
		"compressed_size": p.CompressedSize, "expanded_size": p.ExpandedSize, "file_count": p.FileCount,
		"entry_file": p.EntryFile, "spa_fallback": p.SPAFallback, "backend_url": p.BackendURL, "owner_runner_id": p.OwnerRunnerID,
		"screenshot_key": p.ScreenshotKey, "error_text": p.ErrorText, "upload_token_hash": p.UploadTokenHash,
		"upload_max_bytes": p.UploadMaxBytes, "upload_expires_at": timePtr(p.UploadExpiresAt),
		"archive_lease_until": timePtr(p.ArchiveLeaseUntil),
		"last_accessed_at":    timePtr(p.LastAccessedAt), "expires_at": timePtr(p.ExpiresAt),
		"created_at": timePtr(p.CreatedAt), "updated_at": timePtr(p.UpdatedAt),
	}
}

func (r *PreviewsRepo) PutPreview(p domain.RunPreview) error {
	if strings.TrimSpace(p.ID) == "" {
		p.ID = NewPreviewID(p.RunID)
	}
	now := time.Now().UTC()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	p.UpdatedAt = now
	return upsert(r.DB, "run_previews", previewRowValues(p))
}

// CASPreviewIfStatus updates an existing preview row only while it is still in
// one of expectedStatuses, and inserts p when expectedStatuses is empty and no
// row exists for p.RunID. It never resurrects a concurrently deleted, expired,
// or skipped row.
func (r *PreviewsRepo) CASPreviewIfStatus(p domain.RunPreview, expectedStatuses ...string) (bool, error) {
	p.RunID = strings.TrimSpace(p.RunID)
	if p.RunID == "" {
		return false, nil
	}
	if strings.TrimSpace(p.ID) == "" {
		p.ID = NewPreviewID(p.RunID)
	}
	now := time.Now().UTC()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	p.UpdatedAt = now
	values := previewRowValues(p)
	if len(expectedStatuses) == 0 {
		ok, err := insertIgnore(r.DB, "run_previews", values)
		return ok, err
	}
	delete(values, "id")
	delete(values, "run_id")
	delete(values, "created_at")
	result := r.DB.Model(&runPreviewRow{}).
		Where("id = ? AND status IN ?", p.ID, expectedStatuses).
		Updates(values)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// ClaimPreviewArchive atomically takes the local/reconcile archive lease and
// issues a fresh upload/claim token hash. Only one caller can hold a live
// lease; expired archiving rows may be reclaimed.
func (r *PreviewsRepo) ClaimPreviewArchive(id string, now, until time.Time) (domain.RunPreview, bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return domain.RunPreview{}, false, nil
	}
	now = now.UTC()
	until = until.UTC()
	claimHash, err := newPreviewTokenHash()
	if err != nil {
		return domain.RunPreview{}, false, err
	}
	result := r.DB.Model(&runPreviewRow{}).
		Where("id = ? AND (status = ? OR (status = ? AND (archive_lease_until IS NULL OR archive_lease_until <= ?)))",
			id, domain.PreviewPending, domain.PreviewArchiving, now).
		Updates(map[string]any{
			"status":              domain.PreviewArchiving,
			"error_text":          "",
			"upload_token_hash":   claimHash,
			"archive_lease_until": timePtr(until),
			"updated_at":          now,
		})
	if result.Error != nil {
		return domain.RunPreview{}, false, result.Error
	}
	if result.RowsAffected != 1 {
		return domain.RunPreview{}, false, nil
	}
	preview, ok := r.Preview(id)
	return preview, ok, nil
}

func newPreviewTokenHash() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// MarkPreviewReadyIfArchiving writes the ready payload only from archiving
// while the row still carries a claim token hash. A concurrent Fail or delete
// therefore cannot be overwritten by a stale success.
func (r *PreviewsRepo) MarkPreviewReadyIfArchiving(p domain.RunPreview) (bool, error) {
	return r.MarkPreviewReadyIfArchivingWithToken(p, p.UploadTokenHash)
}

// MarkPreviewReadyIfArchivingWithToken writes the ready payload only from
// archiving and only if the row still carries expectedTokenHash. Callers must
// pass the claim token hash so a stale or unclaimed archive cannot overwrite a
// newer archive.
func (r *PreviewsRepo) MarkPreviewReadyIfArchivingWithToken(p domain.RunPreview, expectedTokenHash string) (bool, error) {
	expectedTokenHash = strings.TrimSpace(expectedTokenHash)
	if expectedTokenHash == "" {
		return false, nil
	}
	now := time.Now().UTC()
	p.Status = domain.PreviewReady
	p.UpdatedAt = now
	p.ArchiveLeaseUntil = time.Time{}
	p.ErrorText = ""
	p.UploadTokenHash = ""
	p.ReplacedStorageKey = ""
	p.ReplacedPreviewJSON = ""
	values := previewRowValues(p)
	delete(values, "id")
	delete(values, "run_id")
	delete(values, "created_at")
	delete(values, "backend_url")
	result := r.DB.Model(&runPreviewRow{}).
		Where("id = ? AND status = ? AND upload_token_hash = ?", p.ID, domain.PreviewArchiving, expectedTokenHash).
		Updates(values)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// RestorePreviewIfOpen puts a previous ready preview back only while the
// replacement is still pending or archiving.
func (r *PreviewsRepo) RestorePreviewIfOpen(id string, restored domain.RunPreview, now time.Time) (bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, nil
	}
	now = now.UTC()
	restored.Status = domain.PreviewReady
	restored.UpdatedAt = now
	restored.UploadTokenHash = ""
	restored.UploadExpiresAt = time.Time{}
	restored.ArchiveLeaseUntil = time.Time{}
	restored.ReplacedStorageKey = ""
	restored.ReplacedPreviewJSON = ""
	values := previewRowValues(restored)
	delete(values, "id")
	delete(values, "run_id")
	delete(values, "created_at")
	delete(values, "backend_url")
	result := r.DB.Model(&runPreviewRow{}).
		Where("id = ? AND status IN ?", id, []string{domain.PreviewPending, domain.PreviewArchiving}).
		Updates(values)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// SetPreviewArchivingStorageKey records the new bundle key before it is
// uploaded so a concurrent failure can delete it. An empty token hash is
// rejected: callers must claim the archive first and pass its token hash.
func (r *PreviewsRepo) SetPreviewArchivingStorageKey(id, storageKey string) error {
	return errors.New("SetPreviewArchivingStorageKey requires a claim token hash; use SetPreviewArchivingStorageKeyIfToken")
}

// SetPreviewArchivingStorageKeyIfToken records the bundle key only while the
// preview is still pending/archiving and only if the row still carries
// expectedTokenHash. Callers must pass the claim token hash; an empty token
// hash never matches a valid claim.
func (r *PreviewsRepo) SetPreviewArchivingStorageKeyIfToken(id, storageKey, expectedTokenHash string) (bool, error) {
	id = strings.TrimSpace(id)
	expectedTokenHash = strings.TrimSpace(expectedTokenHash)
	if id == "" || expectedTokenHash == "" {
		return false, nil
	}
	result := r.DB.Model(&runPreviewRow{}).
		Where("id = ? AND status IN ? AND upload_token_hash = ?", id, []string{domain.PreviewPending, domain.PreviewArchiving}, expectedTokenHash).
		Updates(map[string]any{
			"storage_key": storageKey,
			"status":      domain.PreviewArchiving,
			"updated_at":  time.Now().UTC(),
		})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// FailPreviewIfOpen records a failure only while the preview is still pending
// or archiving. Ready/expired/deleted rows stay untouched.
func (r *PreviewsRepo) FailPreviewIfOpen(id, errText string, now time.Time) (bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, nil
	}
	now = now.UTC()
	result := r.DB.Model(&runPreviewRow{}).
		Where("id = ? AND status IN ?", id, []string{domain.PreviewPending, domain.PreviewArchiving}).
		Updates(map[string]any{
			"status":               domain.PreviewFailed,
			"error_text":           errText,
			"storage_key":          "",
			"replaced_storage_key": "",
			"replaced_preview":     "",
			"upload_token_hash":    "",
			"archive_lease_until":  nil,
			"updated_at":           now,
		})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

func (r *PreviewsRepo) Preview(id string) (domain.RunPreview, bool) {
	var row runPreviewRow
	if err := r.DB.Where("id = ?", id).Take(&row).Error; err != nil {
		return domain.RunPreview{}, false
	}
	return previewFromRow(row), true
}

func (r *PreviewsRepo) PreviewByRun(runID string) (domain.RunPreview, bool) {
	var row runPreviewRow
	if err := r.DB.Where("run_id = ?", runID).Take(&row).Error; err != nil {
		return domain.RunPreview{}, false
	}
	return previewFromRow(row), true
}

func (r *PreviewsRepo) PreviewsByRuns(runIDs []string) map[string]domain.RunPreview {
	out := map[string]domain.RunPreview{}
	if len(runIDs) == 0 {
		return out
	}
	const batchSize = 500
	filtered := make([]string, 0, len(runIDs))
	for _, id := range runIDs {
		if id = strings.TrimSpace(id); id != "" {
			filtered = append(filtered, id)
		}
	}
	if len(filtered) == 0 {
		return out
	}
	for start := 0; start < len(filtered); start += batchSize {
		end := min(start+batchSize, len(filtered))
		var rows []runPreviewRow
		if err := r.DB.Where("run_id IN ?", filtered[start:end]).Find(&rows).Error; err != nil {
			return out
		}
		for _, row := range rows {
			out[row.RunID] = previewFromRow(row)
		}
	}
	return out
}

func (r *PreviewsRepo) PreviewsByStatus(status string) []domain.RunPreview {
	var rows []runPreviewRow
	if err := r.DB.Where("status = ?", status).Find(&rows).Error; err != nil {
		return nil
	}
	out := make([]domain.RunPreview, 0, len(rows))
	for _, row := range rows {
		out = append(out, previewFromRow(row))
	}
	return out
}

func (r *PreviewsRepo) ExpiredReadyPreviews(now time.Time) []domain.RunPreview {
	var rows []runPreviewRow
	if err := r.DB.Where("status = ? AND expires_at IS NOT NULL AND expires_at <= ?", domain.PreviewReady, now).
		Find(&rows).Error; err != nil {
		return nil
	}
	out := make([]domain.RunPreview, 0, len(rows))
	for _, row := range rows {
		out = append(out, previewFromRow(row))
	}
	return out
}

func (r *PreviewsRepo) ReadyPreviewsByStorageKey(key string) []domain.RunPreview {
	var rows []runPreviewRow
	if err := r.DB.Where("storage_key = ? AND status = ?", key, domain.PreviewReady).Find(&rows).Error; err != nil {
		return nil
	}
	out := make([]domain.RunPreview, 0, len(rows))
	for _, row := range rows {
		out = append(out, previewFromRow(row))
	}
	return out
}

func (r *PreviewsRepo) MarkPreviewAccessed(id string, now time.Time) error {
	return r.DB.Model(&runPreviewRow{}).Where("id = ?", id).Updates(map[string]any{
		"last_accessed_at": now, "updated_at": now,
	}).Error
}

func (r *PreviewsRepo) UpdatePreviewBackendURL(id, backendURL string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("empty preview id")
	}
	backendURL = strings.TrimSpace(backendURL)
	now := time.Now().UTC()
	return r.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&runPreviewRow{}).
			Where("id = ?", id).
			Updates(map[string]any{
				"backend_url": backendURL,
				"updated_at":  now,
			}).Error; err != nil {
			return err
		}
		return tx.Model(&previewSessionRow{}).
			Where("preview_id = ? AND revoked_at IS NULL", id).
			Update("backend_url", backendURL).Error
	})
}

func (r *PreviewsRepo) UpdatePreviewSiteBackend(p domain.RunPreview, site, backendURL string) (domain.RunPreview, error) {
	var updated domain.RunPreview
	err := r.DB.Transaction(func(tx *gorm.DB) error {
		var row runPreviewRow
		// Serialize updates to the map and check that the archived site we
		// validated is still part of the active bundle.
		if err := r.locking(tx.Where("id = ? AND status = ? AND storage_key = ?", p.ID, domain.PreviewReady, p.StorageKey)).
			Take(&row).Error; err != nil {
			return err
		}
		updated = previewFromRow(row)
		if updated.SiteBackends == nil {
			updated.SiteBackends = make(map[string]string)
		}
		// An empty value is an explicit override of the run-level default.
		updated.SiteBackends[site] = backendURL
		raw, err := json.Marshal(updated.SiteBackends)
		if err != nil {
			return err
		}
		updated.UpdatedAt = time.Now().UTC()
		return tx.Model(&row).Updates(map[string]any{
			"site_backends": raw,
			"updated_at":    updated.UpdatedAt,
		}).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.RunPreview{}, errors.New("preview changed while saving the site backend")
	}
	return updated, err
}

func (r *PreviewsRepo) SetRunWorkspaceCleanupHold(runID string, until time.Time) error {
	return r.DB.Model(&runRow{}).Where("id = ?", runID).Update("workspace_cleanup_not_before", timePtr(until)).Error
}

func (r *PreviewsRepo) ClearRunWorkspaceCleanupHold(runID string) error {
	return r.DB.Model(&runRow{}).Where("id = ?", runID).Update("workspace_cleanup_not_before", nil).Error
}

func sessionFromRow(row previewSessionRow) domain.PreviewSession {
	s := domain.PreviewSession{ID: row.ID, PreviewID: row.PreviewID, TokenHash: row.TokenHash, BackendURL: row.BackendURL}
	if row.ExpiresAt != nil {
		s.ExpiresAt = *row.ExpiresAt
	}
	if row.Created != nil {
		s.CreatedAt = *row.Created
	}
	if row.LastAccessedAt != nil {
		s.LastAccessedAt = *row.LastAccessedAt
	}
	if row.RevokedAt != nil {
		s.RevokedAt = *row.RevokedAt
	}
	return s
}

func (r *PreviewsRepo) PutPreviewSession(s domain.PreviewSession) error {
	if strings.TrimSpace(s.ID) == "" {
		raw := make([]byte, 8)
		if _, err := rand.Read(raw); err != nil {
			return err
		}
		s.ID = "ps-" + hex.EncodeToString(raw)
	}
	now := time.Now().UTC()
	if s.CreatedAt.IsZero() {
		s.CreatedAt = now
	}
	return upsert(r.DB, "preview_sessions", map[string]any{
		"id": s.ID, "preview_id": s.PreviewID, "token_hash": s.TokenHash, "backend_url": s.BackendURL,
		"expires_at": timePtr(s.ExpiresAt), "created_at": timePtr(s.CreatedAt),
		"last_accessed_at": timePtr(s.LastAccessedAt), "revoked_at": timePtr(s.RevokedAt),
	})
}

func (r *PreviewsRepo) PreviewSessionByTokenHash(hash string) (domain.PreviewSession, bool) {
	var row previewSessionRow
	if err := r.DB.Where("token_hash = ?", hash).Take(&row).Error; err != nil {
		return domain.PreviewSession{}, false
	}
	return sessionFromRow(row), true
}

func (r *PreviewsRepo) PreviewSession(id string) (domain.PreviewSession, bool) {
	var row previewSessionRow
	if err := r.DB.Where("id = ?", id).Take(&row).Error; err != nil {
		return domain.PreviewSession{}, false
	}
	return sessionFromRow(row), true
}

func (r *PreviewsRepo) RevokePreviewSession(id string, now time.Time) error {
	return r.DB.Model(&previewSessionRow{}).Where("id = ?", id).Updates(map[string]any{
		"revoked_at": now,
	}).Error
}

func (r *PreviewsRepo) TouchPreviewSession(id string, expiresAt, accessedAt time.Time) error {
	return r.DB.Model(&previewSessionRow{}).Where("id = ?", id).Updates(map[string]any{
		"expires_at": timePtr(expiresAt), "last_accessed_at": timePtr(accessedAt),
	}).Error
}

func NewPreviewID(runID string) string { return domain.PreviewID(runID) }

func (r *PreviewsRepo) DeletePreview(id string) error {
	_, _, _, err := r.DeletePreviewAtomic(id)
	return err
}

func (r *PreviewsRepo) NewPreviewID(runID string) string { return domain.PreviewID(runID) }

// DeletePreviewAtomic removes a preview and its sessions in one transaction,
// returning the storage keys that must be reclaimed after commit.
func (r *PreviewsRepo) DeletePreviewAtomic(id string) (oldKey, replacedKey string, ok bool, err error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", "", false, nil
	}
	err = r.DB.Transaction(func(tx *gorm.DB) error {
		var row runPreviewRow
		if err := r.locking(tx.Where("id = ?", id)).Take(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		oldKey = row.StorageKey
		replacedKey = row.ReplacedStorageKey
		ok = true
		if err := tx.Where("preview_id = ?", id).Delete(&previewSessionRow{}).Error; err != nil {
			return err
		}
		return tx.Where("id = ?", id).Delete(&runPreviewRow{}).Error
	})
	if err != nil {
		return "", "", false, err
	}
	return oldKey, replacedKey, ok, nil
}

// ExpireReadyPreview transitions a due ready preview to expired atomically and
// returns the storage keys to reclaim after commit.
func (r *PreviewsRepo) ExpireReadyPreview(id string, now time.Time) (oldKey, replacedKey string, ok bool, err error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", "", false, nil
	}
	now = now.UTC()
	err = r.DB.Transaction(func(tx *gorm.DB) error {
		var row runPreviewRow
		if err := r.locking(tx.Where("id = ? AND status = ? AND expires_at IS NOT NULL AND expires_at <= ?",
			id, domain.PreviewReady, now)).Take(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		oldKey = row.StorageKey
		replacedKey = row.ReplacedStorageKey
		ok = true
		return tx.Model(&runPreviewRow{}).Where("id = ?", id).Updates(map[string]any{
			"status":               domain.PreviewExpired,
			"storage_key":          "",
			"replaced_storage_key": "",
			"replaced_preview":     "",
			"upload_token_hash":    "",
			"archive_lease_until":  nil,
			"updated_at":           now,
		}).Error
	})
	if err != nil {
		return "", "", false, err
	}
	return oldKey, replacedKey, ok, nil
}

// SkipPreviewIfOpen atomically marks an open (pending/archiving) preview as
// skipped, inserting a skipped row when none exists yet. Ready, skipped,
// deleted, deleting and expired rows are left untouched.
func (r *PreviewsRepo) SkipPreviewIfOpen(p domain.RunPreview) (oldKey, replacedKey string, ok bool, err error) {
	p.RunID = strings.TrimSpace(p.RunID)
	if p.RunID == "" {
		return "", "", false, nil
	}
	if strings.TrimSpace(p.ID) == "" {
		p.ID = NewPreviewID(p.RunID)
	}
	now := time.Now().UTC()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	p.UpdatedAt = now
	p.Status = domain.PreviewSkipped
	p.StorageKey = ""
	p.ReplacedStorageKey = ""
	p.ReplacedPreviewJSON = ""
	p.UploadTokenHash = ""
	p.UploadExpiresAt = time.Time{}
	p.ArchiveLeaseUntil = time.Time{}
	err = r.DB.Transaction(func(tx *gorm.DB) error {
		var row runPreviewRow
		if findErr := r.locking(tx.Where("run_id = ?", p.RunID)).Take(&row).Error; findErr != nil {
			if !errors.Is(findErr, gorm.ErrRecordNotFound) {
				return findErr
			}
			ok = true
			return tx.Table("run_previews").Create(previewRowValues(p)).Error
		}
		switch row.Status {
		case domain.PreviewReady, domain.PreviewSkipped, domain.PreviewDeleted, domain.PreviewDeleting, domain.PreviewExpired:
			return nil
		}
		oldKey = row.StorageKey
		replacedKey = row.ReplacedStorageKey
		ok = true
		return tx.Model(&runPreviewRow{}).Where("id = ?", row.ID).Updates(map[string]any{
			"status":               domain.PreviewSkipped,
			"storage_key":          "",
			"replaced_storage_key": "",
			"replaced_preview":     "",
			"error_text":           p.ErrorText,
			"upload_token_hash":    "",
			"upload_expires_at":    nil,
			"archive_lease_until":  nil,
			"updated_at":           now,
		}).Error
	})
	if err != nil {
		return "", "", false, err
	}
	return oldKey, replacedKey, ok, nil
}

func (r *PreviewsRepo) CountReadyStorageKey(key string) (int64, error) {
	var n int64
	err := r.DB.Model(&runPreviewRow{}).
		Where("(status IN ? AND storage_key = ?) OR (status IN ? AND replaced_storage_key = ?)",
			[]string{domain.PreviewReady, domain.PreviewPending, domain.PreviewArchiving}, key,
			[]string{domain.PreviewPending, domain.PreviewArchiving}, key).
		Count(&n).Error
	return n, err
}

// DeletePreviewBlobIfUnreferenced deletes a content-addressed blob under the
// same transaction that verifies no row still references storageKey. Locking
// the blob row FOR UPDATE serializes this with concurrent preview writes that
// reference the same content, so an archive cannot commit a reference while
// the blob is being deleted.
func (r *PreviewsRepo) DeletePreviewBlobIfUnreferenced(storageKey, sha256Hex string) (bool, error) {
	sha256Hex = strings.ToLower(strings.TrimSpace(sha256Hex))
	if sha256Hex == "" {
		storageKey = strings.TrimSpace(storageKey)
		if n, err := r.CountReadyStorageKey(storageKey); err != nil || n > 0 {
			return false, err
		}
		return false, nil
	}
	var deleted bool
	err := r.DB.Transaction(func(tx *gorm.DB) error {
		var row previewBlobRow
		if err := r.locking(tx.Where("sha256 = ?", sha256Hex)).Take(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		var n int64
		if err := r.locking(tx.Model(&runPreviewRow{}).
			Where("(status IN ? AND storage_key = ?) OR (status IN ? AND replaced_storage_key = ?)",
				[]string{domain.PreviewReady, domain.PreviewPending, domain.PreviewArchiving}, storageKey,
				[]string{domain.PreviewPending, domain.PreviewArchiving}, storageKey)).
			Count(&n).Error; err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		if err := tx.Where("sha256 = ?", sha256Hex).Delete(&previewBlobRow{}).Error; err != nil {
			return err
		}
		deleted = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return deleted, nil
}

// PutPreviewBlob stores a content-addressed preview blob and serializes with
// concurrent DeletePreviewBlobIfUnreferenced using a row lock on preview_blobs:
// re-inserting the same row on conflict takes the lock so a blob GC cannot
// delete the freshly written content underneath a concurrently committing row.
func (r *PreviewsRepo) PutPreviewBlob(sha256Hex string, content []byte) error {
	sha256Hex = strings.ToLower(strings.TrimSpace(sha256Hex))
	if len(sha256Hex) != 64 {
		return fmt.Errorf("invalid preview blob sha256")
	}
	now := time.Now().UTC()
	row := previewBlobRow{SHA256: sha256Hex, Content: content, Size: int64(len(content)), Created: &now}
	tx := r.DB.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	if err := tx.Clauses(clause.OnConflict{
		DoUpdates: clause.AssignmentColumns([]string{"content", "size", "created_at"}),
	}).Create(&row).Error; err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit().Error
}

func (r *PreviewsRepo) PreviewBlob(sha256Hex string) ([]byte, int64, bool) {
	var row previewBlobRow
	if err := r.DB.Where("sha256 = ?", strings.ToLower(strings.TrimSpace(sha256Hex))).Take(&row).Error; err != nil {
		return nil, 0, false
	}
	return row.Content, row.Size, true
}

func (r *PreviewsRepo) DeletePreviewBlob(sha256Hex string) error {
	return r.DB.Where("sha256 = ?", strings.ToLower(strings.TrimSpace(sha256Hex))).Delete(&previewBlobRow{}).Error
}

func PreviewNotFound(runID string) error {
	return fmt.Errorf("preview for run %s not found", runID)
}
