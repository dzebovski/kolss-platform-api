package crmapi

// Finance portal — admin (F8): categories, people, month close / reopen, count cash, settings.
// Reads: any finance role. Writes: manager + owner.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// finPatch is a decoded JSON object that remembers which keys were sent (null = clear).
type finPatch map[string]json.RawMessage

func (p finPatch) has(k string) bool { _, ok := p[k]; return ok }

func (p finPatch) str(k string) (*string, error) {
	raw, ok := p[k]
	if !ok || string(raw) == "null" {
		return nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

func (p finPatch) num(k string) (*float64, error) {
	raw, ok := p[k]
	if !ok || string(raw) == "null" {
		return nil, nil
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
	return &f, nil
}

func (p finPatch) boolean(k string) (*bool, error) {
	raw, ok := p[k]
	if !ok || string(raw) == "null" {
		return nil, nil
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, err
	}
	return &b, nil
}

func finReadPatch(w http.ResponseWriter, r *http.Request, allowed ...string) (finPatch, []byte, map[string]string) {
	body, err := finReadJSON(w, r, 16*1024, nil)
	var p finPatch
	if err == nil {
		err = json.Unmarshal(body, &p)
	}
	if err != nil || p == nil {
		return nil, nil, map[string]string{"body": "Invalid JSON"}
	}
	ok := map[string]bool{}
	for _, k := range allowed {
		ok[k] = true
	}
	for k := range p {
		if !ok[k] {
			return nil, nil, map[string]string{k: "Unknown field"}
		}
	}
	return p, body, nil
}

var finCodeRe = regexp.MustCompile(`^[a-z0-9_]{1,40}$`)

func finSlug(s string) string {
	var b strings.Builder
	for _, r := range ersteFold(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "_") {
				b.WriteRune('_')
			}
		}
	}
	out := strings.Trim(b.String(), "_")
	if len(out) > 40 {
		out = out[:40]
	}
	return out
}

func finText(p finPatch, k string, max int, required bool, fields map[string]string) *string {
	s, err := p.str(k)
	if err != nil {
		fields[k] = "Must be text"
		return nil
	}
	if s != nil {
		t := strings.TrimSpace(*s)
		if t == "" {
			s = nil
		} else {
			s = &t
		}
	}
	if s == nil && required {
		fields[k] = "Required"
	}
	if s != nil && len([]rune(*s)) > max {
		fields[k] = "Too long"
	}
	return s
}

// ---- categories --------------------------------------------------------------------------------

func (s *Server) handleFinListCategories(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	items, err := finQueryJSONList(r.Context(), s.pool, `
		select `+finCategoryJSON+` || jsonb_build_object('entriesCount',
		  (select count(*) from public.fin_entries e where e.category_id = c.id and e.deleted_at is null))
		from public.fin_categories c where c.office_id = $1 order by c.kind, c.sort, c.name_en`, v.OfficeID)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

var finCategoryFields = []string{"code", "nameUk", "namePl", "nameEn", "icon", "kind", "sort", "isActive"}

func (s *Server) handleFinCreateCategory(w http.ResponseWriter, r *http.Request) {
	s.finWriteCategory(w, r, true)
}

func (s *Server) handleFinUpdateCategory(w http.ResponseWriter, r *http.Request) {
	s.finWriteCategory(w, r, false)
}

func (s *Server) finWriteCategory(w http.ResponseWriter, r *http.Request, create bool) {
	v, ok := s.finRequire(w, r, true)
	if !ok {
		return
	}
	var id uuid.UUID
	if !create {
		if id, ok = finUUIDParam(r, "categoryId"); !ok {
			s.finNotFound(w, r)
			return
		}
	}
	p, body, fields := finReadPatch(w, r, finCategoryFields...)
	if fields != nil {
		s.finInvalid(w, r, fields)
		return
	}
	fields = map[string]string{}
	nameEn := finText(p, "nameEn", 80, create, fields)
	nameUk := finText(p, "nameUk", 80, false, fields)
	namePl := finText(p, "namePl", 80, false, fields)
	icon := finText(p, "icon", 40, false, fields)
	code := finText(p, "code", 40, false, fields)
	kind := finText(p, "kind", 20, false, fields)
	sort, err1 := p.num("sort")
	active, err2 := p.boolean("isActive")
	if err1 != nil {
		fields["sort"] = "Must be a number"
	}
	if err2 != nil {
		fields["isActive"] = "Must be true or false"
	}
	if !create && (p.has("code") || p.has("kind")) {
		fields["code"] = "Code and kind cannot change"
	}
	if create {
		if code == nil && nameEn != nil {
			c := finSlug(*nameEn)
			code = &c
		}
		if code == nil || !finCodeRe.MatchString(*code) {
			fields["code"] = "Lowercase letters, digits, underscore"
		}
		if kind == nil {
			k := "expense"
			kind = &k
		}
		if *kind != "expense" && *kind != "income" {
			fields["kind"] = "expense or income"
		}
		if nameUk == nil {
			nameUk = nameEn
		}
		if namePl == nil {
			namePl = nameEn
		}
	} else {
		for _, k := range []string{"nameEn", "nameUk", "namePl"} {
			if p.has(k) {
				if s, _ := p.str(k); s == nil || strings.TrimSpace(*s) == "" {
					fields[k] = "Required"
				}
			}
		}
	}
	if len(fields) > 0 {
		s.finInvalid(w, r, fields)
		return
	}
	op := "fin.category.update"
	if create {
		op = "fin.category.create"
	}
	tx, key, ok := s.finBegin(w, r, v, op, body)
	if !ok {
		return
	}
	defer tx.Rollback(r.Context())
	ctx := r.Context()
	var sortVal *int
	if sort != nil {
		n := int(*sort)
		sortVal = &n
	}
	if create {
		err := tx.QueryRow(ctx, `
			insert into public.fin_categories (office_id, code, name_en, name_uk, name_pl, icon, kind, sort, is_active)
			values ($1, $2, $3, $4, $5, $6, $7, coalesce($8, (select coalesce(max(sort), 0) + 1 from public.fin_categories where office_id = $1 and kind = $7)),
			  coalesce($9, true))
			returning id`, v.OfficeID, *code, *nameEn, *nameUk, *namePl, icon, *kind, sortVal, active).Scan(&id)
		if err != nil {
			if strings.Contains(err.Error(), "fin_categories_office_id_code_key") {
				s.finInvalid(w, r, map[string]string{"code": "Already exists"})
				return
			}
			s.finFail(w, r, err)
			return
		}
	} else {
		tag, err := tx.Exec(ctx, `
			update public.fin_categories set name_en = coalesce($3, name_en), name_uk = coalesce($4, name_uk), name_pl = coalesce($5, name_pl),
			  icon = case when $6::boolean then $7 else icon end, sort = coalesce($8, sort), is_active = coalesce($9, is_active), updated_at = now()
			where id = $1 and office_id = $2`, id, v.OfficeID, nameEn, nameUk, namePl, p.has("icon"), icon, sortVal, active)
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		if tag.RowsAffected() == 0 {
			s.finNotFound(w, r)
			return
		}
	}
	item, err := finQueryJSONList(ctx, tx, `select `+finCategoryJSON+` from public.fin_categories c where c.id = $1`, id)
	if err != nil || len(item) != 1 {
		s.finFail(w, r, err)
		return
	}
	status := http.StatusOK
	if create {
		status = http.StatusCreated
	}
	s.finCommit(w, r, tx, v, op, key, status, item[0])
}

// ---- people ------------------------------------------------------------------------------------

func (s *Server) handleFinListPeople(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	items, err := finQueryJSONList(r.Context(), s.pool, `
		select `+finPersonJSON+` || jsonb_build_object('entriesCount',
		  (select count(*) from public.fin_entries e where e.person_id = p.id and e.deleted_at is null))
		from public.fin_people p where p.office_id = $1 order by p.is_active desc, p.name`, v.OfficeID)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

var finPersonFields = []string{"name", "kind", "jobTitle", "ownerAccountId", "monthlyRate", "taxAmount", "taxPercent", "paysAs", "isActive"}

var finPersonKinds = map[string]bool{"employee": true, "contractor": true, "owner_person": true, "client": true, "company": true}

func (s *Server) handleFinCreatePerson(w http.ResponseWriter, r *http.Request) {
	s.finWritePerson(w, r, true)
}

func (s *Server) handleFinUpdatePerson(w http.ResponseWriter, r *http.Request) {
	s.finWritePerson(w, r, false)
}

func (s *Server) finWritePerson(w http.ResponseWriter, r *http.Request, create bool) {
	v, ok := s.finRequire(w, r, true)
	if !ok {
		return
	}
	var id uuid.UUID
	if !create {
		if id, ok = finUUIDParam(r, "personId"); !ok {
			s.finNotFound(w, r)
			return
		}
	}
	p, body, fields := finReadPatch(w, r, finPersonFields...)
	if fields != nil {
		s.finInvalid(w, r, fields)
		return
	}
	fields = map[string]string{}
	name := finText(p, "name", 120, create, fields)
	kind := finText(p, "kind", 20, create, fields)
	jobTitle := finText(p, "jobTitle", 120, false, fields)
	paysAs := finText(p, "paysAs", 20, false, fields)
	if !create && p.has("name") && name == nil {
		fields["name"] = "Required"
	}
	if kind != nil && !finPersonKinds[*kind] {
		fields["kind"] = "employee, contractor, owner_person, client or company"
	}
	if paysAs != nil && *paysAs != "salary" && *paysAs != "contractor" {
		fields["paysAs"] = "salary or contractor"
	}
	money := func(k string, max float64) *float64 {
		n, err := p.num(k)
		if err != nil || (n != nil && (*n < 0 || *n > max || !finHasAtMostDecimals(*n, 2))) {
			fields[k] = "0 or more, at most 2 decimals"
			return nil
		}
		return n
	}
	rate := money("monthlyRate", 1e9)
	taxAmount := money("taxAmount", 1e9)
	taxPercent := money("taxPercent", 100)
	if taxAmount != nil && taxPercent != nil {
		fields["taxPercent"] = "Use either an amount or a percent"
	}
	active, err := p.boolean("isActive")
	if err != nil {
		fields["isActive"] = "Must be true or false"
	}
	var ownerAccount *uuid.UUID
	if raw, ok := p["ownerAccountId"]; ok && string(raw) != "null" {
		var oid uuid.UUID
		if json.Unmarshal(raw, &oid) != nil {
			fields["ownerAccountId"] = "Invalid id"
		} else {
			ownerAccount = &oid
		}
	}
	if len(fields) > 0 {
		s.finInvalid(w, r, fields)
		return
	}
	op := "fin.person.update"
	if create {
		op = "fin.person.create"
	}
	tx, key, ok := s.finBegin(w, r, v, op, body)
	if !ok {
		return
	}
	defer tx.Rollback(r.Context())
	ctx := r.Context()
	// Resulting kind / owner account must agree (owner people belong to an owner account).
	effKind, effOwner := kind, ownerAccount
	if !create {
		var curKind string
		var curOwner *uuid.UUID
		err := tx.QueryRow(ctx, `select kind, owner_account_id from public.fin_people where id = $1 and office_id = $2 for update`, id, v.OfficeID).Scan(&curKind, &curOwner)
		if errors.Is(err, pgx.ErrNoRows) {
			s.finNotFound(w, r)
			return
		}
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		if effKind == nil {
			effKind = &curKind
		}
		if !p.has("ownerAccountId") {
			effOwner = curOwner
		}
	}
	if *effKind == "owner_person" {
		var accKind string
		if effOwner == nil || tx.QueryRow(ctx, `select kind from public.fin_accounts where id = $1 and office_id = $2`, *effOwner, v.OfficeID).Scan(&accKind) != nil || accKind != "owner" {
			s.finInvalid(w, r, map[string]string{"ownerAccountId": "Choose the owner account (Owner Nick / Owner Banaszek)"})
			return
		}
	} else {
		effOwner = nil
	}
	if create {
		err := tx.QueryRow(ctx, `
			insert into public.fin_people (office_id, kind, name, job_title, owner_account_id, monthly_rate, tax_amount, tax_percent, pays_as, is_active)
			values ($1, $2, $3, $4, $5, $6::numeric, $7::numeric, $8::numeric, $9, coalesce($10, true)) returning id`,
			v.OfficeID, *effKind, *name, jobTitle, effOwner, rate, taxAmount, taxPercent, paysAs, active).Scan(&id)
		if err != nil {
			s.finFail(w, r, err)
			return
		}
	} else {
		_, err := tx.Exec(ctx, `
			update public.fin_people set
			  name = coalesce($3, name), kind = $4, owner_account_id = $5,
			  job_title = case when $6::boolean then $7 else job_title end,
			  monthly_rate = case when $8::boolean then $9::numeric else monthly_rate end,
			  tax_amount = case when $10::boolean then $11::numeric when $12::boolean and $13::numeric is not null then null else tax_amount end,
			  tax_percent = case when $12::boolean then $13::numeric when $10::boolean and $11::numeric is not null then null else tax_percent end,
			  pays_as = case when $14::boolean then $15 else pays_as end,
			  is_active = coalesce($16, is_active), updated_at = now()
			where id = $1 and office_id = $2`, id, v.OfficeID, name, *effKind, effOwner,
			p.has("jobTitle"), jobTitle, p.has("monthlyRate"), rate, p.has("taxAmount"), taxAmount, p.has("taxPercent"), taxPercent,
			p.has("paysAs"), paysAs, active)
		if err != nil {
			if strings.Contains(err.Error(), "fin_people_tax_one") {
				s.finInvalid(w, r, map[string]string{"taxPercent": "Use either an amount or a percent"})
				return
			}
			s.finFail(w, r, err)
			return
		}
	}
	item, err := finQueryJSONList(ctx, tx, `select `+finPersonJSON+` from public.fin_people p where p.id = $1`, id)
	if err != nil || len(item) != 1 {
		s.finFail(w, r, err)
		return
	}
	status := http.StatusOK
	if create {
		status = http.StatusCreated
	}
	s.finCommit(w, r, tx, v, op, key, status, item[0])
}

// ---- month close -------------------------------------------------------------------------------

type finMonthState struct {
	Month         string         `json:"month"`
	IsClosed      bool           `json:"isClosed"`
	ClosedAt      *time.Time     `json:"closedAt"`
	ClosedBy      *finPersonName `json:"closedBy"`
	ReopenedAt    *time.Time     `json:"reopenedAt"`
	ReopenedBy    *finPersonName `json:"reopenedBy"`
	Entries       int            `json:"entries"`
	ToVerify      int            `json:"toVerify"`
	NeedsCategory int            `json:"needsCategory"`
	MismatchPln   *float64       `json:"mismatchPln"`
	CanClose      bool           `json:"canClose"`
}

func finLoadMonth(ctx context.Context, q finQuerier, officeID uuid.UUID, month time.Time) (finMonthState, error) {
	st := finMonthState{Month: month.Format("2006-01")}
	end := month.AddDate(0, 1, -1)
	var closedBy, reopenedBy *uuid.UUID
	var closedName, reopenedName *string
	err := q.QueryRow(ctx, `
		select mc.closed_at, mc.closed_by, cp.display_name, mc.reopened_at, mc.reopened_by, rp.display_name
		from public.fin_month_closes mc left join public.profiles cp on cp.id = mc.closed_by left join public.profiles rp on rp.id = mc.reopened_by
		where mc.office_id = $1 and mc.month = $2`, officeID, month).Scan(&st.ClosedAt, &closedBy, &closedName, &st.ReopenedAt, &reopenedBy, &reopenedName)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return st, err
	}
	if closedBy != nil {
		st.ClosedBy = &finPersonName{ID: *closedBy, Name: closedName}
	}
	if reopenedBy != nil {
		st.ReopenedBy = &finPersonName{ID: *reopenedBy, Name: reopenedName}
	}
	st.IsClosed = st.ClosedAt != nil && st.ReopenedAt == nil
	if err := q.QueryRow(ctx, `
		select count(*), count(*) filter (where status = 'to_verify'), count(*) filter (where status = 'needs_category')
		from public.fin_entries where office_id = $1 and deleted_at is null and occurred_on between $2 and $3`,
		officeID, month, end).Scan(&st.Entries, &st.ToVerify, &st.NeedsCategory); err != nil {
		return st, err
	}
	// Bank mismatch: the newest statement dated in this month vs the computed balance that day.
	var accountID uuid.UUID
	var balance float64
	var date time.Time
	err = q.QueryRow(ctx, `
		select account_id, statement_balance::float8, statement_date from public.fin_bank_imports
		where office_id = $1 and undone_at is null and statement_balance is not null and statement_date between $2 and $3
		order by statement_date desc, imported_at desc limit 1`, officeID, month, end).Scan(&accountID, &balance, &date)
	if err == nil {
		var computed float64
		if err := q.QueryRow(ctx, `select balance_pln::float8 from public.fin_balances($1, $2) where account_id = $3`, officeID, date, accountID).Scan(&computed); err != nil {
			return st, err
		}
		if diff := finRound2(computed - balance); diff != 0 {
			st.MismatchPln = &diff
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return st, err
	}
	st.CanClose = !st.IsClosed && st.ToVerify == 0 && st.NeedsCategory == 0 && st.MismatchPln == nil
	return st, nil
}

func (s *Server) handleFinListMonthCloses(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	ctx := r.Context()
	current := finMonthStart(v.today())
	first := current.AddDate(0, -11, 0)
	var earliest *time.Time
	if err := s.pool.QueryRow(ctx, `select least(
		  (select min(occurred_on) from public.fin_entries where office_id = $1 and deleted_at is null),
		  (select min(month) from public.fin_month_closes where office_id = $1))`, v.OfficeID).Scan(&earliest); err != nil {
		s.finFail(w, r, err)
		return
	}
	if earliest != nil && earliest.Before(first) {
		first = finMonthStart(*earliest)
		if first.Before(current.AddDate(-3, 0, 0)) {
			first = current.AddDate(-3, 0, 0)
		}
	}
	items := []finMonthState{}
	for m := current; !m.Before(first); m = m.AddDate(0, -1, 0) {
		st, err := finLoadMonth(ctx, s.pool, v.OfficeID, m)
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		items = append(items, st)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

type finMonthCloseRequest struct {
	Force bool `json:"force"`
}

func (s *Server) handleFinCloseMonth(w http.ResponseWriter, r *http.Request) {
	s.finCloseOrReopen(w, r, true)
}

func (s *Server) handleFinReopenMonth(w http.ResponseWriter, r *http.Request) {
	s.finCloseOrReopen(w, r, false)
}

func (s *Server) finCloseOrReopen(w http.ResponseWriter, r *http.Request, closeMonth bool) {
	v, ok := s.finRequire(w, r, true)
	if !ok {
		return
	}
	month, ok := finParseMonth(r.PathValue("month"))
	if !ok {
		s.finInvalid(w, r, map[string]string{"month": "YYYY-MM"})
		return
	}
	var req finMonthCloseRequest
	body, err := finReadJSON(w, r, 1024, nil)
	if err == nil && len(strings.TrimSpace(string(body))) > 0 {
		decoder := json.NewDecoder(strings.NewReader(string(body)))
		decoder.DisallowUnknownFields()
		err = decoder.Decode(&req)
	}
	if err != nil {
		s.finInvalid(w, r, map[string]string{"body": "Invalid JSON"})
		return
	}
	op := "fin.month.reopen"
	if closeMonth {
		op = "fin.month.close"
	}
	tx, key, ok := s.finBegin(w, r, v, op, body)
	if !ok {
		return
	}
	defer tx.Rollback(r.Context())
	ctx := r.Context()
	if closeMonth && month.After(finMonthStart(v.today())) {
		s.finInvalid(w, r, map[string]string{"month": "Cannot close a future month"})
		return
	}
	st, err := finLoadMonth(ctx, tx, v.OfficeID, month)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	if closeMonth {
		if st.IsClosed {
			s.writeError(w, r, http.StatusConflict, finErrMonthClosed, "The month is already closed", nil)
			return
		}
		if !st.CanClose && !(req.Force && v.isOwner()) {
			fields := map[string]string{}
			if st.ToVerify > 0 {
				fields["toVerify"] = "Entries to verify remain"
			}
			if st.NeedsCategory > 0 {
				fields["needsCategory"] = "Entries without category remain"
			}
			if st.MismatchPln != nil {
				fields["mismatch"] = "Bank balance differs from the statement"
			}
			s.writeError(w, r, http.StatusConflict, finErrValidation, "The month is not ready to close", fields)
			return
		}
		_, err = tx.Exec(ctx, `
			insert into public.fin_month_closes (office_id, month, closed_by, closed_at) values ($1, $2, $3, now())
			on conflict (office_id, month) do update set closed_by = excluded.closed_by, closed_at = now(), reopened_by = null, reopened_at = null`,
			v.OfficeID, month, v.Actor.ID)
	} else {
		if !st.IsClosed {
			s.finInvalid(w, r, map[string]string{"month": "The month is not closed"})
			return
		}
		_, err = tx.Exec(ctx, `update public.fin_month_closes set reopened_by = $3, reopened_at = now() where office_id = $1 and month = $2`,
			v.OfficeID, month, v.Actor.ID)
	}
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	s.logger.Info("finance month "+map[bool]string{true: "closed", false: "reopened"}[closeMonth],
		"month", month.Format("2006-01"), "actor", v.Actor.ID.String(), "forced", req.Force)
	st, err = finLoadMonth(ctx, tx, v.OfficeID, month)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	s.finCommit(w, r, tx, v, op, key, http.StatusOK, st)
}

// ---- count cash --------------------------------------------------------------------------------

type finCashCountRequest struct {
	CountedPln float64    `json:"countedPln"`
	Reason     *string    `json:"reason"`
	AccountID  *uuid.UUID `json:"accountId"`
}

func (s *Server) handleFinCashCount(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, true)
	if !ok {
		return
	}
	var req finCashCountRequest
	body, err := finReadJSON(w, r, 4*1024, &req)
	if err != nil {
		s.finInvalid(w, r, map[string]string{"body": "Invalid JSON"})
		return
	}
	if req.CountedPln < 0 || req.CountedPln >= 1e11 || !finHasAtMostDecimals(req.CountedPln, 2) {
		s.finInvalid(w, r, map[string]string{"countedPln": "0 or more, at most 2 decimals"})
		return
	}
	tx, key, ok := s.finBegin(w, r, v, "fin.cash.count", body)
	if !ok {
		return
	}
	defer tx.Rollback(r.Context())
	ctx := r.Context()
	var accountID uuid.UUID
	var kind string
	if req.AccountID != nil {
		err = tx.QueryRow(ctx, `select id, kind from public.fin_accounts where id = $1 and office_id = $2 and is_active`, *req.AccountID, v.OfficeID).Scan(&accountID, &kind)
	} else {
		err = tx.QueryRow(ctx, `select id, kind from public.fin_accounts where office_id = $1 and kind = 'cash' and is_active order by sort limit 1`, v.OfficeID).Scan(&accountID, &kind)
	}
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && kind != "cash") {
		s.finInvalid(w, r, map[string]string{"accountId": "Choose the cash account"})
		return
	}
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	today := v.today()
	var computed float64
	if err := tx.QueryRow(ctx, `select balance_pln::float8 from public.fin_balances($1, $2) where account_id = $3`, v.OfficeID, today, accountID).Scan(&computed); err != nil {
		s.finFail(w, r, err)
		return
	}
	counted := finRound2(req.CountedPln)
	diff := finRound2(counted - computed)
	var reason *string
	if req.Reason != nil && strings.TrimSpace(*req.Reason) != "" {
		t := strings.TrimSpace(*req.Reason)
		if len([]rune(t)) > 1000 {
			s.finInvalid(w, r, map[string]string{"reason": "At most 1000 characters"})
			return
		}
		reason = &t
	}
	var entryID *uuid.UUID
	if diff != 0 {
		if reason == nil {
			s.finInvalid(w, r, map[string]string{"reason": "A reason is required when the count differs"})
			return
		}
		if !v.isOwner() {
			if closed, err := finIsMonthClosed(ctx, tx, v.OfficeID, today); err != nil || closed {
				if err != nil {
					s.finFail(w, r, err)
				} else {
					s.finMonthClosed(w, r)
				}
				return
			}
		}
		sign := 1
		amount := diff
		if diff < 0 {
			sign, amount = -1, -diff
		}
		acc := accountID
		id, err := finInsertEntry(ctx, tx, v.OfficeID, v.Actor.ID,
			finEntryRequest{Type: "adjustment", Amount: amount, Currency: "PLN", FromAccountID: &acc, AdjSign: &sign},
			finEntryValues{OccurredOn: today, Rate: 1, Comment: reason}, "manual", nil, "to_verify", nil)
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		after, err := finSnapshot(ctx, tx, id)
		if err == nil {
			err = finWriteHistory(ctx, tx, id, v.Actor.ID, "create", nil, after)
		}
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		entryID = &id
	}
	if _, err := tx.Exec(ctx, `insert into public.fin_cash_counts (office_id, account_id, computed_pln, counted_pln, reason, entry_id, counted_by)
		values ($1, $2, $3::numeric, $4::numeric, $5, $6, $7)`, v.OfficeID, accountID, computed, counted, reason, entryID, v.Actor.ID); err != nil {
		s.finFail(w, r, err)
		return
	}
	var entry any
	if entryID != nil {
		raw, err := finEntryJSONByID(ctx, tx, *entryID)
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		entry = raw
	}
	balances, err := finMoneyBalances(ctx, tx, v)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	s.finCommit(w, r, tx, v, "fin.cash.count", key, http.StatusCreated, map[string]any{
		"accountId": accountID, "computedPln": computed, "countedPln": counted, "differencePln": diff, "entry": entry, "balances": balances,
	})
}

// ---- settings ----------------------------------------------------------------------------------

func (s *Server) handleFinGetSettings(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	var updatedAt time.Time
	if err := s.pool.QueryRow(r.Context(), `select updated_at from public.fin_settings where office_id = $1`, v.OfficeID).Scan(&updatedAt); err != nil {
		s.finFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"officeId": v.OfficeID, "eurRate": v.EURRate, "updatedAt": updatedAt})
}

type finSettingsRequest struct {
	EURRate float64 `json:"eurRate"`
}

func (s *Server) handleFinPutSettings(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, true)
	if !ok {
		return
	}
	var req finSettingsRequest
	body, err := finReadJSON(w, r, 1024, &req)
	if err != nil {
		s.finInvalid(w, r, map[string]string{"body": "Invalid JSON"})
		return
	}
	if req.EURRate <= 0 || req.EURRate > 100 || !finHasAtMostDecimals(req.EURRate, 4) {
		s.finInvalid(w, r, map[string]string{"eurRate": "Between 0 and 100, at most 4 decimals"})
		return
	}
	tx, key, ok := s.finBegin(w, r, v, "fin.settings.put", body)
	if !ok {
		return
	}
	defer tx.Rollback(r.Context())
	var updatedAt time.Time
	if err := tx.QueryRow(r.Context(), `update public.fin_settings set eur_rate = $2::numeric, updated_at = now(), updated_by = $3
		where office_id = $1 returning updated_at`, v.OfficeID, req.EURRate, v.Actor.ID).Scan(&updatedAt); err != nil {
		s.finFail(w, r, err)
		return
	}
	s.finCommit(w, r, tx, v, "fin.settings.put", key, http.StatusOK, map[string]any{"officeId": v.OfficeID, "eurRate": req.EURRate, "updatedAt": updatedAt})
}
