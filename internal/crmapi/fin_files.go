package crmapi

// Finance portal — receipts and statement files (F-D8): private bucket finance-files, 1 MB max,
// jpeg/png/webp/pdf/csv. Two-step upload like lead_documents.go:
//   1. POST /v1/finance/files → row awaiting_upload + presigned PUT
//   2. POST /v1/finance/files/{id}/confirm → HEAD the object, check size, mark ready
// Downloads: GET /v1/finance/files/{id}/download-url (finance roles only, 5-minute link).

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dzebovski/kolss-platform-api/internal/storage"
)

const (
	finFilesBucket  = "finance-files"
	finMaxFileBytes = 1048576
)

var finFileMimeTypes = map[string]struct{}{
	"image/jpeg": {}, "image/png": {}, "image/webp": {}, "application/pdf": {}, "text/csv": {},
}

const finFileJSON = `jsonb_build_object('id', f.id, 'entryId', f.entry_id, 'importId', f.import_id, 'purpose', f.purpose,
	'fileName', f.file_name, 'mimeType', f.mime_type, 'sizeBytes', f.size_bytes, 'status', f.status,
	'uploadedBy', case when f.uploaded_by is null then null else jsonb_build_object('id', f.uploaded_by, 'name', up.display_name) end,
	'createdAt', f.created_at)`

const finFileFrom = ` from public.fin_files f left join public.profiles up on up.id = f.uploaded_by `

type finFileRequest struct {
	FileName  string     `json:"fileName"`
	MimeType  string     `json:"mimeType"`
	SizeBytes int64      `json:"sizeBytes"`
	EntryID   *uuid.UUID `json:"entryId"`
	Purpose   string     `json:"purpose"`
}

// finNormalizeFile validates name/type/size (pure). CSV is recognised by extension because Windows
// browsers send application/vnd.ms-excel for .csv files.
func finNormalizeFile(req finFileRequest) (mime, code string, fields map[string]string) {
	fields = map[string]string{}
	name := strings.TrimSpace(req.FileName)
	if name == "" || len([]rune(name)) > 255 {
		fields["fileName"] = "Required, at most 255 characters"
	}
	purpose := req.Purpose
	if purpose == "" {
		purpose = "receipt"
	}
	if purpose != "receipt" && purpose != "import" {
		fields["purpose"] = "receipt or import"
	}
	mime = strings.ToLower(strings.TrimSpace(req.MimeType))
	if strings.HasSuffix(strings.ToLower(name), ".csv") {
		mime = "text/csv"
	}
	if mime == "image/jpg" {
		mime = "image/jpeg"
	}
	if _, ok := finFileMimeTypes[mime]; !ok {
		return mime, finErrFileType, map[string]string{"mimeType": "JPEG, PNG, WEBP, PDF or CSV"}
	}
	if req.SizeBytes > finMaxFileBytes {
		return mime, finErrFileTooLarge, map[string]string{"sizeBytes": "Larger than 1 MB — compress the scan"}
	}
	if req.SizeBytes <= 0 {
		fields["sizeBytes"] = "Required"
	}
	if len(fields) > 0 {
		return mime, finErrValidation, fields
	}
	return mime, "", nil
}

func (s *Server) finFileError(w http.ResponseWriter, r *http.Request, code string, fields map[string]string) {
	switch code {
	case finErrFileTooLarge:
		s.writeError(w, r, http.StatusBadRequest, code, "Larger than 1 MB — compress the scan", fields)
	case finErrFileType:
		s.writeError(w, r, http.StatusBadRequest, code, "Only JPEG, PNG, WEBP, PDF or CSV", fields)
	default:
		s.finInvalid(w, r, fields)
	}
}

// finCanAttach: any finance role may attach to an entry that is not deleted, while its month is
// open (owner: always).
func finCanAttach(ctx context.Context, q finQuerier, v finViewer, entryID uuid.UUID) (bool, bool, error) {
	row, err := finLoadEntry(ctx, q, v.OfficeID, entryID, false)
	if err != nil || row == nil {
		return false, false, err
	}
	if row.Deleted {
		return true, false, nil
	}
	if row.MonthClosed && !v.isOwner() {
		return true, false, nil
	}
	return true, true, nil
}

