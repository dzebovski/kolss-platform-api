package crmapi

// Finance portal — reports (F6): owners, spending, salaries, projects, cashflow.
// GET /v1/finance/reports/{kind}?from&to[&format=csv]. Defaults: 1 Jan of the current year → today
// (projects: all time). CSV: UTF-8 with BOM, comma separated, dot decimals (like the HR export).

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/google/uuid"
)

type finReportRange struct {
	From, To time.Time
	Explicit bool
}

func finReportDates(r *http.Request, today time.Time) (finReportRange, map[string]string) {
	rg := finReportRange{From: time.Date(today.Year(), 1, 1, 0, 0, 0, 0, time.UTC), To: today}
	fields := map[string]string{}
	q := r.URL.Query()
	if raw := q.Get("from"); raw != "" {
		if d, ok := finParseDate(raw); ok {
			rg.From, rg.Explicit = d, true
		} else {
			fields["from"] = "YYYY-MM-DD"
		}
	}
	if raw := q.Get("to"); raw != "" {
		if d, ok := finParseDate(raw); ok {
			rg.To, rg.Explicit = d, true
		} else {
			fields["to"] = "YYYY-MM-DD"
		}
	}
	if len(fields) == 0 && rg.To.Before(rg.From) {
		fields["to"] = "Must not be before from"
	}
	if len(fields) == 0 && rg.To.Sub(rg.From) > 20*366*24*time.Hour {
		fields["from"] = "Range too long"
	}
	return rg, fields
}

func finMonths(from, to time.Time) []string {
	out := []string{}
	for m := finMonthStart(from); !m.After(to); m = m.AddDate(0, 1, 0) {
		out = append(out, m.Format("2006-01"))
	}
	return out
}

func finMoney(v float64) string { return strconv.FormatFloat(finRound2(v), 'f', 2, 64) }

func (s *Server) writeFinCSV(w http.ResponseWriter, name string, header []string, rows [][]string) {
	var buf bytes.Buffer
	buf.WriteString("\xef\xbb\xbf")
	cw := csv.NewWriter(&buf)
	_ = cw.Write(header)
	_ = cw.WriteAll(rows)
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.csv"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) handleFinReport(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	kind := r.PathValue("kind")
	format := r.URL.Query().Get("format")
	if format != "" && format != "csv" && format != "json" {
		s.finInvalid(w, r, map[string]string{"format": "csv or json (xlsx is not available yet)"})
		return
	}
	rg, fields := finReportDates(r, v.today())
	if len(fields) > 0 {
		s.finInvalid(w, r, fields)
		return
	}
	csvOut := format == "csv"
	name := "finance-" + kind + "-" + rg.From.Format("2006-01-02") + "-" + rg.To.Format("2006-01-02")
	ctx := r.Context()
	var (
		body   any
		header []string
		rows   [][]string
		err    error
	)
	switch kind {
	case "owners":
		body, header, rows, err = finReportOwners(ctx, s, v, rg)
	case "spending":
		body, header, rows, err = finReportSpending(ctx, s, v, rg)
	case "salaries":
		body, header, rows, err = finReportSalaries(ctx, s, v, rg)
	case "projects":
		if !rg.Explicit {
			name = "finance-projects-all-time"
		}
		body, header, rows, err = finReportProjects(ctx, s, v, rg)
	case "cashflow":
		body, header, rows, err = finReportCashflow(ctx, s, v, rg)
	default:
		s.finNotFound(w, r)
		return
	}
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	if csvOut {
		s.writeFinCSV(w, name, header, rows)
		return
	}
	writeJSON(w, http.StatusOK, body)
}

// ---- owners ------------------------------------------------------------------------------------

