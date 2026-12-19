package crmapi

// Finance portal — projects with hand-made budget lines (F5). A finance project only links to a CRM
// project (crm_project_id / crm_code), no sync (F-D10). Writes: manager + owner.
// Formulas (board Project): expectedMargin = contract value − Σ planned; marginPct = expectedMargin /
// contract value; actual per line = Σ expenses linked to the project + line.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// finProjectJSON renders a project with totals (alias pr; t = fin_project_totals, s = fin_settings).
const finProjectJSON = `jsonb_build_object(
	'id', pr.id, 'name', pr.name, 'crmCode', pr.crm_code, 'crmProjectId', pr.crm_project_id, 'status', pr.status,
	'contractValue', pr.contract_value, 'currency', pr.currency,
	'contractValuePln', round(pr.contract_value * case when pr.currency = 'EUR' then coalesce(s.eur_rate, 4.44) else 1 end, 2),
	'startedOn', pr.started_on, 'note', pr.note,
	'plannedPln', coalesce(lp.planned, 0), 'linesCount', coalesce(lp.lines, 0),
	'receivedPln', coalesce(t.received_pln, 0), 'spentPln', coalesce(t.spent_pln, 0),
	'expectedMarginPln', round(pr.contract_value * case when pr.currency = 'EUR' then coalesce(s.eur_rate, 4.44) else 1 end, 2) - coalesce(lp.planned, 0),
	'marginPct', case when pr.contract_value > 0 then round((round(pr.contract_value * case when pr.currency = 'EUR' then coalesce(s.eur_rate, 4.44) else 1 end, 2)
		- coalesce(lp.planned, 0)) / (pr.contract_value * case when pr.currency = 'EUR' then coalesce(s.eur_rate, 4.44) else 1 end) * 100, 1) else null end,
	'currentMarginPln', coalesce(t.received_pln, 0) - coalesce(t.spent_pln, 0),
	'overBudget', coalesce(t.spent_pln, 0) > coalesce(lp.planned, 0) and coalesce(lp.planned, 0) > 0
		or exists(select 1 from public.fin_project_lines l2 left join public.fin_project_line_totals(pr.id) lt on lt.project_line_id = l2.id
			where l2.project_id = pr.id and coalesce(lt.spent_pln, 0) > l2.planned_pln),
	'lastEntryOn', t.last_entry_on, 'entriesCount', coalesce(t.entries, 0),
	'createdAt', pr.created_at, 'updatedAt', pr.updated_at
)`

const finProjectFrom = `
	from public.fin_projects pr
	left join public.fin_settings s on s.office_id = pr.office_id
	left join public.fin_project_totals($1, $2::date, $3::date) t on t.project_id = pr.id
	left join lateral (select sum(l.planned_pln) as planned, count(*) as lines from public.fin_project_lines l where l.project_id = pr.id) lp on true
`

// Lines: `planned` is in the line currency; EUR lines carry an editable rate (default the office
// EUR rate), PLN lines rate 1. Totals use planned_pln (generated column).
type finProjectLineRequest struct {
	Name       *string    `json:"name"`
	Planned    *float64   `json:"planned"`
	Currency   *string    `json:"currency"`
	Rate       *float64   `json:"rate"`
	Comment    *string    `json:"comment"`
	CategoryID *uuid.UUID `json:"categoryId"`
	Sort       *int       `json:"sort"`
}

// finLineDefaultRate: the office EUR rate (fin_settings) for a new EUR line without a rate.
const finLineDefaultRate = `coalesce((select eur_rate from public.fin_settings where office_id = %s), 4.44)`

type finProjectRequest struct {
	Name          *string                 `json:"name"`
	CrmCode       *string                 `json:"crmCode"`
	CrmProjectID  *uuid.UUID              `json:"crmProjectId"`
	ContractValue *float64                `json:"contractValue"`
	Currency      *string                 `json:"currency"`
	Status        *string                 `json:"status"`
	StartedOn     *string                 `json:"startedOn"`
	Note          *string                 `json:"note"`
	Lines         []finProjectLineRequest `json:"lines"`
}

