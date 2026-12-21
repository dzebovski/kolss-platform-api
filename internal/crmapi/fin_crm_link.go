package crmapi

// Finance portal — link a Finance project to a CRM lead (owner decision 2026-12-19, F-D16).
// Read-only towards the CRM: search Warsaw leads by code or client name, and suggest unlinked
// entries whose comment / bank counterparty mentions the project, its code or the client. The
// UI links suggestions with POST /v1/finance/entries/bulk (set_project); nothing is automatic.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/jackc/pgx/v5"
)

const finCrmSearchMin = 3

// finLikeEscape escapes LIKE wildcards in user text (`\` is the default escape).
func finLikeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// finFold lowers text and drops Polish diacritics so "Gdańsk" matches "Gdansk".
var finFoldReplacer = strings.NewReplacer("ą", "a", "ć", "c", "ę", "e", "ł", "l", "ń", "n", "ó", "o", "ś", "s", "ź", "z", "ż", "z")

func finFold(s string) string {
	return finFoldReplacer.Replace(strings.ToLower(strings.TrimSpace(s)))
}

// finFoldSQL mirrors finFold in SQL.
const finFoldSQL = `translate(lower(%s), 'ąćęłńóśźż', 'acelnoszz')`

// GET /v1/finance/crm-leads?q= : up to 10 leads of the Finance office whose code starts with q or
// whose client name contains q (min 3 characters). Manager rights (it shows client names).
func (s *Server) handleFinCrmLeads(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, true)
	if !ok {
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if n := utf8.RuneCountInString(q); n < finCrmSearchMin || n > 80 {
		s.finInvalid(w, r, map[string]string{"q": "3..80 characters"})
		return
	}
	items, err := finQueryJSONList(r.Context(), s.pool, `
		select jsonb_build_object(
		  'leadId', l.id, 'code', l.reference_id, 'name', l.name,
		  'clientStatus', l.client_status, 'v2Status', l.v2_status,
		  'crmProjectId', p.id,
		  'contract', (select jsonb_build_object('amount', c.amount, 'currency', c.currency, 'signedAt', c.signed_at, 'number', c.contract_number)
		    from public.lead_contracts c
		    where c.lead_id = l.id and c.status = 'signed' and c.amount is not null
		    order by c.signed_at desc nulls last, c.created_at desc limit 1),
		  'linkedProject', (select jsonb_build_object('id', fp.id, 'name', fp.name)
		    from public.fin_projects fp
		    where fp.office_id = l.office_id and lower(fp.crm_code) = lower(l.reference_id) and fp.status <> 'archived'
		    order by fp.created_at limit 1))
		from public.leads l
		left join public.projects p on p.lead_id = l.id
		where l.office_id = $1 and l.archived_at is null
		  and (l.reference_id ilike $2 || '%' or l.name ilike '%' || $2 || '%')
		order by (l.reference_id ilike $2 || '%') desc, l.created_at desc
		limit 10`, v.OfficeID, finLikeEscape(q))
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// finSuggestTokens: words to look for in entry comments — the project name, its CRM code and
// the linked lead's client name (whole name and surname). Short or generic words are dropped.
func finSuggestTokens(projectName, crmCode, clientName string) []string {
	seen := map[string]bool{}
	out := []string{}
	add := func(s string) {
		t := finFold(s)
		if utf8.RuneCountInString(t) < 4 || seen[t] || strings.HasPrefix(t, "client #") || strings.HasPrefix(t, "client ") {
			return
		}
		seen[t] = true
		out = append(out, t)
	}
	name := projectName
	if i := strings.Index(name, "("); i > 0 {
		name = name[:i] // "Mann (status to clarify)" → "Mann"
	}
	add(name)
	if f := strings.Fields(name); len(f) > 1 {
		add(f[len(f)-1])
	}
	if crmCode != "" {
		if t := finFold(crmCode); utf8.RuneCountInString(t) >= 4 && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	add(clientName)
	if f := strings.Fields(clientName); len(f) > 1 {
		add(f[len(f)-1])
	}
	return out
}

// GET /v1/finance/projects/{projectId}/suggestions : income / expense entries without a project
// whose comment or bank counterparty contains one of the tokens (newest first, max 100).
func (s *Server) handleFinProjectSuggestions(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, true)
	if !ok {
		return
	}
	projectID, ok := finUUIDParam(r, "projectId")
	if !ok {
		s.finNotFound(w, r)
		return
	}
	ctx := r.Context()
	var name string
	var code, client *string
	err := s.pool.QueryRow(ctx, `
		select pr.name, pr.crm_code,
		  (select l.name from public.leads l where l.office_id = pr.office_id and lower(l.reference_id) = lower(pr.crm_code) limit 1)
		from public.fin_projects pr where pr.id = $1 and pr.office_id = $2`, projectID, v.OfficeID).Scan(&name, &code, &client)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			s.finNotFound(w, r)
			return
		}
		s.finFail(w, r, err)
		return
	}
	tokens := finSuggestTokens(name, finDeref(code), finDeref(client))
	// ?skipped=1 lists the entries skipped for this project (to restore them); the default list
	// leaves them out. Both answers carry the number of skipped entries still unlinked.
	showSkipped := r.URL.Query().Get("skipped") == "1"
	items, err := finSuggestEntries(ctx, s, v.OfficeID.String(), projectID.String(), tokens, showSkipped)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	var skippedCount int
	if err := s.pool.QueryRow(ctx, `
		select count(*) from public.fin_project_suggestion_skips k
		join public.fin_entries e on e.id = k.entry_id
		where k.project_id = $1 and e.project_id is null and e.deleted_at is null`, projectID).Scan(&skippedCount); err != nil {
		s.finFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": tokens, "items": items, "skippedCount": skippedCount})
}