func finReportOwners(ctx context.Context, s *Server, v finViewer, rg finReportRange) (any, []string, [][]string, error) {
	t, err := finOwners(ctx, s.pool, v.OfficeID, rg.From, rg.To, true)
	if err != nil {
		return nil, nil, nil, err
	}
	diff := finRound2(t.Nick - t.Banaszek)
	diffEur := finRound2(t.NickEur - t.BanaszekEur)
	if diff < 0 {
		diff, diffEur = -diff, -diffEur
	}
	body := map[string]any{
		"from": rg.From.Format("2006-01-02"), "to": rg.To.Format("2006-01-02"),
		"nick":       map[string]float64{"pln": t.Nick, "eur": t.NickEur},
		"banaszek":   map[string]float64{"pln": t.Banaszek, "eur": t.BanaszekEur},
		"byPerson":   t.ByPerson,
		"byKind":     t.ByKind,
		"months":     t.Months,
		"difference": map[string]float64{"pln": diff, "eur": diffEur},
		"leader":     finLeader(t),
		"eurRate":    v.EURRate,
	}
	rows := [][]string{}
	for _, m := range t.Months {
		rows = append(rows, []string{m.Month, finMoney(m.Nick), finMoney(m.Banaszek), finMoney(m.NickEur), finMoney(m.BanaszekEur)})
	}
	rows = append(rows, []string{"total", finMoney(t.Nick), finMoney(t.Banaszek), finMoney(t.NickEur), finMoney(t.BanaszekEur)})
	return body, []string{"month", "nick_pln", "banaszek_pln", "nick_eur", "banaszek_eur"}, rows, nil
}

// ---- spending ----------------------------------------------------------------------------------

type finSpendingCategory struct {
	CategoryID *uuid.UUID         `json:"categoryId"`
	Code       *string            `json:"code"`
	NameUk     *string            `json:"nameUk"`
	NamePl     *string            `json:"namePl"`
	NameEn     *string            `json:"nameEn"`
	TotalPln   float64            `json:"totalPln"`
	Months     map[string]float64 `json:"months"`
}

type finSpendingSource struct {
	AccountID uuid.UUID `json:"accountId"`
	Code      *string   `json:"code"`
	Name      string    `json:"name"`
	TotalPln  float64   `json:"totalPln"`
}

func finReportSpending(ctx context.Context, s *Server, v finViewer, rg finReportRange) (any, []string, [][]string, error) {
	rows, err := s.pool.Query(ctx, `
		select sp.category_id, c.code, c.name_uk, c.name_pl, c.name_en, to_char(sp.month, 'YYYY-MM'),
		       sp.from_account_id, a.code, a.name, sp.amount_pln::float8
		from public.fin_spending($1, $2, $3) sp
		left join public.fin_categories c on c.id = sp.category_id
		left join public.fin_accounts a on a.id = sp.from_account_id`, v.OfficeID, rg.From, rg.To)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	cats := map[string]*finSpendingCategory{}
	sources := map[uuid.UUID]*finSpendingSource{}
	total := 0.0
	for rows.Next() {
		var c finSpendingCategory
		var month, accName string
		var accID uuid.UUID
		var accCode *string
		var amount float64
		if err := rows.Scan(&c.CategoryID, &c.Code, &c.NameUk, &c.NamePl, &c.NameEn, &month, &accID, &accCode, &accName, &amount); err != nil {
			return nil, nil, nil, err
		}
		key := "none"
		if c.CategoryID != nil {
			key = c.CategoryID.String()
		}
		cat := cats[key]
		if cat == nil {
			c.Months = map[string]float64{}
			cat = &c
			cats[key] = cat
		}
		cat.Months[month] = finRound2(cat.Months[month] + amount)
		cat.TotalPln = finRound2(cat.TotalPln + amount)
		src := sources[accID]
		if src == nil {
			src = &finSpendingSource{AccountID: accID, Code: accCode, Name: accName}
			sources[accID] = src
		}
		src.TotalPln = finRound2(src.TotalPln + amount)
		total += amount
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, err
	}
	months := finMonths(rg.From, rg.To)
	catList := []finSpendingCategory{}
	for _, c := range cats {
		catList = append(catList, *c)
	}
	sort.Slice(catList, func(i, j int) bool { return catList[i].TotalPln > catList[j].TotalPln })
	srcList := []finSpendingSource{}
	for _, src := range sources {
		srcList = append(srcList, *src)
	}
	sort.Slice(srcList, func(i, j int) bool { return srcList[i].TotalPln > srcList[j].TotalPln })
	header := append([]string{"category"}, months...)
	header = append(header, "total")
	csvRows := [][]string{}
	for _, c := range catList {
		name := "Needs category"
		if c.NameEn != nil {
			name = *c.NameEn
		}
		row := []string{name}
		for _, m := range months {
			row = append(row, finMoney(c.Months[m]))
		}
		csvRows = append(csvRows, append(row, finMoney(c.TotalPln)))
	}
	body := map[string]any{"from": rg.From.Format("2006-01-02"), "to": rg.To.Format("2006-01-02"), "months": months,
		"categories": catList, "bySource": srcList, "totalPln": finRound2(total)}
	return body, header, csvRows, nil
}

