package crmapi

// Finance portal — shared plumbing: viewer/role resolution, errors, idempotent transactions,
// closed months, history snapshots. Brief FB0 (finance-portal-dev-prompt.md), decisions F-D1…F-D12.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	finErrForbidden    = "fin_forbidden"
	finErrMonthClosed  = "fin_month_closed"
	finErrValidation   = "fin_validation"
	finErrVersion      = "fin_version_conflict"
	finErrFileTooLarge = "fin_file_too_large"
	finErrFileType     = "fin_file_type"
	finErrImportFormat = "fin_import_format"
	finErrNotFound     = "fin_not_found"

	finRoleOwner   = "owner"
	finRoleManager = "manager"
	finRoleBasic   = "basic"
)

type finQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// finViewer is the authenticated caller inside /v1/finance/*.
type finViewer struct {
	Actor    Actor
	Role     string // owner | manager | basic
	OfficeID uuid.UUID
	Loc      *time.Location
	EURRate  float64
}

func (v finViewer) isOwner() bool   { return v.Role == finRoleOwner }
func (v finViewer) isManager() bool { return v.Role == finRoleOwner || v.Role == finRoleManager }

func (v finViewer) today() time.Time {
	now := time.Now().In(v.Loc)
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
}

// finRoleFor: super admin → owner; otherwise the fin_members row; "" = no access (F-D2, F-D12).
func finRoleFor(ctx context.Context, q finQuerier, actor Actor) (string, error) {
	if actor.IsSuperAdmin() {
		return finRoleOwner, nil
	}
	var role string
	err := q.QueryRow(ctx, `select role from public.fin_members where profile_id = $1`, actor.ID).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return role, err
}

// finLoadOffice returns the finance office (Warsaw only, F-D1): the office with finance settings,
// preferring code 'warsaw'.
func finLoadOffice(ctx context.Context, q finQuerier) (uuid.UUID, *time.Location, float64, error) {
	var id uuid.UUID
	var tz string
	var rate float64
	err := q.QueryRow(ctx, `
		select o.id, o.timezone_name, s.eur_rate::float8
		from public.fin_settings s join public.offices o on o.id = s.office_id
		order by (o.code = 'warsaw') desc, o.code
		limit 1
	`).Scan(&id, &tz, &rate)
	if err != nil {
		return uuid.Nil, nil, 0, err
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc, _ = time.LoadLocation("Europe/Warsaw")
		if loc == nil {
			loc = time.UTC
		}
	}
	return id, loc, rate, nil
}

// finRequire authenticates a finance request. manager=true also requires manager or owner.
func (s *Server) finRequire(w http.ResponseWriter, r *http.Request, manager bool) (finViewer, bool) {
	actor, ok := actorFromContext(r.Context())
	if !ok {
		s.writeError(w, r, http.StatusUnauthorized, "unauthorized", "Unauthorized", nil)
		return finViewer{}, false
	}
	role, err := finRoleFor(r.Context(), s.pool, actor)
	if err != nil {
		s.finFail(w, r, err)
		return finViewer{}, false
	}
	if role == "" || (manager && role == finRoleBasic) {
		s.finForbidden(w, r)
		return finViewer{}, false
	}
	officeID, loc, rate, err := finLoadOffice(r.Context(), s.pool)
	if err != nil {
		s.finFail(w, r, err)
		return finViewer{}, false
	}
	return finViewer{Actor: actor, Role: role, OfficeID: officeID, Loc: loc, EURRate: rate}, true
}

func (s *Server) finFail(w http.ResponseWriter, r *http.Request, err error) {
	s.logger.Error("finance request failed", "error", err, "request_id", requestID(r.Context()), "path", r.URL.Path)
	s.writeError(w, r, http.StatusInternalServerError, "fin_failed", "Could not complete the finance request", nil)
}

func (s *Server) finForbidden(w http.ResponseWriter, r *http.Request) {
	s.writeError(w, r, http.StatusForbidden, finErrForbidden, "Not allowed in Finance", nil)
}

func (s *Server) finNotFound(w http.ResponseWriter, r *http.Request) {
	s.writeError(w, r, http.StatusNotFound, finErrNotFound, "Not found", nil)
}

func (s *Server) finInvalid(w http.ResponseWriter, r *http.Request, fields map[string]string) {
	s.writeError(w, r, http.StatusBadRequest, finErrValidation, "Check the highlighted fields", fields)
}

func (s *Server) finMonthClosed(w http.ResponseWriter, r *http.Request) {
	s.writeError(w, r, http.StatusConflict, finErrMonthClosed, "The month is closed; only the owner can change it", nil)
}

// finReadJSON reads the body once (for the idempotency hash) and decodes it strictly.
func finReadJSON(w http.ResponseWriter, r *http.Request, limit int64, dst any) ([]byte, error) {
	if r.Body == nil {
		return nil, errors.New("empty body")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		return nil, err
	}
	if dst == nil {
		return body, nil
	}
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return nil, err
	}
	if decoder.More() {
		return nil, errors.New("multiple JSON values")
	}
	return body, nil
}

