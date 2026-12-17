package crmapi

// Finance portal — entries: list, detail (+ history, files, permissions), create, patch (optimistic
// version), soft delete, bulk (verify / set category / set project). Brief FB0 §1, §4.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// finEntryJSON renders one EntryListItem (alias e; joins in finEntryFrom).
const finEntryJSON = `jsonb_build_object(
	'id', e.id, 'type', e.type, 'occurredOn', e.occurred_on,
	'amount', e.amount, 'currency', e.currency, 'rate', e.rate, 'amountPln', e.amount_pln,
	'direction', case when e.type in ('income','contribution') then 'in' when e.type = 'expense' then 'out'
		when e.type = 'adjustment' then case when e.adj_sign > 0 then 'in' else 'out' end else 'move' end,
	'signedPln', case when e.type = 'expense' then -e.amount_pln when e.type = 'adjustment' then e.adj_sign * e.amount_pln
		else e.amount_pln end,
	'adjSign', e.adj_sign,
	'from', case when fa.id is null then null else jsonb_build_object('id', fa.id, 'code', fa.code, 'kind', fa.kind, 'name', fa.name) end,
	'to', case when ta.id is null then null else jsonb_build_object('id', ta.id, 'code', ta.code, 'kind', ta.kind, 'name', ta.name) end,
	'category', case when c.id is null then null else jsonb_build_object('id', c.id, 'code', c.code, 'icon', c.icon,
		'nameUk', c.name_uk, 'namePl', c.name_pl, 'nameEn', c.name_en) end,
	'person', case when pe.id is null then null else jsonb_build_object('id', pe.id, 'name', pe.name, 'kind', pe.kind) end,
	'project', case when pr.id is null then null else jsonb_build_object('id', pr.id, 'name', pr.name) end,
	'projectLine', case when pl.id is null then null else jsonb_build_object('id', pl.id, 'name', pl.name) end,
	'forPeriod', to_char(e.for_period, 'YYYY-MM'),
	'comment', e.comment, 'status', e.status, 'source', e.source, 'sourceRef', e.source_ref,
	'counterparty', bl.counterparty,
	'filesCount', (select count(*) from public.fin_files f where f.entry_id = e.id and f.status = 'ready' and f.deleted_at is null),
	'createdBy', case when e.created_by is null then null else jsonb_build_object('id', e.created_by, 'name', cp.display_name) end,
	'createdAt', e.created_at, 'updatedAt', e.updated_at, 'version', e.version,
	'deletedAt', e.deleted_at,
	'monthClosed', exists(select 1 from public.fin_month_closes mc where mc.office_id = e.office_id
		and mc.month = date_trunc('month', e.occurred_on)::date and mc.closed_at is not null and mc.reopened_at is null)
)`

const finEntryFrom = `
	from public.fin_entries e
	left join public.fin_accounts fa on fa.id = e.from_account_id
	left join public.fin_accounts ta on ta.id = e.to_account_id
	left join public.fin_categories c on c.id = e.category_id
	left join public.fin_people pe on pe.id = e.person_id
	left join public.fin_projects pr on pr.id = e.project_id
	left join public.fin_project_lines pl on pl.id = e.project_line_id
	left join public.fin_bank_lines bl on bl.id = e.bank_line_id
	left join public.profiles cp on cp.id = e.created_by
`

type finEntryRequest struct {
	Type          string      `json:"type"`
	OccurredOn    string      `json:"occurredOn"`
	Amount        float64     `json:"amount"`
	Currency      string      `json:"currency"`
	Rate          *float64    `json:"rate"`
	FromAccountID *uuid.UUID  `json:"fromAccountId"`
	ToAccountID   *uuid.UUID  `json:"toAccountId"`
	AdjSign       *int        `json:"adjSign"`
	CategoryID    *uuid.UUID  `json:"categoryId"`
	PersonID      *uuid.UUID  `json:"personId"`
	ProjectID     *uuid.UUID  `json:"projectId"`
	ProjectLineID *uuid.UUID  `json:"projectLineId"`
	ForPeriod     *string     `json:"forPeriod"`
	Comment       *string     `json:"comment"`
	FileIDs       []uuid.UUID `json:"fileIds,omitempty"`
	Status        *string     `json:"status,omitempty"`
	Version       *int        `json:"version,omitempty"`
}

// finEntryRow is the stored entry as the rules need it.
type finEntryRow struct {
	ID          uuid.UUID
	Req         finEntryRequest
	Status      string
	Source      string
	CreatedBy   *uuid.UUID
	Deleted     bool
	Version     int
	OccurredOn  time.Time
	BankLineID  *uuid.UUID
	MonthClosed bool
}