// ---- salaries ----------------------------------------------------------------------------------

type finSalaryPerson struct {
	PersonID       *uuid.UUID `json:"personId"`
	Name           *string    `json:"name"`
	Kind           *string    `json:"kind"`
	PaysAs         *string    `json:"paysAs"`
	MonthlyRatePln *float64   `json:"monthlyRatePln"`
	TaxPln         *float64   `json:"taxPln"`
	PaidPln        float64    `json:"paidPln"`
	LeftPln        *float64   `json:"leftPln"`
	Status         string     `json:"status"` // not_paid | partly_paid | paid | rate_not_set
}

type finSalaryPeriod struct {
	Period  string            `json:"period"`
	PaidPln float64           `json:"paidPln"`
	People  []finSalaryPerson `json:"people"`
}

// finSalaryStatus is pure (board ReportSalaries statuses).
func finSalaryStatus(rate *float64, paid float64) (string, *float64) {
	if rate == nil {
		return "rate_not_set", nil
	}
	left := finRound2(*rate - paid)
	switch {
	case paid <= 0:
		return "not_paid", &left
	case paid < *rate:
		return "partly_paid", &left
	}
	return "paid", &left
}

func finReportSalaries(ctx context.Context, s *Server, v finViewer, rg finReportRange) (any, []string, [][]string, error) {
	type personInfo struct {
		name, kind      string
		paysAs          *string
		rate, tax, taxP *float64
		active          bool
	}
	people := map[uuid.UUID]personInfo{}
	prow, err := s.pool.Query(ctx, `select id, name, kind, pays_as, monthly_rate::float8, tax_amount::float8, tax_percent::float8, is_active
		from public.fin_people where office_id = $1`, v.OfficeID)
	if err != nil {
		return nil, nil, nil, err
	}
	for prow.Next() {
		var id uuid.UUID
		var p personInfo
		if err := prow.Scan(&id, &p.name, &p.kind, &p.paysAs, &p.rate, &p.tax, &p.taxP, &p.active); err != nil {
			prow.Close()
			return nil, nil, nil, err
		}
		people[id] = p
	}
	prow.Close()
	paid := map[string]map[string]float64{} // period → personKey → paid
	rows, err := s.pool.Query(ctx, `select person_id, to_char(period, 'YYYY-MM'), sum(paid_pln)::float8
		from public.fin_salaries($1, $2, $3) group by 1, 2`, v.OfficeID, rg.From, rg.To)
	if err != nil {
		return nil, nil, nil, err
	}
	for rows.Next() {
		var pid *uuid.UUID
		var period string
		var amount float64
		if err := rows.Scan(&pid, &period, &amount); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		key := ""
		if pid != nil {
			key = pid.String()
		}
		if paid[period] == nil {
			paid[period] = map[string]float64{}
		}
		paid[period][key] += amount
	}
	rows.Close()
	current := finMonthStart(v.today())
	months := finMonths(rg.From, rg.To)
	periods := []finSalaryPeriod{}
	csvRows := [][]string{}
	for i := len(months) - 1; i >= 0; i-- {
		period := months[i]
		pm, _ := time.Parse("2006-01", period)
		keys := map[string]struct{}{}
		for k := range paid[period] {
			keys[k] = struct{}{}
		}
		if !pm.After(current) {
			for id, p := range people {
				if p.active && p.rate != nil && (p.kind == "employee" || p.kind == "contractor") {
					keys[id.String()] = struct{}{}
				}
			}
		}
		if len(keys) == 0 {
			continue
		}
		block := finSalaryPeriod{Period: period, People: []finSalaryPerson{}}
		for key := range keys {
			sp := finSalaryPerson{PaidPln: finRound2(paid[period][key])}
			if key != "" {
				id := uuid.MustParse(key)
				p := people[id]
				sp.PersonID, sp.Name, sp.Kind, sp.PaysAs, sp.MonthlyRatePln = &id, &p.name, &p.kind, p.paysAs, p.rate
				if p.tax != nil {
					sp.TaxPln = p.tax
				} else if p.taxP != nil && p.rate != nil {
					t := finRound2(*p.rate * *p.taxP / 100)
					sp.TaxPln = &t
				}
			}
			sp.Status, sp.LeftPln = finSalaryStatus(sp.MonthlyRatePln, sp.PaidPln)
			block.PaidPln = finRound2(block.PaidPln + sp.PaidPln)
			block.People = append(block.People, sp)
		}
		sort.Slice(block.People, func(i, j int) bool {
			a, b := block.People[i].Name, block.People[j].Name
			if a == nil || b == nil {
				return b == nil && a != nil
			}
			return *a < *b
		})
		for _, sp := range block.People {
			name, rate, left := "(no person)", "", ""
			if sp.Name != nil {
				name = *sp.Name
			}
			if sp.MonthlyRatePln != nil {
				rate = finMoney(*sp.MonthlyRatePln)
			}
			if sp.LeftPln != nil {
				left = finMoney(*sp.LeftPln)
			}
			csvRows = append(csvRows, []string{period, name, rate, finMoney(sp.PaidPln), left, sp.Status})
		}
		periods = append(periods, block)
	}
	body := map[string]any{"from": rg.From.Format("2006-01-02"), "to": rg.To.Format("2006-01-02"), "periods": periods}
	return body, []string{"period", "person", "rate_pln", "paid_pln", "left_pln", "status"}, csvRows, nil
}

