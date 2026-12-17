package crmapi

// Finance portal — bank statement import (F7, F-D7): preview → commit → undo (last import only).
// The CSV is uploaded first through POST /v1/finance/files (purpose=import). Lines are matched by
// fingerprint (duplicates, skipped) and to existing manual entries (same account, date, amount).
// New lines become entries with source=bank, status=needs_category. Manager + owner only.

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dzebovski/kolss-platform-api/internal/storage"
)

type finImportRequest struct {
	FileID    uuid.UUID `json:"fileId"`
	AccountID uuid.UUID `json:"accountId"`
	LineIDs   []string  `json:"lineIds,omitempty"`
}

type finImportLine struct {
	LineID       string     `json:"lineId"`
	LineNo       int        `json:"lineNo"`
	BookedOn     string     `json:"bookedOn"`
	Amount       float64    `json:"amount"`
	Currency     string     `json:"currency"`
	Counterparty string     `json:"counterparty"`
	Description  string     `json:"description"`
	BalanceAfter *float64   `json:"balanceAfter"`
	Duplicate    bool       `json:"duplicate"`
	MatchEntryID *uuid.UUID `json:"matchEntryId"`
	MonthClosed  bool       `json:"monthClosed"`

	fingerprint string
	line        ersteLine
}

type finImportStatement struct {
	Balance    *float64 `json:"balance"`
	Date       *string  `json:"date"`
	PeriodFrom *string  `json:"periodFrom"`
	PeriodTo   *string  `json:"periodTo"`
}

func finGrosze(v int64) float64 { return float64(v) / 100 }

func finDateStr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.Format("2006-01-02")
	return &s
}