// finBegin opens the write transaction and owns the Idempotency-Key: required on POST, honoured
// when present on PATCH/PUT/DELETE. A replay answers with the stored response.
func (s *Server) finBegin(w http.ResponseWriter, r *http.Request, v finViewer, operation string, body []byte) (pgx.Tx, string, bool) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" && r.Method == http.MethodPost {
		s.writeError(w, r, http.StatusBadRequest, "idempotency_key_required", "Idempotency-Key header is required", nil)
		return nil, "", false
	}
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		s.finFail(w, r, err)
		return nil, "", false
	}
	if key == "" {
		return tx, "", true
	}
	hash := sha256.Sum256([]byte(r.Method + "|" + r.URL.Path + "|" + r.URL.RawQuery + "|" + string(body)))
	cached, status, cachedBody, err := claimIdempotency(r, tx, v.Actor.ID, operation, key, hex.EncodeToString(hash[:]))
	if err != nil {
		_ = tx.Rollback(r.Context())
		s.writeError(w, r, http.StatusConflict, "idempotency_conflict", "Idempotency key was already used for another request", nil)
		return nil, "", false
	}
	if cached {
		_ = tx.Commit(r.Context())
		writeJSON(w, status, cachedBody)
		return nil, "", false
	}
	return tx, key, true
}

// finCommit stores the idempotent response (when a key was given), commits and writes it.
func (s *Server) finCommit(w http.ResponseWriter, r *http.Request, tx pgx.Tx, v finViewer, operation, key string, status int, value any) {
	raw, err := json.Marshal(value)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	if key != "" {
		if _, err := tx.Exec(r.Context(), `
			update public.api_idempotency_keys set response_status=$4, response_body=$5::jsonb
			where actor_id=$1 and operation=$2 and idempotency_key=$3
		`, v.Actor.ID, operation, key, status, raw); err != nil {
			s.finFail(w, r, err)
			return
		}
	}
	if err := tx.Commit(r.Context()); err != nil {
		s.finFail(w, r, err)
		return
	}
	writeJSON(w, status, json.RawMessage(raw))
}

// ---- closed months -----------------------------------------------------------------------------

func finMonthStart(d time.Time) time.Time {
	return time.Date(d.Year(), d.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func finIsMonthClosed(ctx context.Context, q finQuerier, officeID uuid.UUID, day time.Time) (bool, error) {
	var closed bool
	err := q.QueryRow(ctx, `
		select exists(select 1 from public.fin_month_closes
		  where office_id = $1 and month = $2 and closed_at is not null and reopened_at is null)
	`, officeID, finMonthStart(day)).Scan(&closed)
	return closed, err
}

func finClosedMonths(ctx context.Context, q finQuerier, officeID uuid.UUID) ([]string, error) {
	rows, err := q.Query(ctx, `
		select to_char(month, 'YYYY-MM') from public.fin_month_closes
		where office_id = $1 and closed_at is not null and reopened_at is null order by month
	`, officeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ---- history -----------------------------------------------------------------------------------

// finSnapshot is the audited row (without bookkeeping columns).
func finSnapshot(ctx context.Context, q finQuerier, entryID uuid.UUID) (json.RawMessage, error) {
	var raw []byte
	err := q.QueryRow(ctx, `
		select to_jsonb(e) - 'created_at' - 'updated_at' - 'updated_by' - 'version' - 'office_id'
		from public.fin_entries e where e.id = $1
	`, entryID).Scan(&raw)
	return raw, err
}

func finWriteHistory(ctx context.Context, q finQuerier, entryID, actorID uuid.UUID, action string, before, after json.RawMessage) error {
	var b, a any
	if len(before) > 0 {
		b = []byte(before)
	}
	if len(after) > 0 {
		a = []byte(after)
	}
	_, err := q.Exec(ctx, `
		insert into public.fin_entry_history (entry_id, action, changed_by, before, after)
		values ($1, $2, $3, $4::jsonb, $5::jsonb)
	`, entryID, action, actorID, b, a)
	return err
}

// finDiff lists changed keys as {key: [old, new]} (pure; used by the drawer's audit list).
func finDiff(before, after json.RawMessage) map[string][2]any {
	out := map[string][2]any{}
	if len(before) == 0 || len(after) == 0 {
		return out
	}
	var b, a map[string]any
	if json.Unmarshal(before, &b) != nil || json.Unmarshal(after, &a) != nil {
		return out
	}
	keys := map[string]struct{}{}
	for k := range b {
		keys[k] = struct{}{}
	}
	for k := range a {
		keys[k] = struct{}{}
	}
	for k := range keys {
		switch k {
		case "deleted_by", "created_by":
			continue
		}
		bv, _ := json.Marshal(b[k])
		av, _ := json.Marshal(a[k])
		if string(bv) != string(av) {
			out[k] = [2]any{b[k], a[k]}
		}
	}
	return out
}

func finParseDate(raw string) (time.Time, bool) {
	t, err := time.Parse("2006-01-02", strings.TrimSpace(raw))
	return t, err == nil
}

// finParseMonth accepts YYYY-MM or YYYY-MM-DD and returns the first day of that month.
func finParseMonth(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if t, err := time.Parse("2006-01", raw); err == nil {
		return t, true
	}
	if t, ok := finParseDate(raw); ok {
		return finMonthStart(t), true
	}
	return time.Time{}, false
}

func finActorName(ctx context.Context, q finQuerier, id uuid.UUID) *string {
	var name *string
	_ = q.QueryRow(ctx, `select display_name from public.profiles where id = $1`, id).Scan(&name)
	return name
}

// finQueryJSONList runs a query returning one jsonb per row.
func finQueryJSONList(ctx context.Context, q finQuerier, sql string, args ...any) ([]json.RawMessage, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []json.RawMessage{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		out = append(out, json.RawMessage(raw))
	}
	return out, rows.Err()
}

func finUUIDParam(r *http.Request, name string) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue(name))
	return id, err == nil
}
