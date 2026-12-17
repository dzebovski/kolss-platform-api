package crmapi

// Finance portal — Overview (balances, last updated, this month, owners, attention, recent) and
// lookups for the forms. Brief FB0 §4; board Main.

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type finOverviewBalance struct {
	AccountID        uuid.UUID  `json:"accountId"`
	Code             *string    `json:"code"`
	Kind             string     `json:"kind"`
	Name             string     `json:"name"`
	BalancePln       float64    `json:"balancePln"`
	Subtitle         string     `json:"subtitle"`
	LastEntryAt      *time.Time `json:"lastEntryAt"`
	CountedAt        *time.Time `json:"countedAt,omitempty"`
	ImportedAt       *time.Time `json:"importedAt,omitempty"`
	StatementBalance *float64   `json:"statementBalance,omitempty"`
	StatementDate    *string    `json:"statementDate,omitempty"`
	MismatchPln      *float64   `json:"mismatchPln,omitempty"`
}

type finOwnerTotals struct {
	From        *string            `json:"from,omitempty"`
	To          *string            `json:"to,omitempty"`
	Nick        float64            `json:"nick"`
	Banaszek    float64            `json:"banaszek"`
	NickEur     float64            `json:"nickEur"`
	BanaszekEur float64            `json:"banaszekEur"`
	ByPerson    []finOwnerPerson   `json:"byPerson"`
	Months      []finOwnerMonth    `json:"months,omitempty"`
	ByKind      map[string]float64 `json:"byKind,omitempty"`
}

type finOwnerPerson struct {
	PersonID *uuid.UUID `json:"personId"`
	Name     *string    `json:"name"`
	Owner    string     `json:"owner"` // nick | banaszek
	Pln      float64    `json:"pln"`
	Eur      float64    `json:"eur"`
}

type finOwnerMonth struct {
	Month       string  `json:"month"`
	Nick        float64 `json:"nick"`
	Banaszek    float64 `json:"banaszek"`
	NickEur     float64 `json:"nickEur"`
	BanaszekEur float64 `json:"banaszekEur"`
}

func finOwnerKey(code *string) string {
	if code != nil && *code == "owner_nick" {
		return "nick"
	}
	if code != nil && *code == "owner_banaszek" {
		return "banaszek"
	}
	return ""
}