func (s *Server) handleFinCreateFile(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	var req finFileRequest
	body, err := finReadJSON(w, r, 8*1024, &req)
	if err != nil {
		s.finInvalid(w, r, map[string]string{"body": "Invalid JSON"})
		return
	}
	mime, code, fields := finNormalizeFile(req)
	if code != "" {
		s.finFileError(w, r, code, fields)
		return
	}
	if req.Purpose == "" {
		req.Purpose = "receipt"
	}
	if req.Purpose == "import" && !v.isManager() {
		s.finForbidden(w, r)
		return
	}
	if req.Purpose == "import" && req.EntryID != nil {
		s.finInvalid(w, r, map[string]string{"entryId": "Not used for imports"})
		return
	}
	if s.storage == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "file_unavailable", "File storage is not available", nil)
		return
	}
	ctx := r.Context()
	if req.EntryID != nil {
		found, allowed, err := finCanAttach(ctx, s.pool, v, *req.EntryID)
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		if !found {
			s.finInvalid(w, r, map[string]string{"entryId": "Unknown entry"})
			return
		}
		if !allowed {
			s.finForbidden(w, r)
			return
		}
	}
	tx, key, ok := s.finBegin(w, r, v, "fin.file.create", body)
	if !ok {
		return
	}
	defer tx.Rollback(ctx)
	fileID := uuid.New()
	name := strings.TrimSpace(req.FileName)
	objectKey := v.OfficeID.String() + "/" + req.Purpose + "/" + fileID.String() + "/" + sanitizeDocumentFileName(name)
	signed, err := s.storage.PresignPut(ctx, storage.PresignPutInput{Bucket: finFilesBucket, Key: objectKey, ContentType: mime, Expires: 10 * time.Minute})
	if err != nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "file_unavailable", "File storage is not available", nil)
		return
	}
	if _, err := tx.Exec(ctx, `
		insert into public.fin_files (id, office_id, entry_id, purpose, file_name, storage_bucket, storage_path, mime_type, size_bytes, uploaded_by)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	`, fileID, v.OfficeID, req.EntryID, req.Purpose, name, finFilesBucket, objectKey, mime, req.SizeBytes, v.Actor.ID); err != nil {
		s.finFail(w, r, err)
		return
	}
	s.finCommit(w, r, tx, v, "fin.file.create", key, http.StatusOK, map[string]any{
		"id": fileID, "uploadUrl": signed.URL, "method": signed.Method, "headers": signed.Headers, "expiresAt": signed.ExpiresAt,
		"mimeType": mime,
	})
}