// finValidateProject is pure; create=true requires name and contract value.
func finValidateProject(req finProjectRequest, create bool) map[string]string {
	fields := map[string]string{}
	if req.Name != nil {
		if n := len([]rune(strings.TrimSpace(*req.Name))); n < 1 || n > 160 {
			fields["name"] = "1..160 characters"
		}
	} else if create {
		fields["name"] = "Required"
	}
	if req.ContractValue != nil {
		if *req.ContractValue < 0 || *req.ContractValue >= 1e11 || !finHasAtMostDecimals(*req.ContractValue, 2) {
			fields["contractValue"] = "0 or more, at most 2 decimals"
		}
	} else if create {
		fields["contractValue"] = "Required"
	}
	if req.Currency != nil && *req.Currency != "PLN" && *req.Currency != "EUR" {
		fields["currency"] = "PLN or EUR"
	}
	if req.Status != nil && *req.Status != "active" && *req.Status != "done" && *req.Status != "archived" {
		fields["status"] = "active, done or archived"
	}
	if req.StartedOn != nil && *req.StartedOn != "" {
		if _, ok := finParseDate(*req.StartedOn); !ok {
			fields["startedOn"] = "YYYY-MM-DD"
		}
	}
	if req.CrmCode != nil && len([]rune(*req.CrmCode)) > 20 {
		fields["crmCode"] = "At most 20 characters"
	}
	if req.Note != nil && len([]rune(*req.Note)) > 2000 {
		fields["note"] = "At most 2000 characters"
	}
	if !create && req.Lines != nil {
		fields["lines"] = "Use the lines endpoints"
	}
	for _, l := range req.Lines {
		if lf := finValidateLine(l, true); len(lf) > 0 {
			fields["lines"] = "Each line needs a name and a planned amount ≥ 0"
		}
	}
	return fields
}

func finValidateLine(req finProjectLineRequest, create bool) map[string]string {
	fields := map[string]string{}
	if req.Name != nil {
		if n := len([]rune(strings.TrimSpace(*req.Name))); n < 1 || n > 120 {
			fields["name"] = "1..120 characters"
		}
	} else if create {
		fields["name"] = "Required"
	}
	if req.Planned != nil && (*req.Planned < 0 || *req.Planned >= 1e11 || !finHasAtMostDecimals(*req.Planned, 2)) {
		fields["planned"] = "0 or more, at most 2 decimals"
	}
	if req.Currency != nil && *req.Currency != "PLN" && *req.Currency != "EUR" {
		fields["currency"] = "PLN or EUR"
	}
	if req.Rate != nil && (*req.Rate <= 0 || *req.Rate >= 1000 || !finHasAtMostDecimals(*req.Rate, 4)) {
		fields["rate"] = "More than 0, at most 4 decimals"
	}
	if req.Comment != nil && len([]rune(strings.TrimSpace(*req.Comment))) > 1000 {
		fields["comment"] = "At most 1000 characters"
	}
	return fields
}

// finLineComment trims a line comment; empty means none.
func finLineComment(c *string) *string {
	if c == nil {
		return nil
	}
	t := strings.TrimSpace(*c)
	if t == "" {
		return nil
	}
	return &t
}

func finNullable(s *string) *string {
	if s == nil {
		return nil
	}
	t := strings.TrimSpace(*s)
	if t == "" {
		return nil
	}
	return &t
}