// finOwners sums direct contributions + owner-pocket expenses (fin_owner_contributions).
func finOwners(ctx context.Context, q finQuerier, officeID uuid.UUID, from, to time.Time, withMonths bool) (finOwnerTotals, error) {
	out := finOwnerTotals{ByPerson: []finOwnerPerson{}, ByKind: map[string]float64{}}
	rows, err := q.Query(ctx, `
		select account_code, person_id, person_name, to_char(month, 'YYYY-MM'), kind, amount_pln::float8, amount_eur::float8
		from public.fin_owner_contributions($1, $2, $3)`, officeID, from, to)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	people := map[string]*finOwnerPerson{}
	months := map[string]*finOwnerMonth{}
	for rows.Next() {
		var code, personName *string
		var personID *uuid.UUID
		var month, kind string
		var pln, eur float64
		if err := rows.Scan(&code, &personID, &personName, &month, &kind, &pln, &eur); err != nil {
			return out, err
		}
		owner := finOwnerKey(code)
		if owner == "" {
			continue
		}
		m := months[month]
		if m == nil {
			m = &finOwnerMonth{Month: month}
			months[month] = m
		}
		if owner == "nick" {
			out.Nick += pln
			out.NickEur += eur
			m.Nick += pln
			m.NickEur += eur
		} else {
			out.Banaszek += pln
			out.BanaszekEur += eur
			m.Banaszek += pln
			m.BanaszekEur += eur
		}
		out.ByKind[owner+"_"+kind] = finRound2(out.ByKind[owner+"_"+kind] + pln)
		key := owner + "|"
		if personID != nil {
			key += personID.String()
		}
		p := people[key]
		if p == nil {
			p = &finOwnerPerson{PersonID: personID, Name: personName, Owner: owner}
			people[key] = p
		}
		p.Pln += pln
		p.Eur += eur
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	for _, p := range people {
		p.Pln, p.Eur = finRound2(p.Pln), finRound2(p.Eur)
		out.ByPerson = append(out.ByPerson, *p)
	}
	sort.Slice(out.ByPerson, func(i, j int) bool {
		if out.ByPerson[i].Owner != out.ByPerson[j].Owner {
			return out.ByPerson[i].Owner > out.ByPerson[j].Owner // nick first
		}
		return out.ByPerson[i].Pln > out.ByPerson[j].Pln
	})
	if withMonths {
		out.Months = []finOwnerMonth{}
		for _, m := range months {
			m.Nick, m.Banaszek = finRound2(m.Nick), finRound2(m.Banaszek)
			m.NickEur, m.BanaszekEur = finRound2(m.NickEur), finRound2(m.BanaszekEur)
			out.Months = append(out.Months, *m)
		}
		sort.Slice(out.Months, func(i, j int) bool { return out.Months[i].Month < out.Months[j].Month })
	}
	out.Nick, out.Banaszek = finRound2(out.Nick), finRound2(out.Banaszek)
	out.NickEur, out.BanaszekEur = finRound2(out.NickEur), finRound2(out.BanaszekEur)
	f, t := from.Format("2006-01-02"), to.Format("2006-01-02")
	out.From, out.To = &f, &t
	return out, nil
}

func finLeader(t finOwnerTotals) *string {
	var leader string
	switch {
	case t.Nick > t.Banaszek:
		leader = "nick"
	case t.Banaszek > t.Nick:
		leader = "banaszek"
	default:
		return nil
	}
	return &leader
}

// finStatementInfo is the newest not-undone import of an account.
type finStatementInfo struct {
	Balance    *float64
	Date       *time.Time
	ImportedAt time.Time
}

func finLatestStatement(ctx context.Context, q finQuerier, accountID uuid.UUID) (*finStatementInfo, error) {
	var info finStatementInfo
	err := q.QueryRow(ctx, `
		select statement_balance::float8, statement_date, imported_at from public.fin_bank_imports
		where account_id = $1 and undone_at is null order by imported_at desc limit 1`, accountID).Scan(&info.Balance, &info.Date, &info.ImportedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &info, err
}

func (s *Server) handleFinOverview(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	ctx := r.Context()
	today := v.today()
	monthStart := finMonthStart(today)
	monthEnd := monthStart.AddDate(0, 1, -1)

	rows, err := s.pool.Query(ctx, `
		select b.account_id, b.code, b.kind, b.name, b.is_active, b.balance_pln::float8,
		       (select max(e.created_at) from public.fin_entries e
		         where e.deleted_at is null and (e.from_account_id = b.account_id or e.to_account_id = b.account_id)),
		       (select max(cc.counted_at) from public.fin_cash_counts cc where cc.account_id = b.account_id)
		from public.fin_balances($1, $2) b
		where b.kind in ('bank', 'cash', 'credit', 'legacy')`, v.OfficeID, today)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	balances := []finOverviewBalance{}
	for rows.Next() {
		var b finOverviewBalance
		var active bool
		if err := rows.Scan(&b.AccountID, &b.Code, &b.Kind, &b.Name, &active, &b.BalancePln, &b.LastEntryAt, &b.CountedAt); err != nil {
			rows.Close()
			s.finFail(w, r, err)
			return
		}
		if b.Kind == "legacy" && b.BalancePln == 0 {
			continue
		}
		if !active && b.Kind != "legacy" {
			continue
		}
		balances = append(balances, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.finFail(w, r, err)
		return
	}
	total := 0.0
	mismatch := false
	for i := range balances {
		b := &balances[i]
		if b.Kind != "legacy" {
			total += b.BalancePln
		}
		switch b.Kind {
		case "bank":
			info, err := finLatestStatement(ctx, s.pool, b.AccountID)
			if err != nil {
				s.finFail(w, r, err)
				return
			}
			if info != nil {
				b.ImportedAt = &info.ImportedAt
				b.Subtitle = "imported " + info.ImportedAt.In(v.Loc).Format("2 Jan 15:04")
				if info.Balance != nil && info.Date != nil {
					d := info.Date.Format("2006-01-02")
					b.StatementBalance, b.StatementDate = info.Balance, &d
					b.Subtitle = "statement " + info.Date.Format("2 Jan 2006") + ", " + b.Subtitle
					var computed float64
					if err := s.pool.QueryRow(ctx, `select balance_pln::float8 from public.fin_balances($1, $2) where account_id = $3`,
						v.OfficeID, *info.Date, b.AccountID).Scan(&computed); err != nil {
						s.finFail(w, r, err)
						return
					}
					if diff := finRound2(computed - *info.Balance); diff != 0 {
						b.MismatchPln = &diff
						mismatch = true
					}
				}
			} else if b.LastEntryAt != nil {
				b.Subtitle = "last entry " + b.LastEntryAt.In(v.Loc).Format("2 Jan 15:04")
			}
		case "cash":
			if b.LastEntryAt != nil {
				b.Subtitle = "last entry " + b.LastEntryAt.In(v.Loc).Format("2 Jan 15:04")
			}
			if b.CountedAt != nil {
				if b.Subtitle != "" {
					b.Subtitle += " · "
				}
				b.Subtitle += "counted " + b.CountedAt.In(v.Loc).Format("2 Jan")
			}
		case "credit":
			b.Subtitle = "used"
		case "legacy":
			b.Subtitle = "to verify"
		}
	}

	type lastUpdated struct {
		At     *time.Time `json:"at"`
		ByName *string    `json:"byName"`
	}
	var last lastUpdated
	if err := s.pool.QueryRow(ctx, `
		select at, name from (
		  select greatest(e.created_at, e.updated_at) as at, p.display_name as name
		  from public.fin_entries e left join public.profiles p on p.id = coalesce(e.updated_by, e.created_by)
		  where e.office_id = $1
		  union all
		  select i.imported_at, p.display_name from public.fin_bank_imports i left join public.profiles p on p.id = i.imported_by
		  where i.office_id = $1
		) x order by at desc nulls last limit 1`, v.OfficeID).Scan(&last.At, &last.ByName); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.finFail(w, r, err)
		return
	}

	type topCategory struct {
		CategoryID *uuid.UUID `json:"categoryId"`
		Code       *string    `json:"code"`
		Name       *string    `json:"name"`
		NameUk     *string    `json:"nameUk"`
		NamePl     *string    `json:"namePl"`
		OutPln     float64    `json:"outPln"`
	}
	type monthJSON struct {
		Month         string        `json:"month"`
		InPln         float64       `json:"inPln"`
		OutPln        float64       `json:"outPln"`
		NetPln        float64       `json:"netPln"`
		TopCategories []topCategory `json:"topCategories"`
	}
	month := monthJSON{Month: monthStart.Format("2006-01"), TopCategories: []topCategory{}}
	if err := s.pool.QueryRow(ctx, `
		select coalesce(sum(amount_pln) filter (where type in ('income', 'contribution')), 0)::float8,
		       coalesce(sum(amount_pln) filter (where type = 'expense'), 0)::float8
		from public.fin_entries where office_id = $1 and deleted_at is null and occurred_on between $2 and $3`,
		v.OfficeID, monthStart, monthEnd).Scan(&month.InPln, &month.OutPln); err != nil {
		s.finFail(w, r, err)
		return
	}
	month.NetPln = finRound2(month.InPln - month.OutPln)
	catRows, err := s.pool.Query(ctx, `
		select e.category_id, c.code, c.name_en, c.name_uk, c.name_pl, sum(e.amount_pln)::float8
		from public.fin_entries e left join public.fin_categories c on c.id = e.category_id
		where e.office_id = $1 and e.deleted_at is null and e.type = 'expense' and e.occurred_on between $2 and $3
		group by e.category_id, c.code, c.name_en, c.name_uk, c.name_pl
		order by 6 desc limit 5`, v.OfficeID, monthStart, monthEnd)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	for catRows.Next() {
		var c topCategory
		if err := catRows.Scan(&c.CategoryID, &c.Code, &c.Name, &c.NameUk, &c.NamePl, &c.OutPln); err != nil {
			catRows.Close()
			s.finFail(w, r, err)
			return
		}
		month.TopCategories = append(month.TopCategories, c)
	}
	catRows.Close()

	from, to := monthStart, monthEnd
	if raw := r.URL.Query().Get("from"); raw != "" {
		if d, ok := finParseDate(raw); ok {
			from = d
		}
	}
	if raw := r.URL.Query().Get("to"); raw != "" {
		if d, ok := finParseDate(raw); ok {
			to = d
		}
	}
	period, err := finOwners(ctx, s.pool, v.OfficeID, from, to, false)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	allTime, err := finOwners(ctx, s.pool, v.OfficeID, time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), today.AddDate(10, 0, 0), false)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	period.ByKind, allTime.ByKind = nil, nil

	var needsCategory, toVerify int
	if err := s.pool.QueryRow(ctx, `
		select count(*) filter (where status = 'needs_category'), count(*) filter (where status = 'to_verify')
		from public.fin_entries where office_id = $1 and deleted_at is null`, v.OfficeID).Scan(&needsCategory, &toVerify); err != nil {
		s.finFail(w, r, err)
		return
	}
	recent, err := finQueryJSONList(ctx, s.pool, `select `+finEntryJSON+finEntryFrom+`
		where e.office_id = $1 and e.deleted_at is null order by e.occurred_on desc, e.created_at desc limit 10`, v.OfficeID)
	if err != nil {
		s.finFail(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"balances":          balances,
		"totalAvailablePln": finRound2(total),
		"lastUpdated":       last,
		"month":             month,
		"owners":            map[string]any{"period": period, "allTime": allTime, "leader": finLeader(allTime)},
		"attention":         map[string]any{"needsCategory": needsCategory, "toVerify": toVerify, "mismatch": mismatch},
		"recent":            recent,
		"today":             today.Format("2006-01-02"),
	})
}

// ---- lookups -----------------------------------------------------------------------------------

const finCategoryJSON = `jsonb_build_object('id', c.id, 'code', c.code, 'kind', c.kind, 'icon', c.icon, 'nameUk', c.name_uk,
	'namePl', c.name_pl, 'nameEn', c.name_en, 'sort', c.sort, 'isActive', c.is_active)`

const finPersonJSON = `jsonb_build_object('id', p.id, 'kind', p.kind, 'name', p.name, 'jobTitle', p.job_title,
	'ownerAccountId', p.owner_account_id, 'monthlyRate', p.monthly_rate, 'taxAmount', p.tax_amount, 'taxPercent', p.tax_percent,
	'paysAs', p.pays_as, 'isActive', p.is_active)`

const finAccountJSON = `jsonb_build_object('id', a.id, 'code', a.code, 'kind', a.kind, 'name', a.name, 'currency', a.currency,
	'isActive', a.is_active, 'sort', a.sort)`

func (s *Server) handleFinLookups(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	ctx := r.Context()
	accounts, err := finQueryJSONList(ctx, s.pool, `select `+finAccountJSON+` from public.fin_accounts a
		where a.office_id = $1 and a.is_active order by a.sort, a.name`, v.OfficeID)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	categories, err := finQueryJSONList(ctx, s.pool, `select `+finCategoryJSON+` from public.fin_categories c
		where c.office_id = $1 and c.is_active order by c.kind, c.sort, c.name_en`, v.OfficeID)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	people, err := finQueryJSONList(ctx, s.pool, `select `+finPersonJSON+` from public.fin_people p
		where p.office_id = $1 and p.is_active order by p.name`, v.OfficeID)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	projects, err := finQueryJSONList(ctx, s.pool, `
		select jsonb_build_object('id', pr.id, 'name', pr.name, 'crmCode', pr.crm_code, 'status', pr.status,
		  'lines', coalesce((select jsonb_agg(jsonb_build_object('id', l.id, 'name', l.name, 'categoryId', l.category_id) order by l.sort, l.name)
		    from public.fin_project_lines l where l.project_id = pr.id), '[]'::jsonb))
		from public.fin_projects pr where pr.office_id = $1 and pr.status = 'active' order by pr.name`, v.OfficeID)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	// Repeat list (mobile): the caller's last 5 distinct entries as templates.
	templates, err := finQueryJSONList(ctx, s.pool, `
		select jsonb_build_object('type', t.type, 'fromAccountId', t.from_account_id, 'toAccountId', t.to_account_id,
		  'categoryId', t.category_id, 'personId', t.person_id, 'projectId', t.project_id, 'amount', t.amount,
		  'currency', t.currency, 'lastUsedOn', t.occurred_on)
		from (
		  select distinct on (e.type, e.from_account_id, e.to_account_id, e.category_id, e.person_id, e.amount)
		         e.type, e.from_account_id, e.to_account_id, e.category_id, e.person_id, e.project_id, e.amount, e.currency,
		         e.occurred_on, e.created_at
		  from public.fin_entries e
		  where e.office_id = $1 and e.created_by = $2 and e.deleted_at is null and e.source = 'manual' and e.type <> 'adjustment'
		  order by e.type, e.from_account_id, e.to_account_id, e.category_id, e.person_id, e.amount, e.created_at desc
		) t order by t.created_at desc limit 5`, v.OfficeID, v.Actor.ID)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	closed, err := finClosedMonths(ctx, s.pool, v.OfficeID)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts":     accounts,
		"categories":   categories,
		"people":       people,
		"projects":     projects,
		"templates":    templates,
		"eurRate":      v.EURRate,
		"role":         v.Role,
		"closedMonths": closed,
		"today":        v.today().Format("2006-01-02"),
		"officeId":     v.OfficeID,
	})
}