// finAnalyseImport loads the file, parses it and flags duplicates and matches. Errors with a code
// are user errors (fin_import_format, fin_validation, fin_not_found).
func (s *Server) finAnalyseImport(ctx context.Context, q finQuerier, v finViewer, req finImportRequest) (ersteStatement, []finImportLine, string, map[string]string, error) {
	var st ersteStatement
	var kind string
	var active bool
	err := q.QueryRow(ctx, `select kind, is_active from public.fin_accounts where id = $1 and office_id = $2`, req.AccountID, v.OfficeID).Scan(&kind, &active)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (kind != "bank" || !active)) {
		return st, nil, finErrValidation, map[string]string{"accountId": "Choose an active bank account"}, nil
	}
	if err != nil {
		return st, nil, "", nil, err
	}
	var bucket, path, mime, status, purpose string
	err = q.QueryRow(ctx, `select storage_bucket, storage_path, mime_type, status, purpose from public.fin_files
		where id = $1 and office_id = $2 and deleted_at is null`, req.FileID, v.OfficeID).Scan(&bucket, &path, &mime, &status, &purpose)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, nil, finErrValidation, map[string]string{"fileId": "Unknown file"}, nil
	}
	if err != nil {
		return st, nil, "", nil, err
	}
	if status != "ready" || purpose != "import" {
		return st, nil, finErrValidation, map[string]string{"fileId": "Upload and confirm the statement first"}, nil
	}
	if mime != "text/csv" {
		return st, nil, finErrImportFormat, map[string]string{"fileId": "Upload the CSV export"}, nil
	}
	if s.storage == nil {
		return st, nil, "", nil, storage.ErrNotConfigured
	}
	data, err := s.storage.GetObject(ctx, storage.HeadObjectInput{Bucket: bucket, Key: path}, finMaxFileBytes)
	if err != nil {
		return st, nil, "", nil, err
	}
	st, err = parseErsteStatement(data)
	if err != nil {
		return st, nil, finErrImportFormat, map[string]string{"fileId": strings.TrimPrefix(err.Error(), errErsteFormat.Error()+": ")}, nil
	}
	fps := ersteFingerprints(req.AccountID.String(), st.Lines)
	existing := map[string]bool{}
	rows, err := q.Query(ctx, `select fingerprint from public.fin_bank_lines where fingerprint = any($1::text[]) and undone_at is null`, fps)
	if err != nil {
		return st, nil, "", nil, err
	}
	for rows.Next() {
		var fp string
		if err := rows.Scan(&fp); err != nil {
			rows.Close()
			return st, nil, "", nil, err
		}
		existing[fp] = true
	}
	rows.Close()
	closed := map[string]bool{}
	months, err := finClosedMonths(ctx, q, v.OfficeID)
	if err != nil {
		return st, nil, "", nil, err
	}
	for _, m := range months {
		closed[m] = true
	}
	used := map[uuid.UUID]bool{}
	lines := make([]finImportLine, 0, len(st.Lines))
	for i, l := range st.Lines {
		item := finImportLine{LineID: strconv.Itoa(l.LineNo), LineNo: l.LineNo, BookedOn: l.BookedOn.Format("2006-01-02"),
			Amount: finGrosze(l.AmountGrosze), Currency: l.Currency, Counterparty: l.Counterparty, Description: l.Description,
			Duplicate: existing[fps[i]], MonthClosed: closed[l.BookedOn.Format("2006-01")], fingerprint: fps[i], line: l}
		if l.BalanceAfter != nil {
			b := finGrosze(*l.BalanceAfter)
			item.BalanceAfter = &b
		}
		if !item.Duplicate {
			abs := l.AmountGrosze
			if abs < 0 {
				abs = -abs
			}
			cond := `e.to_account_id = $2`
			if l.AmountGrosze < 0 {
				cond = `e.from_account_id = $2 and e.type <> 'adjustment'`
			}
			mrows, err := q.Query(ctx, `
				select e.id from public.fin_entries e
				where e.office_id = $1 and e.deleted_at is null and e.bank_line_id is null and e.source <> 'bank'
				  and e.occurred_on = $3 and e.amount_pln = $4::numeric / 100 and `+cond+`
				order by e.created_at`, v.OfficeID, req.AccountID, l.BookedOn, abs)
			if err != nil {
				return st, nil, "", nil, err
			}
			for mrows.Next() {
				var id uuid.UUID
				if err := mrows.Scan(&id); err != nil {
					mrows.Close()
					return st, nil, "", nil, err
				}
				if !used[id] && item.MatchEntryID == nil {
					used[id] = true
					item.MatchEntryID = &id
				}
			}
			mrows.Close()
		}
		lines = append(lines, item)
	}
	return st, lines, "", nil, nil
}

func finStatementJSON(st ersteStatement) finImportStatement {
	out := finImportStatement{Date: finDateStr(st.StatementDate), PeriodFrom: finDateStr(st.PeriodFrom), PeriodTo: finDateStr(st.PeriodTo)}
	if st.StatementBalance != nil {
		b := finGrosze(*st.StatementBalance)
		out.Balance = &b
	}
	return out
}

func (s *Server) finImportUserError(w http.ResponseWriter, r *http.Request, code string, fields map[string]string) {
	if code == finErrImportFormat {
		msg := "Statement format not recognised — upload the Erste CSV export"
		if f := fields["fileId"]; f != "" {
			msg = f
		}
		s.writeError(w, r, http.StatusBadRequest, code, msg, fields)
		return
	}
	s.finInvalid(w, r, fields)
}

func (s *Server) handleFinImportPreview(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, true)
	if !ok {
		return
	}
	var req finImportRequest
	if _, err := finReadJSON(w, r, 16*1024, &req); err != nil {
		s.finInvalid(w, r, map[string]string{"body": "Invalid JSON"})
		return
	}
	st, lines, code, fields, err := s.finAnalyseImport(r.Context(), s.pool, v, req)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	if code != "" {
		s.finImportUserError(w, r, code, fields)
		return
	}
	dups, matches := 0, 0
	for _, l := range lines {
		if l.Duplicate {
			dups++
		} else if l.MatchEntryID != nil {
			matches++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"fileId": req.FileID, "accountId": req.AccountID, "format": "erste_csv",
		"statement": finStatementJSON(st), "lines": lines,
		"totals": map[string]int{"lines": len(lines), "duplicates": dups, "matches": matches, "new": len(lines) - dups - matches},
	})
}