// ---- projects ----------------------------------------------------------------------------------

func finReportProjects(ctx context.Context, s *Server, v finViewer, rg finReportRange) (any, []string, [][]string, error) {
	var from, to any
	if rg.Explicit {
		from, to = rg.From, rg.To
	}
	items, err := finQueryJSONList(ctx, s.pool, `select `+finProjectJSON+finProjectFrom+`
		where pr.office_id = $1 order by case pr.status when 'active' then 0 when 'done' then 1 else 2 end, pr.name`, v.OfficeID, from, to)
	if err != nil {
		return nil, nil, nil, err
	}
	type pj struct {
		Name             string  `json:"name"`
		CrmCode          *string `json:"crmCode"`
		Status           string  `json:"status"`
		ContractValuePln float64 `json:"contractValuePln"`
		PlannedPln       float64 `json:"plannedPln"`
		ReceivedPln      float64 `json:"receivedPln"`
		SpentPln         float64 `json:"spentPln"`
		ExpectedMargin   float64 `json:"expectedMarginPln"`
		CurrentMargin    float64 `json:"currentMarginPln"`
	}
	totals := map[string]float64{}
	csvRows := [][]string{}
	for _, raw := range items {
		var p pj
		_ = json.Unmarshal(raw, &p)
		code := ""
		if p.CrmCode != nil {
			code = *p.CrmCode
		}
		csvRows = append(csvRows, []string{p.Name, code, p.Status, finMoney(p.ContractValuePln), finMoney(p.PlannedPln),
			finMoney(p.ReceivedPln), finMoney(p.SpentPln), finMoney(p.ExpectedMargin), finMoney(p.CurrentMargin)})
		totals["contractValuePln"] += p.ContractValuePln
		totals["plannedPln"] += p.PlannedPln
		totals["receivedPln"] += p.ReceivedPln
		totals["spentPln"] += p.SpentPln
		totals["expectedMarginPln"] += p.ExpectedMargin
		totals["currentMarginPln"] += p.CurrentMargin
	}
	for k, val := range totals {
		totals[k] = finRound2(val)
	}
	body := map[string]any{"items": items, "totals": totals, "allTime": !rg.Explicit}
	if rg.Explicit {
		body["from"], body["to"] = rg.From.Format("2006-01-02"), rg.To.Format("2006-01-02")
	}
	return body, []string{"project", "crm_code", "status", "contract_pln", "planned_pln", "received_pln", "spent_pln", "expected_margin_pln", "current_margin_pln"}, csvRows, nil
}