func (s *Server) handleFinListProjects(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	statuses := finMulti(r, "status")
	items, err := finQueryJSONList(r.Context(), s.pool, `select `+finProjectJSON+finProjectFrom+`
		where pr.office_id = $1 and (cardinality($4::text[]) = 0 or pr.status = any($4::text[]))
		order by case pr.status when 'active' then 0 when 'done' then 1 else 2 end, t.last_entry_on desc nulls last, pr.name`,
		v.OfficeID, nil, nil, statuses)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func finProjectDetail(ctx context.Context, q finQuerier, officeID, id uuid.UUID) (map[string]any, error) {
	var project []byte
	err := q.QueryRow(ctx, `select `+finProjectJSON+finProjectFrom+` where pr.office_id = $1 and pr.id = $4`, officeID, nil, nil, id).Scan(&project)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	lines, err := finQueryJSONList(ctx, q, `
		select jsonb_build_object('id', l.id, 'name', l.name, 'categoryId', l.category_id, 'planned', l.planned, 'sort', l.sort,
		  'currency', l.currency, 'rate', l.rate, 'plannedPln', l.planned_pln, 'comment', l.comment,
		  'actualPln', coalesce(lt.spent_pln, 0), 'remainingPln', l.planned_pln - coalesce(lt.spent_pln, 0),
		  'overBudget', coalesce(lt.spent_pln, 0) > l.planned_pln, 'entriesCount', coalesce(lt.entries, 0))
		from public.fin_project_lines l left join public.fin_project_line_totals($1) lt on lt.project_line_id = l.id
		where l.project_id = $1 order by l.sort, l.created_at`, id)
	if err != nil {
		return nil, err
	}
	var unassigned float64
	if err := q.QueryRow(ctx, `select coalesce(sum(amount_pln), 0)::float8 from public.fin_entries
		where project_id = $1 and deleted_at is null and type = 'expense' and project_line_id is null`, id).Scan(&unassigned); err != nil {
		return nil, err
	}
	entries, err := finQueryJSONList(ctx, q, `select `+finEntryJSON+finEntryFrom+`
		where e.project_id = $1 and e.deleted_at is null order by e.occurred_on desc, e.created_at desc limit 500`, id)
	if err != nil {
		return nil, err
	}
	return map[string]any{"project": json.RawMessage(project), "lines": lines, "unassignedSpentPln": unassigned, "entries": entries}, nil
}

func (s *Server) handleFinGetProject(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, false)
	if !ok {
		return
	}
	id, ok := finUUIDParam(r, "projectId")
	if !ok {
		s.finNotFound(w, r)
		return
	}
	detail, err := finProjectDetail(r.Context(), s.pool, v.OfficeID, id)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	if detail == nil {
		s.finNotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func finCheckCategory(ctx context.Context, q finQuerier, officeID uuid.UUID, id *uuid.UUID) (bool, error) {
	if id == nil {
		return true, nil
	}
	var ok bool
	err := q.QueryRow(ctx, `select exists(select 1 from public.fin_categories where id = $1 and office_id = $2)`, *id, officeID).Scan(&ok)
	return ok, err
}

func (s *Server) handleFinCreateProject(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, true)
	if !ok {
		return
	}
	var req finProjectRequest
	body, err := finReadJSON(w, r, 32*1024, &req)
	if err != nil {
		s.finInvalid(w, r, map[string]string{"body": "Invalid JSON"})
		return
	}
	if fields := finValidateProject(req, true); len(fields) > 0 {
		s.finInvalid(w, r, fields)
		return
	}
	tx, key, ok := s.finBegin(w, r, v, "fin.project.create", body)
	if !ok {
		return
	}
	defer tx.Rollback(r.Context())
	ctx := r.Context()
	currency, status := "PLN", "active"
	if req.Currency != nil {
		currency = *req.Currency
	}
	if req.Status != nil {
		status = *req.Status
	}
	var id uuid.UUID
	if err := tx.QueryRow(ctx, `
		insert into public.fin_projects (office_id, name, crm_code, crm_project_id, contract_value, currency, status, started_on, note, created_by)
		values ($1, $2, $3, $4, $5::numeric, $6, $7, $8::date, $9, $10) returning id
	`, v.OfficeID, strings.TrimSpace(*req.Name), finNullable(req.CrmCode), req.CrmProjectID, finRound2(*req.ContractValue), currency, status,
		finNullable(req.StartedOn), finNullable(req.Note), v.Actor.ID).Scan(&id); err != nil {
		if strings.Contains(err.Error(), "fin_projects_crm_project_id_fkey") {
			s.finInvalid(w, r, map[string]string{"crmProjectId": "Unknown CRM project"})
			return
		}
		s.finFail(w, r, err)
		return
	}
	for i, l := range req.Lines {
		if ok, err := finCheckCategory(ctx, tx, v.OfficeID, l.CategoryID); err != nil || !ok {
			if err != nil {
				s.finFail(w, r, err)
			} else {
				s.finInvalid(w, r, map[string]string{"lines": "Unknown category"})
			}
			return
		}
		planned := 0.0
		if l.Planned != nil {
			planned = *l.Planned
		}
		sort := i + 1
		if l.Sort != nil {
			sort = *l.Sort
		}
		if _, err := tx.Exec(ctx, `insert into public.fin_project_lines (project_id, name, category_id, planned, sort, currency, rate, comment)
			values ($1, $2, $3, $4::numeric, $5, coalesce($6, 'PLN'),
			  case when coalesce($6, 'PLN') = 'PLN' then 1 else coalesce($7::numeric, `+fmt.Sprintf(finLineDefaultRate, "$8")+`) end, $9)`,
			id, strings.TrimSpace(*l.Name), l.CategoryID, finRound2(planned), sort, l.Currency, l.Rate, v.OfficeID, finLineComment(l.Comment)); err != nil {
			s.finFail(w, r, err)
			return
		}
	}
	detail, err := finProjectDetail(ctx, tx, v.OfficeID, id)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	s.finCommit(w, r, tx, v, "fin.project.create", key, http.StatusCreated, detail)
}

func (s *Server) handleFinUpdateProject(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, true)
	if !ok {
		return
	}
	id, ok := finUUIDParam(r, "projectId")
	if !ok {
		s.finNotFound(w, r)
		return
	}
	var req finProjectRequest
	body, err := finReadJSON(w, r, 16*1024, &req)
	if err != nil {
		s.finInvalid(w, r, map[string]string{"body": "Invalid JSON"})
		return
	}
	if fields := finValidateProject(req, false); len(fields) > 0 {
		s.finInvalid(w, r, fields)
		return
	}
	tx, key, ok := s.finBegin(w, r, v, "fin.project.update", body)
	if !ok {
		return
	}
	defer tx.Rollback(r.Context())
	ctx := r.Context()
	var name *string
	if req.Name != nil {
		n := strings.TrimSpace(*req.Name)
		name = &n
	}
	var contract *float64
	if req.ContractValue != nil {
		c := finRound2(*req.ContractValue)
		contract = &c
	}
	tag, err := tx.Exec(ctx, `
		update public.fin_projects set
		  name = coalesce($3, name),
		  crm_code = case when $4::boolean then $5 else crm_code end,
		  crm_project_id = case when $6::boolean then $7 else crm_project_id end,
		  contract_value = coalesce($8::numeric, contract_value),
		  currency = coalesce($9, currency),
		  status = coalesce($10, status),
		  started_on = case when $11::boolean then $12::date else started_on end,
		  note = case when $13::boolean then $14 else note end,
		  updated_at = now()
		where id = $1 and office_id = $2
	`, id, v.OfficeID, name, req.CrmCode != nil, finNullable(req.CrmCode), req.CrmProjectID != nil, req.CrmProjectID, contract,
		req.Currency, req.Status, req.StartedOn != nil, finNullable(req.StartedOn), req.Note != nil, finNullable(req.Note))
	if err != nil {
		if strings.Contains(err.Error(), "fin_projects_crm_project_id_fkey") {
			s.finInvalid(w, r, map[string]string{"crmProjectId": "Unknown CRM project"})
			return
		}
		s.finFail(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		s.finNotFound(w, r)
		return
	}
	detail, err := finProjectDetail(ctx, tx, v.OfficeID, id)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	s.finCommit(w, r, tx, v, "fin.project.update", key, http.StatusOK, detail)
}

func (s *Server) finProjectInOffice(ctx context.Context, q finQuerier, officeID, id uuid.UUID) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `select exists(select 1 from public.fin_projects where id = $1 and office_id = $2)`, id, officeID).Scan(&ok)
	return ok, err
}