const finImportJSON = `jsonb_build_object('id', i.id, 'accountId', i.account_id, 'accountName', a.name, 'fileId', i.file_id,
	'fileName', f.file_name, 'format', i.format, 'periodFrom', i.period_from, 'periodTo', i.period_to,
	'statementBalance', i.statement_balance, 'statementDate', i.statement_date, 'linesTotal', i.lines_total,
	'linesImported', i.lines_imported, 'linesMatched', i.lines_matched, 'linesDuplicate', i.lines_duplicate,
	'importedAt', i.imported_at, 'importedBy', case when i.imported_by is null then null else jsonb_build_object('id', i.imported_by, 'name', p.display_name) end,
	'undoneAt', i.undone_at,
	'isLatest', i.undone_at is null and not exists(select 1 from public.fin_bank_imports i2 where i2.office_id = i.office_id
		and i2.undone_at is null and i2.imported_at > i.imported_at))`

const finImportFrom = ` from public.fin_bank_imports i join public.fin_accounts a on a.id = i.account_id
	left join public.fin_files f on f.id = i.file_id left join public.profiles p on p.id = i.imported_by `

func (s *Server) handleFinImportCommit(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, true)
	if !ok {
		return
	}
	var req finImportRequest
	body, err := finReadJSON(w, r, 64*1024, &req)
	if err != nil {
		s.finInvalid(w, r, map[string]string{"body": "Invalid JSON"})
		return
	}
	tx, key, ok := s.finBegin(w, r, v, "fin.import.commit", body)
	if !ok {
		return
	}
	defer tx.Rollback(r.Context())
	ctx := r.Context()
	// One import at a time per office.
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtext('fin_import:' || $1::text))`, v.OfficeID); err != nil {
		s.finFail(w, r, err)
		return
	}
	st, lines, code, fields, err := s.finAnalyseImport(ctx, tx, v, req)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	if code != "" {
		s.finImportUserError(w, r, code, fields)
		return
	}
	selected := map[string]bool{}
	for _, id := range req.LineIDs {
		selected[id] = true
	}
	take := func(l finImportLine) bool { return len(req.LineIDs) == 0 || selected[l.LineID] }
	for _, l := range lines {
		if take(l) && !l.Duplicate && l.MonthClosed && !v.isOwner() {
			s.finMonthClosed(w, r)
			return
		}
	}
	var importID uuid.UUID
	if err := tx.QueryRow(ctx, `
		insert into public.fin_bank_imports (office_id, account_id, file_id, period_from, period_to, statement_balance, statement_date, lines_total, imported_by)
		values ($1, $2, $3, $4, $5, $6::numeric, $7, $8, $9) returning id
	`, v.OfficeID, req.AccountID, req.FileID, st.PeriodFrom, st.PeriodTo, finStatementJSON(st).Balance, st.StatementDate, len(lines), v.Actor.ID).Scan(&importID); err != nil {
		s.finFail(w, r, err)
		return
	}
	if _, err := tx.Exec(ctx, `update public.fin_files set import_id = $2 where id = $1`, req.FileID, importID); err != nil {
		s.finFail(w, r, err)
		return
	}
	imported, matched, dups := 0, 0, 0
	for _, l := range lines {
		if l.Duplicate {
			dups++
			continue
		}
		if !take(l) {
			continue
		}
		var lineID uuid.UUID
		if err := tx.QueryRow(ctx, `
			insert into public.fin_bank_lines (office_id, import_id, account_id, line_no, booked_on, amount, currency, counterparty,
			  description, balance_after, fingerprint, matched)
			values ($1, $2, $3, $4, $5, $6::numeric, $7, $8, $9, $10::numeric, $11, $12) returning id
		`, v.OfficeID, importID, req.AccountID, l.LineNo, l.line.BookedOn, l.Amount, l.Currency, finNullable(&l.Counterparty),
			finNullable(&l.Description), l.BalanceAfter, l.fingerprint, l.MatchEntryID != nil).Scan(&lineID); err != nil {
			if strings.Contains(err.Error(), "fin_bank_lines_fingerprint_uq") {
				s.writeError(w, r, http.StatusConflict, "fin_import_conflict", "These lines were just imported by someone else", nil)
				return
			}
			s.finFail(w, r, err)
			return
		}
		var entryID uuid.UUID
		if l.MatchEntryID != nil {
			entryID = *l.MatchEntryID
			if _, err := tx.Exec(ctx, `update public.fin_entries set bank_line_id = $2 where id = $1`, entryID, lineID); err != nil {
				s.finFail(w, r, err)
				return
			}
			matched++
		} else {
			entryID, err = finCreateBankEntry(ctx, tx, v, req.AccountID, l, lineID)
			if err != nil {
				s.finFail(w, r, err)
				return
			}
			imported++
		}
		if _, err := tx.Exec(ctx, `update public.fin_bank_lines set entry_id = $2 where id = $1`, lineID, entryID); err != nil {
			s.finFail(w, r, err)
			return
		}
	}
	if _, err := tx.Exec(ctx, `update public.fin_bank_imports set lines_imported = $2, lines_matched = $3, lines_duplicate = $4 where id = $1`,
		importID, imported, matched, dups); err != nil {
		s.finFail(w, r, err)
		return
	}
	items, err := finQueryJSONList(ctx, tx, `select `+finImportJSON+finImportFrom+` where i.id = $1`, importID)
	if err != nil || len(items) != 1 {
		s.finFail(w, r, err)
		return
	}
	s.finCommit(w, r, tx, v, "fin.import.commit", key, http.StatusCreated, map[string]any{
		"import": items[0], "imported": imported, "matched": matched, "duplicates": dups,
	})
}

// finCreateBankEntry: negative line → expense from the account, positive → income to it; both wait
// in the Categorise queue (status needs_category).
func finCreateBankEntry(ctx context.Context, q finQuerier, v finViewer, accountID uuid.UUID, l finImportLine, lineID uuid.UUID) (uuid.UUID, error) {
	req := finEntryRequest{Currency: "PLN", Amount: l.Amount}
	rate := 1.0
	if l.Currency == "EUR" {
		req.Currency, rate = "EUR", v.EURRate
	}
	acc := accountID
	if l.Amount < 0 {
		req.Type, req.Amount, req.FromAccountID = "expense", -l.Amount, &acc
	} else {
		req.Type, req.ToAccountID = "income", &acc
	}
	comment := strings.TrimSpace(strings.TrimSpace(l.Counterparty) + " — " + strings.TrimSpace(l.Description))
	comment = strings.Trim(comment, " —")
	if r := []rune(comment); len(r) > 1000 {
		comment = string(r[:1000])
	}
	vals := finEntryValues{OccurredOn: l.line.BookedOn, Rate: rate}
	if comment != "" {
		vals.Comment = &comment
	}
	ref := "Erste " + l.BookedOn + " line " + l.LineID
	id, err := finInsertEntry(ctx, q, v.OfficeID, v.Actor.ID, req, vals, "bank", &ref, "needs_category", &lineID)
	if err != nil {
		return uuid.Nil, err
	}
	after, err := finSnapshot(ctx, q, id)
	if err != nil {
		return uuid.Nil, err
	}
	return id, finWriteHistory(ctx, q, id, v.Actor.ID, "create", nil, after)
}

func (s *Server) handleFinListImports(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	items, err := finQueryJSONList(r.Context(), s.pool, `select `+finImportJSON+finImportFrom+`
		where i.office_id = $1 order by i.imported_at desc limit 100`, v.OfficeID)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// POST /v1/finance/imports/{importId}/undo: only the newest import that is not undone; entries it
// created are soft-deleted (history kept), matched entries are unlinked, fingerprints are freed.
func (s *Server) handleFinUndoImport(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, true)
	if !ok {
		return
	}
	id, ok := finUUIDParam(r, "importId")
	if !ok {
		s.finNotFound(w, r)
		return
	}
	tx, key, ok := s.finBegin(w, r, v, "fin.import.undo", nil)
	if !ok {
		return
	}
	defer tx.Rollback(r.Context())
	ctx := r.Context()
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtext('fin_import:' || $1::text))`, v.OfficeID); err != nil {
		s.finFail(w, r, err)
		return
	}
	var latest *uuid.UUID
	if err := tx.QueryRow(ctx, `select id from public.fin_bank_imports where office_id = $1 and undone_at is null
		order by imported_at desc limit 1`, v.OfficeID).Scan(&latest); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.finFail(w, r, err)
		return
	}
	var exists bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from public.fin_bank_imports where id = $1 and office_id = $2)`, id, v.OfficeID).Scan(&exists); err != nil {
		s.finFail(w, r, err)
		return
	}
	if !exists {
		s.finNotFound(w, r)
		return
	}
	if latest == nil || *latest != id {
		s.writeError(w, r, http.StatusConflict, "fin_import_not_latest", "Only the last import can be undone", nil)
		return
	}
	rows, err := tx.Query(ctx, `
		select e.id, e.occurred_on from public.fin_entries e join public.fin_bank_lines l on l.id = e.bank_line_id
		where l.import_id = $1 and e.source = 'bank' and e.deleted_at is null`, id)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	type created struct {
		id  uuid.UUID
		day time.Time
	}
	toDelete := []created{}
	for rows.Next() {
		var c created
		if err := rows.Scan(&c.id, &c.day); err != nil {
			rows.Close()
			s.finFail(w, r, err)
			return
		}
		toDelete = append(toDelete, c)
	}
	rows.Close()
	if !v.isOwner() {
		for _, c := range toDelete {
			closed, err := finIsMonthClosed(ctx, tx, v.OfficeID, c.day)
			if err != nil {
				s.finFail(w, r, err)
				return
			}
			if closed {
				s.finMonthClosed(w, r)
				return
			}
		}
	}
	for _, c := range toDelete {
		if err := finSoftDelete(ctx, tx, c.id, v.Actor.ID); err != nil {
			s.finFail(w, r, err)
			return
		}
	}
	if _, err := tx.Exec(ctx, `
		update public.fin_entries e set bank_line_id = null from public.fin_bank_lines l
		where l.id = e.bank_line_id and l.import_id = $1 and e.source <> 'bank'`, id); err != nil {
		s.finFail(w, r, err)
		return
	}
	if _, err := tx.Exec(ctx, `update public.fin_bank_lines set undone_at = now() where import_id = $1`, id); err != nil {
		s.finFail(w, r, err)
		return
	}
	if _, err := tx.Exec(ctx, `update public.fin_bank_imports set undone_at = now(), undone_by = $2 where id = $1`, id, v.Actor.ID); err != nil {
		s.finFail(w, r, err)
		return
	}
	items, err := finQueryJSONList(ctx, tx, `select `+finImportJSON+finImportFrom+` where i.id = $1`, id)
	if err != nil || len(items) != 1 {
		s.finFail(w, r, err)
		return
	}
	s.finCommit(w, r, tx, v, "fin.import.undo", key, http.StatusOK, map[string]any{"import": items[0], "deletedEntries": len(toDelete)})
}