func finSuggestEntries(ctx context.Context, s *Server, officeID, projectID string, tokens []string, showSkipped bool) ([]json.RawMessage, error) {
	base := `select ` + finEntryJSON + finEntryFrom + `
		where e.office_id = $1::uuid and e.project_id is null and e.deleted_at is null and e.type in ('income', 'expense')`
	if showSkipped {
		return finQueryJSONList(ctx, s.pool, base+`
		  and exists (select 1 from public.fin_project_suggestion_skips k where k.project_id = $2::uuid and k.entry_id = e.id)
		order by e.occurred_on desc, e.created_at desc limit 100`, officeID, projectID)
	}
	if len(tokens) == 0 {
		return []json.RawMessage{}, nil
	}
	escaped := make([]string, len(tokens))
	for i, t := range tokens {
		escaped[i] = finLikeEscape(t)
	}
	hay := strings.ReplaceAll(finFoldSQL, "%s", "coalesce(e.comment, '') || ' ' || coalesce(bl.counterparty, '')")
	return finQueryJSONList(ctx, s.pool, base+`
		  and not exists (select 1 from public.fin_project_suggestion_skips k where k.project_id = $2::uuid and k.entry_id = e.id)
		  and exists (select 1 from unnest($3::text[]) t(tok) where `+hay+` like '%' || t.tok || '%')
		order by e.occurred_on desc, e.created_at desc limit 100`, officeID, projectID, escaped)
}

type finSuggestionSkipRequest struct {
	EntryIDs []uuid.UUID `json:"entryIds"`
	Skipped  *bool       `json:"skipped"`
}

// handleFinProjectSuggestionSkips: PUT /v1/finance/projects/{projectId}/suggestions/skips (manager).
// skipped=true hides the entries from this project's suggestions for everyone; false restores them.
// Idempotent: skipping twice or restoring an entry that was not skipped changes nothing.
func (s *Server) handleFinProjectSuggestionSkips(w http.ResponseWriter, r *http.Request) {
	v, ok := s.finRequire(w, r, true)
	if !ok {
		return
	}
	projectID, ok := finUUIDParam(r, "projectId")
	if !ok {
		s.finNotFound(w, r)
		return
	}
	var req finSuggestionSkipRequest
	if _, err := finReadJSON(w, r, 64*1024, &req); err != nil {
		s.finInvalid(w, r, map[string]string{"body": "Invalid JSON"})
		return
	}
	fields := map[string]string{}
	if len(req.EntryIDs) == 0 || len(req.EntryIDs) > 500 {
		fields["entryIds"] = "1..500 ids"
	}
	if req.Skipped == nil {
		fields["skipped"] = "Required"
	}
	if len(fields) > 0 {
		s.finInvalid(w, r, fields)
		return
	}
	ctx := r.Context()
	var exists bool
	if err := s.pool.QueryRow(ctx, `select exists(select 1 from public.fin_projects where id = $1 and office_id = $2)`, projectID, v.OfficeID).Scan(&exists); err != nil {
		s.finFail(w, r, err)
		return
	}
	if !exists {
		s.finNotFound(w, r)
		return
	}
	var changed int64
	if *req.Skipped {
		tag, err := s.pool.Exec(ctx, `
			insert into public.fin_project_suggestion_skips (project_id, entry_id, office_id, skipped_by)
			select $1, e.id, e.office_id, $4 from public.fin_entries e
			where e.id = any($2::uuid[]) and e.office_id = $3
			on conflict do nothing`, projectID, req.EntryIDs, v.OfficeID, v.Actor.ID)
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		changed = tag.RowsAffected()
	} else {
		tag, err := s.pool.Exec(ctx, `
			delete from public.fin_project_suggestion_skips where project_id = $1 and entry_id = any($2::uuid[])`,
			projectID, req.EntryIDs)
		if err != nil {
			s.finFail(w, r, err)
			return
		}
		changed = tag.RowsAffected()
	}
	writeJSON(w, http.StatusOK, map[string]int64{"changed": changed})
}

func finDeref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