func (s *Server) handleFinCreateProjectLine(w http.ResponseWriter, r *http.Request) {
	s.finWriteProjectLine(w, r, true)
}

func (s *Server) handleFinUpdateProjectLine(w http.ResponseWriter, r *http.Request) {
	s.finWriteProjectLine(w, r, false)
}

func (s *Server) finWriteProjectLine(w http.ResponseWriter, r *http.Request, create bool) {
	v, ok := s.finRequire(w, r, true)
	if !ok {
		return
	}
	projectID, ok := finUUIDParam(r, "projectId")
	if !ok {
		s.finNotFound(w, r)
		return
	}
	var lineID uuid.UUID
	if !create {
		if lineID, ok = finUUIDParam(r, "lineId"); !ok {
			s.finNotFound(w, r)
			return
		}
	}
	var req finProjectLineRequest
	body, err := finReadJSON(w, r, 8*1024, &req)
	if err != nil {
		s.finInvalid(w, r, map[string]string{"body": "Invalid JSON"})
		return
	}
	if fields := finValidateLine(req, create); len(fields) > 0 {
		s.finInvalid(w, r, fields)
		return
	}
	op := "fin.project.line.update"
	if create {
		op = "fin.project.line.create"
	}
	tx, key, ok := s.finBegin(w, r, v, op, body)
	if !ok {
		return
	}
	defer tx.Rollback(r.Context())
	ctx := r.Context()
	if found, err := s.finProjectInOffice(ctx, tx, v.OfficeID, projectID); err != nil || !found {
		if err != nil {
			s.finFail(w, r, err)
		} else {
			s.finNotFound(w, r)
		}
		return
	}
	if ok, err := finCheckCategory(ctx, tx, v.OfficeID, req.CategoryID); err != nil || !ok {
		if err != nil {
			s.finFail(w, r, err)
		} else {
			s.finInvalid(w, r, map[string]string{"categoryId": "Unknown category"})
		}
		return
	}
	var name *string
	if req.Name != nil {
		n := strings.TrimSpace(*req.Name)
		name = &n
	}
	var planned *float64
	if req.Planned != nil {
		p := finRound2(*req.Planned)
		planned = &p
	}
	if create {
		if _, err := tx.Exec(ctx, `
			insert into public.fin_project_lines (project_id, name, category_id, planned, sort, currency, rate, comment)
			values ($1, $2, $3, coalesce($4::numeric, 0), coalesce($5, (select coalesce(max(sort), 0) + 1 from public.fin_project_lines where project_id = $1)),
			  coalesce($6, 'PLN'), case when coalesce($6, 'PLN') = 'PLN' then 1 else coalesce($7::numeric, `+fmt.Sprintf(finLineDefaultRate, "$8")+`) end, $9)
		`, projectID, name, req.CategoryID, planned, req.Sort, req.Currency, req.Rate, v.OfficeID, finLineComment(req.Comment)); err != nil {
			s.finFail(w, r, err)
			return
		}
	} else {
		tag, err := tx.Exec(ctx, `
			update public.fin_project_lines set name = coalesce($3, name), category_id = case when $4::boolean then $5 else category_id end,
			  planned = coalesce($6::numeric, planned), sort = coalesce($7, sort),
			  currency = coalesce($8, currency),
			  rate = case when coalesce($8, currency) = 'PLN' then 1
			    when $9::numeric is not null then $9::numeric
			    when currency = 'PLN' then `+fmt.Sprintf(finLineDefaultRate, "$10")+`
			    else rate end,
			  comment = case when $11::boolean then $12 else comment end
			where id = $1 and project_id = $2
		`, lineID, projectID, name, req.CategoryID != nil, req.CategoryID, planned, req.Sort,
			req.Currency, req.Rate, v.OfficeID, req.Comment != nil, finLineComment(req.Comment))
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		if tag.RowsAffected() == 0 {
			s.finNotFound(w, r)
			return
		}
	}
	if _, err := tx.Exec(ctx, `update public.fin_projects set updated_at = now() where id = $1`, projectID); err != nil {
		s.finFail(w, r, err)
		return
	}
	detail, err := finProjectDetail(ctx, tx, v.OfficeID, projectID)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	status := http.StatusOK
	if create {
		status = http.StatusCreated
	}
	s.finCommit(w, r, tx, v, op, key, status, detail)
}

// DELETE a line: entries linked to it keep the project and lose the line (FK on delete set null).
func (s *Server) handleFinDeleteProjectLine(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, true)
	if !ok {
		return
	}
	projectID, ok1 := finUUIDParam(r, "projectId")
	lineID, ok2 := finUUIDParam(r, "lineId")
	if !ok1 || !ok2 {
		s.finNotFound(w, r)
		return
	}
	tx, key, ok := s.finBegin(w, r, v, "fin.project.line.delete", nil)
	if !ok {
		return
	}
	defer tx.Rollback(r.Context())
	ctx := r.Context()
	tag, err := tx.Exec(ctx, `
		delete from public.fin_project_lines l using public.fin_projects p
		where l.id = $1 and l.project_id = $2 and p.id = l.project_id and p.office_id = $3`, lineID, projectID, v.OfficeID)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		s.finNotFound(w, r)
		return
	}
	detail, err := finProjectDetail(ctx, tx, v.OfficeID, projectID)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	s.finCommit(w, r, tx, v, "fin.project.line.delete", key, http.StatusOK, detail)
}