func (s *Server) handleFinConfirmFile(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	id, ok := finUUIDParam(r, "fileId")
	if !ok {
		s.finNotFound(w, r)
		return
	}
	if s.storage == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "file_unavailable", "File storage is not available", nil)
		return
	}
	tx, key, ok := s.finBegin(w, r, v, "fin.file.confirm", nil)
	if !ok {
		return
	}
	defer tx.Rollback(r.Context())
	ctx := r.Context()
	var bucket, path, status, fileName string
	var entryID *uuid.UUID
	var uploadedBy *uuid.UUID
	err := tx.QueryRow(ctx, `
		select storage_bucket, storage_path, status, file_name, entry_id, uploaded_by from public.fin_files
		where id = $1 and office_id = $2 and deleted_at is null for update`, id, v.OfficeID).
		Scan(&bucket, &path, &status, &fileName, &entryID, &uploadedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		s.finNotFound(w, r)
		return
	}
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	if uploadedBy == nil || (*uploadedBy != v.Actor.ID && !v.isManager()) {
		s.finForbidden(w, r)
		return
	}
	if status != "awaiting_upload" {
		s.writeError(w, r, http.StatusConflict, "fin_file_already_confirmed", "File was already confirmed", nil)
		return
	}
	head, err := s.storage.HeadObject(ctx, storage.HeadObjectInput{Bucket: bucket, Key: path})
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "fin_file_not_uploaded", "File was not uploaded yet", nil)
		return
	}
	if head.SizeBytes <= 0 || head.SizeBytes > finMaxFileBytes {
		_, _ = tx.Exec(ctx, `update public.fin_files set status = 'blocked' where id = $1`, id)
		_ = tx.Commit(ctx)
		s.finFileError(w, r, finErrFileTooLarge, map[string]string{"sizeBytes": "Larger than 1 MB — compress the scan"})
		return
	}
	if _, err := tx.Exec(ctx, `update public.fin_files set status = 'ready', size_bytes = $2 where id = $1`, id, head.SizeBytes); err != nil {
		s.finFail(w, r, err)
		return
	}
	if entryID != nil {
		if err := finWriteHistory(ctx, tx, *entryID, v.Actor.ID, "attach", nil, []byte(`{"file_id":"`+id.String()+`"}`)); err != nil {
			s.finFail(w, r, err)
			return
		}
	}
	file, err := finQueryJSONList(ctx, tx, `select `+finFileJSON+finFileFrom+` where f.id = $1`, id)
	if err != nil || len(file) != 1 {
		s.finFail(w, r, err)
		return
	}
	s.finCommit(w, r, tx, v, "fin.file.confirm", key, http.StatusOK, file[0])
}

func (s *Server) handleFinFileDownloadURL(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	id, ok := finUUIDParam(r, "fileId")
	if !ok {
		s.finNotFound(w, r)
		return
	}
	var bucket, path, name, status string
	err := s.pool.QueryRow(r.Context(), `
		select storage_bucket, storage_path, file_name, status from public.fin_files
		where id = $1 and office_id = $2 and deleted_at is null`, id, v.OfficeID).Scan(&bucket, &path, &name, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		s.finNotFound(w, r)
		return
	}
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	if status != "ready" || s.storage == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "file_unavailable", "File is not available", nil)
		return
	}
	result, err := s.storage.PresignGet(r.Context(), storage.PresignGetInput{Bucket: bucket, Key: path, Filename: name, Expires: 5 * time.Minute})
	if err != nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "file_unavailable", "File is not available", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"url": result.URL, "expiresAt": result.ExpiresAt})
}

// DELETE /v1/finance/files/{id}: soft delete (the object stays in the private bucket). Uploader or
// manager+, while the entry's month is open (owner: always).
func (s *Server) handleFinDeleteFile(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	id, ok := finUUIDParam(r, "fileId")
	if !ok {
		s.finNotFound(w, r)
		return
	}
	tx, key, ok := s.finBegin(w, r, v, "fin.file.delete", nil)
	if !ok {
		return
	}
	defer tx.Rollback(r.Context())
	ctx := r.Context()
	var entryID, uploadedBy *uuid.UUID
	err := tx.QueryRow(ctx, `select entry_id, uploaded_by from public.fin_files where id = $1 and office_id = $2 and deleted_at is null for update`,
		id, v.OfficeID).Scan(&entryID, &uploadedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		s.finNotFound(w, r)
		return
	}
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	if !v.isManager() && (uploadedBy == nil || *uploadedBy != v.Actor.ID) {
		s.finForbidden(w, r)
		return
	}
	if entryID != nil {
		_, allowed, err := finCanAttach(ctx, tx, v, *entryID)
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		if !allowed {
			s.finMonthClosed(w, r)
			return
		}
	}
	if _, err := tx.Exec(ctx, `update public.fin_files set deleted_at = now(), deleted_by = $2 where id = $1`, id, v.Actor.ID); err != nil {
		s.finFail(w, r, err)
		return
	}
	if entryID != nil {
		if err := finWriteHistory(ctx, tx, *entryID, v.Actor.ID, "detach", []byte(`{"file_id":"`+id.String()+`"}`), nil); err != nil {
			s.finFail(w, r, err)
			return
		}
	}
	s.finCommit(w, r, tx, v, "fin.file.delete", key, http.StatusOK, map[string]any{"id": id, "deleted": true})
}