// ---- cashflow ----------------------------------------------------------------------------------

type finCashflowMonth struct {
	Month      string  `json:"month"`
	OpeningPln float64 `json:"openingPln"`
	InPln      float64 `json:"inPln"`
	OutPln     float64 `json:"outPln"`
	ClosingPln float64 `json:"closingPln"`
}

type finCashflowAccount struct {
	AccountID uuid.UUID          `json:"accountId"`
	Code      *string            `json:"code"`
	Kind      string             `json:"kind"`
	Name      string             `json:"name"`
	Months    []finCashflowMonth `json:"months"`
}

func finReportCashflow(ctx context.Context, s *Server, v finViewer, rg finReportRange) (any, []string, [][]string, error) {
	rows, err := s.pool.Query(ctx, `
		select cf.account_id, a.code, a.kind, a.name, to_char(cf.month, 'YYYY-MM'), cf.opening_pln::float8, cf.in_pln::float8,
		       cf.out_pln::float8, cf.closing_pln::float8
		from public.fin_cashflow($1, $2, $3) cf join public.fin_accounts a on a.id = cf.account_id
		where a.kind in ('bank', 'cash', 'credit', 'legacy')
		order by a.sort, a.name, cf.month`, v.OfficeID, rg.From, rg.To)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	accounts := []finCashflowAccount{}
	index := map[uuid.UUID]int{}
	csvRows := [][]string{}
	for rows.Next() {
		var a finCashflowAccount
		var m finCashflowMonth
		if err := rows.Scan(&a.AccountID, &a.Code, &a.Kind, &a.Name, &m.Month, &m.OpeningPln, &m.InPln, &m.OutPln, &m.ClosingPln); err != nil {
			return nil, nil, nil, err
		}
		i, ok := index[a.AccountID]
		if !ok {
			a.Months = []finCashflowMonth{}
			accounts = append(accounts, a)
			i = len(accounts) - 1
			index[a.AccountID] = i
		}
		accounts[i].Months = append(accounts[i].Months, m)
		csvRows = append(csvRows, []string{a.Name, m.Month, finMoney(m.OpeningPln), finMoney(m.InPln), finMoney(m.OutPln), finMoney(m.ClosingPln)})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, err
	}
	// Hide the legacy account when it never moved.
	out := []finCashflowAccount{}
	for _, a := range accounts {
		if a.Kind == "legacy" {
			moved := false
			for _, m := range a.Months {
				if m.OpeningPln != 0 || m.InPln != 0 || m.OutPln != 0 {
					moved = true
				}
			}
			if !moved {
				continue
			}
		}
		out = append(out, a)
	}
	body := map[string]any{"from": rg.From.Format("2006-01-02"), "to": rg.To.Format("2006-01-02"), "accounts": out}
	return body, []string{"account", "month", "opening_pln", "in_pln", "out_pln", "closing_pln"}, csvRows, nil
}