func finLoadEntry(ctx context.Context, q finQuerier, officeID, id uuid.UUID, lock bool) (*finEntryRow, error) {
	sql := `
		select e.id, e.type, e.occurred_on, e.amount::float8, e.currency, e.rate::float8, e.from_account_id, e.to_account_id,
		       e.adj_sign, e.category_id, e.person_id, e.project_id, e.project_line_id, to_char(e.for_period, 'YYYY-MM'),
		       e.comment, e.status, e.source, e.created_by, e.deleted_at is not null, e.version, e.bank_line_id
		from public.fin_entries e where e.id = $1 and e.office_id = $2`
	if lock {
		sql += ` for update`
	}
	var row finEntryRow
	var rate float64
	var adj *int16
	err := q.QueryRow(ctx, sql, id, officeID).Scan(&row.ID, &row.Req.Type, &row.OccurredOn, &row.Req.Amount, &row.Req.Currency,
		&rate, &row.Req.FromAccountID, &row.Req.ToAccountID, &adj, &row.Req.CategoryID, &row.Req.PersonID,
		&row.Req.ProjectID, &row.Req.ProjectLineID, &row.Req.ForPeriod, &row.Req.Comment, &row.Status, &row.Source,
		&row.CreatedBy, &row.Deleted, &row.Version, &row.BankLineID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	row.Req.OccurredOn = row.OccurredOn.Format("2006-01-02")
	row.Req.Rate = &rate
	if adj != nil {
		v := int(*adj)
		row.Req.AdjSign = &v
	}
	closed, err := finIsMonthClosed(ctx, q, officeID, row.OccurredOn)
	if err != nil {
		return nil, err
	}
	row.MonthClosed = closed
	return &row, nil
}

func (row finEntryRow) state() finEntryState {
	return finEntryState{CreatedBy: row.CreatedBy, Status: row.Status, Deleted: row.Deleted, MonthClosed: row.MonthClosed}
}

// finResolveDraft loads the referenced accounts, category, person, project and line.
func finResolveDraft(ctx context.Context, q finQuerier, officeID uuid.UUID, req finEntryRequest, source, status string, existing *finEntryRequest) (finEntryDraft, error) {
	d := finEntryDraft{
		Type: req.Type, OccurredOn: req.OccurredOn, Amount: req.Amount, Currency: req.Currency, Rate: req.Rate,
		AdjSign: req.AdjSign, ForPeriod: req.ForPeriod, Comment: req.Comment, Source: source, Status: status,
		FromSet: req.FromAccountID != nil, ToSet: req.ToAccountID != nil, CategorySet: req.CategoryID != nil,
		PersonSet: req.PersonID != nil, ProjectSet: req.ProjectID != nil, ProjectLineSet: req.ProjectLineID != nil,
	}
	same := func(a, b *uuid.UUID) bool { return a != nil && b != nil && *a == *b }
	if existing != nil {
		d.UnchangedFrom = same(req.FromAccountID, existing.FromAccountID)
		d.UnchangedTo = same(req.ToAccountID, existing.ToAccountID)
		d.UnchangedCategory = same(req.CategoryID, existing.CategoryID)
		d.UnchangedPerson = same(req.PersonID, existing.PersonID)
	}
	account := func(id *uuid.UUID) (*finAccountRef, error) {
		if id == nil {
			return nil, nil
		}
		var a finAccountRef
		var code *string
		err := q.QueryRow(ctx, `select id, code, kind, is_active from public.fin_accounts where id = $1 and office_id = $2`, *id, officeID).
			Scan(&a.ID, &code, &a.Kind, &a.IsActive)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if code != nil {
			a.Code = *code
		}
		return &a, err
	}
	var err error
	if d.From, err = account(req.FromAccountID); err != nil {
		return d, err
	}
	if d.To, err = account(req.ToAccountID); err != nil {
		return d, err
	}
	if req.CategoryID != nil {
		var c finCategoryRef
		err := q.QueryRow(ctx, `select id, code, kind, is_active from public.fin_categories where id = $1 and office_id = $2`, *req.CategoryID, officeID).
			Scan(&c.ID, &c.Code, &c.Kind, &c.IsActive)
		if err == nil {
			d.Category = &c
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return d, err
		}
	}
	if req.PersonID != nil {
		var p finPersonRef
		err := q.QueryRow(ctx, `select id, owner_account_id, is_active from public.fin_people where id = $1 and office_id = $2`, *req.PersonID, officeID).
			Scan(&p.ID, &p.OwnerAccountID, &p.IsActive)
		if err == nil {
			d.Person = &p
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return d, err
		}
	}
	if req.ProjectID != nil {
		var id uuid.UUID
		err := q.QueryRow(ctx, `select id from public.fin_projects where id = $1 and office_id = $2`, *req.ProjectID, officeID).Scan(&id)
		if err == nil {
			d.ProjectID = &id
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return d, err
		}
	}
	if req.ProjectLineID != nil {
		var l finLineRef
		err := q.QueryRow(ctx, `select id, project_id from public.fin_project_lines where id = $1`, *req.ProjectLineID).Scan(&l.ID, &l.ProjectID)
		if err == nil {
			d.ProjectLine = &l
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return d, err
		}
	}
	return d, nil
}

func finEntryJSONByID(ctx context.Context, q finQuerier, id uuid.UUID) (json.RawMessage, error) {
	var raw []byte
	err := q.QueryRow(ctx, `select `+finEntryJSON+finEntryFrom+` where e.id = $1`, id).Scan(&raw)
	return raw, err
}

type finBalanceJSON struct {
	AccountID  uuid.UUID `json:"accountId"`
	Code       *string   `json:"code"`
	Kind       string    `json:"kind"`
	Name       string    `json:"name"`
	BalancePln float64   `json:"balancePln"`
}

// finMoneyBalances: Bank / Cash / Credit balances today (for the mobile toast after a save).
func finMoneyBalances(ctx context.Context, q finQuerier, v finViewer) ([]finBalanceJSON, error) {
	rows, err := q.Query(ctx, `
		select account_id, code, kind, name, balance_pln::float8 from public.fin_balances($1, $2)
		where kind in ('bank', 'cash', 'credit') and is_active`, v.OfficeID, v.today())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []finBalanceJSON{}
	for rows.Next() {
		var b finBalanceJSON
		if err := rows.Scan(&b.AccountID, &b.Code, &b.Kind, &b.Name, &b.BalancePln); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

type finMutationResponse struct {
	Entry    json.RawMessage  `json:"entry"`
	Balances []finBalanceJSON `json:"balances"`
}

func (s *Server) finMutationResult(ctx context.Context, q finQuerier, v finViewer, id uuid.UUID) (finMutationResponse, error) {
	entry, err := finEntryJSONByID(ctx, q, id)
	if err != nil {
		return finMutationResponse{}, err
	}
	balances, err := finMoneyBalances(ctx, q, v)
	return finMutationResponse{Entry: entry, Balances: balances}, err
}

// ---- create ------------------------------------------------------------------------------------

func (s *Server) handleFinCreateEntry(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	var req finEntryRequest
	body, err := finReadJSON(w, r, 32*1024, &req)
	if err != nil {
		s.finInvalid(w, r, map[string]string{"body": "Invalid JSON"})
		return
	}
	if req.Status != nil || req.Version != nil {
		s.finInvalid(w, r, map[string]string{"status": "Not accepted on create"})
		return
	}
	if req.Type == "adjustment" && !v.isManager() {
		s.finForbidden(w, r)
		return
	}
	if req.Currency == "" {
		req.Currency = "PLN"
	}
	tx, key, ok := s.finBegin(w, r, v, "fin.entry.create", body)
	if !ok {
		return
	}
	defer tx.Rollback(r.Context())
	ctx := r.Context()
	draft, err := finResolveDraft(ctx, tx, v.OfficeID, req, "manual", "to_verify", nil)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	vals, fields := finValidateEntry(draft, v.EURRate)
	if len(fields) > 0 {
		s.finInvalid(w, r, fields)
		return
	}
	if !v.isOwner() {
		closed, err := finIsMonthClosed(ctx, tx, v.OfficeID, vals.OccurredOn)
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		if closed {
			s.finMonthClosed(w, r)
			return
		}
	}
	id, err := finInsertEntry(ctx, tx, v.OfficeID, v.Actor.ID, req, vals, "manual", nil, "to_verify", nil)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	if len(req.FileIDs) > 0 {
		tag, err := tx.Exec(ctx, `
			update public.fin_files set entry_id = $1
			where id = any($2::uuid[]) and office_id = $3 and entry_id is null and purpose = 'receipt'
			  and deleted_at is null and ($4 or uploaded_by = $5)
		`, id, req.FileIDs, v.OfficeID, v.isManager(), v.Actor.ID)
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		if int(tag.RowsAffected()) != len(req.FileIDs) {
			s.finInvalid(w, r, map[string]string{"fileIds": "Unknown or already attached file"})
			return
		}
	}
	after, err := finSnapshot(ctx, tx, id)
	if err == nil {
		err = finWriteHistory(ctx, tx, id, v.Actor.ID, "create", nil, after)
	}
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	resp, err := s.finMutationResult(ctx, tx, v, id)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	s.finCommit(w, r, tx, v, "fin.entry.create", key, http.StatusCreated, resp)
}

// finInsertEntry writes a validated entry. amount_pln = round(amount × rate, 2).
func finInsertEntry(ctx context.Context, q finQuerier, officeID, actorID uuid.UUID, req finEntryRequest, vals finEntryValues,
	source string, sourceRef *string, status string, bankLineID *uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	err := q.QueryRow(ctx, `
		insert into public.fin_entries (office_id, type, occurred_on, amount, currency, rate, amount_pln,
		  from_account_id, to_account_id, adj_sign, category_id, person_id, project_id, project_line_id, for_period,
		  comment, status, source, source_ref, bank_line_id, created_by, updated_by)
		values ($1, $2, $3, $4::numeric, $5, $6::numeric, round($4::numeric * $6::numeric, 2),
		  $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $20)
		returning id
	`, officeID, req.Type, vals.OccurredOn, finRound2(req.Amount), req.Currency, vals.Rate,
		req.FromAccountID, req.ToAccountID, req.AdjSign, req.CategoryID, req.PersonID, req.ProjectID, req.ProjectLineID,
		vals.ForPeriod, vals.Comment, status, source, sourceRef, bankLineID, actorID).Scan(&id)
	return id, err
}

// ---- patch -------------------------------------------------------------------------------------

func (s *Server) handleFinUpdateEntry(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	id, ok := finUUIDParam(r, "entryId")
	if !ok {
		s.finNotFound(w, r)
		return
	}
	body, err := finReadJSON(w, r, 32*1024, nil)
	var patch map[string]json.RawMessage
	if err == nil {
		err = json.Unmarshal(body, &patch)
	}
	if err != nil || patch == nil {
		s.finInvalid(w, r, map[string]string{"body": "Invalid JSON"})
		return
	}
	var version int
	if raw, ok := patch["version"]; !ok || json.Unmarshal(raw, &version) != nil || version <= 0 {
		s.finInvalid(w, r, map[string]string{"version": "Required"})
		return
	}
	tx, key, ok := s.finBegin(w, r, v, "fin.entry.update", body)
	if !ok {
		return
	}
	defer tx.Rollback(r.Context())
	ctx := r.Context()
	row, err := finLoadEntry(ctx, tx, v.OfficeID, id, true)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	if row == nil {
		s.finNotFound(w, r)
		return
	}
	if !finCanEdit(v.Role, v.Actor.ID, row.state()) {
		if row.MonthClosed && !row.Deleted && v.Role != finRoleBasic {
			s.finMonthClosed(w, r)
			return
		}
		s.finForbidden(w, r)
		return
	}
	if row.Version != version {
		s.writeError(w, r, http.StatusConflict, finErrVersion, "The entry was changed by someone else; reload it", nil)
		return
	}
	// Merge: fields present in the body replace the stored ones (null clears).
	base, _ := json.Marshal(row.Req)
	var merged map[string]json.RawMessage
	_ = json.Unmarshal(base, &merged)
	for k, raw := range patch {
		merged[k] = raw
	}
	mergedRaw, _ := json.Marshal(merged)
	var req finEntryRequest
	decoder := json.NewDecoder(strings.NewReader(string(mergedRaw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		s.finInvalid(w, r, map[string]string{"body": "Unknown or invalid field"})
		return
	}
	if _, ok := patch["currency"]; ok {
		if _, ok := patch["rate"]; !ok {
			req.Rate = nil // a new currency takes its default rate unless one is sent
		}
	}
	if len(req.FileIDs) > 0 {
		s.finInvalid(w, r, map[string]string{"fileIds": "Attach files with POST /v1/finance/files"})
		return
	}
	if req.Type == "adjustment" && row.Req.Type != "adjustment" && !v.isManager() {
		s.finForbidden(w, r)
		return
	}
	status := row.Status
	if req.Status != nil && *req.Status != row.Status {
		if !v.isManager() {
			s.finForbidden(w, r)
			return
		}
		if _, ok := finEntryStatuses[*req.Status]; !ok || *req.Status == "needs_category" {
			s.finInvalid(w, r, map[string]string{"status": "to_verify or verified"})
			return
		}
		status = *req.Status
	}
	// An imported line that gets its category becomes a normal "to verify" entry.
	if status == "needs_category" && ((req.Type == "expense" && req.CategoryID != nil) || (req.Type == "income" && req.ProjectID != nil)) {
		status = "to_verify"
	}
	draft, err := finResolveDraft(ctx, tx, v.OfficeID, req, row.Source, status, &row.Req)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	vals, fields := finValidateEntry(draft, v.EURRate)
	if len(fields) > 0 {
		s.finInvalid(w, r, fields)
		return
	}
	if !v.isOwner() && finMonthStart(vals.OccurredOn) != finMonthStart(row.OccurredOn) {
		closed, err := finIsMonthClosed(ctx, tx, v.OfficeID, vals.OccurredOn)
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		if closed {
			s.finMonthClosed(w, r)
			return
		}
	}
	before, err := finSnapshot(ctx, tx, id)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	if _, err := tx.Exec(ctx, `
		update public.fin_entries set type = $2, occurred_on = $3, amount = $4::numeric, currency = $5, rate = $6::numeric,
		  amount_pln = round($4::numeric * $6::numeric, 2), from_account_id = $7, to_account_id = $8, adj_sign = $9,
		  category_id = $10, person_id = $11, project_id = $12, project_line_id = $13, for_period = $14, comment = $15,
		  status = $16, updated_by = $17, updated_at = now(), version = version + 1
		where id = $1
	`, id, req.Type, vals.OccurredOn, finRound2(req.Amount), req.Currency, vals.Rate, req.FromAccountID, req.ToAccountID,
		req.AdjSign, req.CategoryID, req.PersonID, req.ProjectID, req.ProjectLineID, vals.ForPeriod, vals.Comment,
		status, v.Actor.ID); err != nil {
		s.finFail(w, r, err)
		return
	}
	after, err := finSnapshot(ctx, tx, id)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	action := "update"
	if status == "verified" && row.Status != "verified" && len(finDiff(before, after)) == 1 {
		action = "verify"
	}
	if err := finWriteHistory(ctx, tx, id, v.Actor.ID, action, before, after); err != nil {
		s.finFail(w, r, err)
		return
	}
	resp, err := s.finMutationResult(ctx, tx, v, id)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	s.finCommit(w, r, tx, v, "fin.entry.update", key, http.StatusOK, resp)
}

// ---- delete (soft) -----------------------------------------------------------------------------

func (s *Server) handleFinDeleteEntry(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	id, ok := finUUIDParam(r, "entryId")
	if !ok {
		s.finNotFound(w, r)
		return
	}
	tx, key, ok := s.finBegin(w, r, v, "fin.entry.delete", nil)
	if !ok {
		return
	}
	defer tx.Rollback(r.Context())
	ctx := r.Context()
	row, err := finLoadEntry(ctx, tx, v.OfficeID, id, true)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	if row == nil {
		s.finNotFound(w, r)
		return
	}
	if !finCanEdit(v.Role, v.Actor.ID, row.state()) {
		if row.MonthClosed && !row.Deleted && v.Role != finRoleBasic {
			s.finMonthClosed(w, r)
			return
		}
		s.finForbidden(w, r)
		return
	}
	if version, ok := parseIfMatch(r); ok && int(version) != row.Version {
		s.writeError(w, r, http.StatusConflict, finErrVersion, "The entry was changed by someone else; reload it", nil)
		return
	}
	if err := finSoftDelete(ctx, tx, id, v.Actor.ID); err != nil {
		s.finFail(w, r, err)
		return
	}
	resp, err := s.finMutationResult(ctx, tx, v, id)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	s.finCommit(w, r, tx, v, "fin.entry.delete", key, http.StatusOK, resp)
}

func finSoftDelete(ctx context.Context, q finQuerier, id, actorID uuid.UUID) error {
	before, err := finSnapshot(ctx, q, id)
	if err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `
		update public.fin_entries set deleted_at = now(), deleted_by = $2, updated_by = $2, updated_at = now(), version = version + 1
		where id = $1 and deleted_at is null`, id, actorID); err != nil {
		return err
	}
	after, err := finSnapshot(ctx, q, id)
	if err != nil {
		return err
	}
	return finWriteHistory(ctx, q, id, actorID, "delete", before, after)
}

// ---- detail ------------------------------------------------------------------------------------

func (s *Server) handleFinGetEntry(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	id, ok := finUUIDParam(r, "entryId")
	if !ok {
		s.finNotFound(w, r)
		return
	}
	ctx := r.Context()
	row, err := finLoadEntry(ctx, s.pool, v.OfficeID, id, false)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	if row == nil {
		s.finNotFound(w, r)
		return
	}
	entry, err := finEntryJSONByID(ctx, s.pool, id)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	history, err := finEntryHistory(ctx, s.pool, id)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	files, err := finQueryJSONList(ctx, s.pool, `select `+finFileJSON+finFileFrom+`
		where f.entry_id = $1 and f.status = 'ready' and f.deleted_at is null order by f.created_at`, id)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	st := row.state()
	canEdit := finCanEdit(v.Role, v.Actor.ID, st)
	writeJSON(w, http.StatusOK, map[string]any{
		"entry":   entry,
		"history": history,
		"files":   files,
		"permissions": map[string]bool{
			"canEdit":   canEdit,
			"canDelete": canEdit,
			"canVerify": finCanVerify(v.Role, st),
			"canAttach": !st.Deleted && (!st.MonthClosed || v.isOwner()),
		},
	})
}

type finHistoryItem struct {
	ID      uuid.UUID         `json:"id"`
	Action  string            `json:"action"`
	At      time.Time         `json:"at"`
	By      *finPersonName    `json:"by"`
	Changes map[string][2]any `json:"changes"`
	Before  json.RawMessage   `json:"before,omitempty"`
	After   json.RawMessage   `json:"after,omitempty"`
}

type finPersonName struct {
	ID   uuid.UUID `json:"id"`
	Name *string   `json:"name"`
}

func finEntryHistory(ctx context.Context, q finQuerier, entryID uuid.UUID) ([]finHistoryItem, error) {
	rows, err := q.Query(ctx, `
		select h.id, h.action, h.changed_at, h.changed_by, p.display_name, h.before, h.after
		from public.fin_entry_history h left join public.profiles p on p.id = h.changed_by
		where h.entry_id = $1 order by h.changed_at, h.id`, entryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []finHistoryItem{}
	for rows.Next() {
		var item finHistoryItem
		var by *uuid.UUID
		var name *string
		var before, after []byte
		if err := rows.Scan(&item.ID, &item.Action, &item.At, &by, &name, &before, &after); err != nil {
			return nil, err
		}
		if by != nil {
			item.By = &finPersonName{ID: *by, Name: name}
		}
		item.Before, item.After = before, after
		item.Changes = finDiff(before, after)
		if item.Action == "create" || item.Action == "attach" || item.Action == "detach" {
			item.Changes = map[string][2]any{}
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// ---- list --------------------------------------------------------------------------------------

type finListFilter struct {
	where []string
	args  []any
}

func (f *finListFilter) add(cond string, arg any) {
	f.args = append(f.args, arg)
	f.where = append(f.where, strings.ReplaceAll(cond, "$?", "$"+strconv.Itoa(len(f.args))))
}

// finMulti reads repeated (?a=1&a=2), bracketed (a[]=1) and comma-separated values.
func finMulti(r *http.Request, name string) []string {
	q := r.URL.Query()
	raw := append(q[name], q[name+"[]"]...)
	out := []string{}
	for _, v := range raw {
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func finUUIDs(values []string) ([]uuid.UUID, bool) {
	out := make([]uuid.UUID, 0, len(values))
	for _, v := range values {
		id, err := uuid.Parse(v)
		if err != nil {
			return nil, false
		}
		out = append(out, id)
	}
	return out, true
}

func finEncodeCursor(day string, createdAt time.Time, id uuid.UUID) string {
	return base64.RawURLEncoding.EncodeToString([]byte(day + "|" + createdAt.UTC().Format(time.RFC3339Nano) + "|" + id.String()))
}

func finDecodeCursor(raw string) (time.Time, time.Time, uuid.UUID, bool) {
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return time.Time{}, time.Time{}, uuid.Nil, false
	}
	parts := strings.Split(string(b), "|")
	if len(parts) != 3 {
		return time.Time{}, time.Time{}, uuid.Nil, false
	}
	day, ok := finParseDate(parts[0])
	at, err1 := time.Parse(time.RFC3339Nano, parts[1])
	id, err2 := uuid.Parse(parts[2])
	return day, at, id, ok && err1 == nil && err2 == nil
}

func (s *Server) handleFinListEntries(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	f := finListFilter{}
	f.add("e.office_id = $?", v.OfficeID)
	q := r.URL.Query()
	fields := map[string]string{}
	if raw := q.Get("from"); raw != "" {
		if d, ok := finParseDate(raw); ok {
			f.add("e.occurred_on >= $?", d)
		} else {
			fields["from"] = "YYYY-MM-DD"
		}
	}
	if raw := q.Get("to"); raw != "" {
		if d, ok := finParseDate(raw); ok {
			f.add("e.occurred_on <= $?", d)
		} else {
			fields["to"] = "YYYY-MM-DD"
		}
	}
	if types := finMulti(r, "type"); len(types) > 0 {
		f.add("e.type = any($?::text[])", types)
	}
	if sources := finMulti(r, "source"); len(sources) > 0 {
		f.add("e.source = any($?::text[])", sources)
	}
	for _, spec := range []struct{ param, cond string }{
		{"accountId", "(e.from_account_id = any($?::uuid[]) or e.to_account_id = any($?::uuid[]))"},
		{"categoryId", "e.category_id = any($?::uuid[])"},
		{"personId", "e.person_id = any($?::uuid[])"},
		{"projectId", "e.project_id = any($?::uuid[])"},
	} {
		if values := finMulti(r, spec.param); len(values) > 0 {
			ids, ok := finUUIDs(values)
			if !ok {
				fields[spec.param] = "Invalid id"
				continue
			}
			f.add(spec.cond, ids)
		}
	}
	statuses := finMulti(r, "status")
	includeDeleted := false
	plain := []string{}
	for _, st := range statuses {
		if st == "deleted" {
			includeDeleted = true
		} else {
			plain = append(plain, st)
		}
	}
	switch {
	case includeDeleted && len(plain) > 0:
		f.add("(e.deleted_at is not null or (e.deleted_at is null and e.status = any($?::text[])))", plain)
	case includeDeleted:
		f.where = append(f.where, "e.deleted_at is not null")
	case len(plain) > 0:
		f.where = append(f.where, "e.deleted_at is null")
		f.add("e.status = any($?::text[])", plain)
	default:
		f.where = append(f.where, "e.deleted_at is null")
	}
	if search := strings.TrimSpace(q.Get("q")); search != "" {
		f.add(`(e.comment ilike $? or pe.name ilike $? or pr.name ilike $? or c.name_en ilike $? or c.name_uk ilike $?
			or c.name_pl ilike $? or e.source_ref ilike $? or bl.counterparty ilike $? or bl.description ilike $?
			or e.amount::text like $?)`, "%"+strings.ReplaceAll(search, "%", `\%`)+"%")
	}
	limit := 50
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 200 {
			fields["limit"] = "1..200"
		} else {
			limit = n
		}
	}
	if len(fields) > 0 {
		s.finInvalid(w, r, fields)
		return
	}
	ctx := r.Context()
	where := " where " + strings.Join(f.where, " and ")

	var totals struct {
		InPln  float64 `json:"inPln"`
		OutPln float64 `json:"outPln"`
		NetPln float64 `json:"netPln"`
		Count  int     `json:"count"`
	}
	if err := s.pool.QueryRow(ctx, `
		select coalesce(sum(e.amount_pln) filter (where e.type in ('income','contribution') or (e.type = 'adjustment' and e.adj_sign > 0)), 0)::float8,
		       coalesce(sum(e.amount_pln) filter (where e.type = 'expense' or (e.type = 'adjustment' and e.adj_sign < 0)), 0)::float8,
		       count(*)`+finEntryFrom+where, f.args...).Scan(&totals.InPln, &totals.OutPln, &totals.Count); err != nil {
		s.finFail(w, r, err)
		return
	}
	totals.NetPln = finRound2(totals.InPln - totals.OutPln)

	if raw := q.Get("cursor"); raw != "" {
		day, at, id, ok := finDecodeCursor(raw)
		if !ok {
			s.finInvalid(w, r, map[string]string{"cursor": "Invalid cursor"})
			return
		}
		f.args = append(f.args, day, at, id)
		n := len(f.args)
		f.where = append(f.where, fmt.Sprintf("(e.occurred_on, e.created_at, e.id) < ($%d, $%d, $%d)", n-2, n-1, n))
		where = " where " + strings.Join(f.where, " and ")
	}
	rows, err := s.pool.Query(ctx, `select `+finEntryJSON+`, e.occurred_on, e.created_at, e.id`+finEntryFrom+where+
		fmt.Sprintf(" order by e.occurred_on desc, e.created_at desc, e.id desc limit %d", limit+1), f.args...)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	defer rows.Close()
	items := []json.RawMessage{}
	var nextCursor *string
	for rows.Next() {
		var raw []byte
		var day, at time.Time
		var id uuid.UUID
		if err := rows.Scan(&raw, &day, &at, &id); err != nil {
			s.finFail(w, r, err)
			return
		}
		if len(items) == limit {
			last := items[len(items)-1]
			var lastItem struct {
				ID         uuid.UUID `json:"id"`
				OccurredOn string    `json:"occurredOn"`
				CreatedAt  time.Time `json:"createdAt"`
			}
			_ = json.Unmarshal(last, &lastItem)
			c := finEncodeCursor(lastItem.OccurredOn, lastItem.CreatedAt, lastItem.ID)
			nextCursor = &c
			break
		}
		items = append(items, raw)
	}
	if err := rows.Err(); err != nil {
		s.finFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "totals": totals, "nextCursor": nextCursor})
}

// ---- bulk --------------------------------------------------------------------------------------

type finBulkRequest struct {
	IDs    []uuid.UUID `json:"ids"`
	Action string      `json:"action"`
	Value  *uuid.UUID  `json:"value"`
}

func (s *Server) handleFinBulkEntries(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, true)
	if !ok {
		return
	}
	var req finBulkRequest
	body, err := finReadJSON(w, r, 64*1024, &req)
	if err != nil {
		s.finInvalid(w, r, map[string]string{"body": "Invalid JSON"})
		return
	}
	fields := map[string]string{}
	if len(req.IDs) == 0 || len(req.IDs) > 500 {
		fields["ids"] = "1..500 ids"
	}
	switch req.Action {
	case "verify":
	case "set_category":
		if req.Value == nil {
			fields["value"] = "Category id required"
		}
	case "set_project":
	default:
		fields["action"] = "verify, set_category or set_project"
	}
	if len(fields) > 0 {
		s.finInvalid(w, r, fields)
		return
	}
	tx, key, ok := s.finBegin(w, r, v, "fin.entry.bulk", body)
	if !ok {
		return
	}
	defer tx.Rollback(r.Context())
	ctx := r.Context()

	var category *finCategoryRef
	if req.Action == "set_category" {
		var c finCategoryRef
		err := tx.QueryRow(ctx, `select id, code, kind, is_active from public.fin_categories where id = $1 and office_id = $2`, *req.Value, v.OfficeID).
			Scan(&c.ID, &c.Code, &c.Kind, &c.IsActive)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !c.IsActive) {
			s.finInvalid(w, r, map[string]string{"value": "Unknown or inactive category"})
			return
		}
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		category = &c
	}
	if req.Action == "set_project" && req.Value != nil {
		var exists bool
		if err := tx.QueryRow(ctx, `select exists(select 1 from public.fin_projects where id = $1 and office_id = $2)`, *req.Value, v.OfficeID).Scan(&exists); err != nil {
			s.finFail(w, r, err)
			return
		}
		if !exists {
			s.finInvalid(w, r, map[string]string{"value": "Unknown project"})
			return
		}
	}

	updated, skipped := 0, 0
	for _, id := range req.IDs {
		row, err := finLoadEntry(ctx, tx, v.OfficeID, id, true)
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		if row == nil || row.Deleted {
			skipped++
			continue
		}
		if row.MonthClosed && !v.isOwner() {
			s.finMonthClosed(w, r)
			return
		}
		before, err := finSnapshot(ctx, tx, id)
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		action := "update"
		var tag interface{ RowsAffected() int64 }
		switch req.Action {
		case "verify":
			if row.Status != "to_verify" {
				skipped++
				continue
			}
			action = "verify"
			tag, err = tx.Exec(ctx, `update public.fin_entries set status = 'verified', updated_by = $2, updated_at = now(), version = version + 1 where id = $1`, id, v.Actor.ID)
		case "set_category":
			ok := (row.Req.Type == "expense" && category.Kind == "expense") || (row.Req.Type == "income" && category.Kind == "income")
			if !ok {
				skipped++
				continue
			}
			tag, err = tx.Exec(ctx, `
				update public.fin_entries set category_id = $2,
				  status = case when status = 'needs_category' then 'to_verify' else status end,
				  updated_by = $3, updated_at = now(), version = version + 1
				where id = $1`, id, category.ID, v.Actor.ID)
		case "set_project":
			tag, err = tx.Exec(ctx, `
				update public.fin_entries set project_id = $2,
				  status = case when status = 'needs_category' and type = 'income' and $2::uuid is not null then 'to_verify' else status end,
				  project_line_id = case when $2::uuid is distinct from project_id then null else project_line_id end,
				  updated_by = $3, updated_at = now(), version = version + 1
				where id = $1`, id, req.Value, v.Actor.ID)
		}
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		if tag.RowsAffected() == 0 {
			skipped++
			continue
		}
		after, err := finSnapshot(ctx, tx, id)
		if err == nil {
			err = finWriteHistory(ctx, tx, id, v.Actor.ID, action, before, after)
		}
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		updated++
	}
	s.finCommit(w, r, tx, v, "fin.entry.bulk", key, http.StatusOK, map[string]int{"updated": updated, "skipped": skipped})
}
