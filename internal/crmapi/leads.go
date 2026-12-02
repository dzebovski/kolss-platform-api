package crmapi

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dzebovski/kolss-platform-api/internal/leadcohorts"
	"github.com/dzebovski/kolss-platform-api/internal/notifications"
)

const leadJSONExpression = `
	to_jsonb(l) || jsonb_build_object(
		'offices', to_jsonb(o),
		'profiles', case when p.id is null then null else jsonb_build_object('display_name', p.display_name) end,
		'duplicate_of_reference_id', (
			select d.reference_id from public.leads d where d.id = l.duplicate_of_lead_id
		),
		'first_contact_attempt', (
			select jsonb_build_object(
				'result', a.result,
				'comment', a.comment,
				'created_at', a.created_at,
				'manager_id', a.manager_id
			)
			from public.lead_contact_attempts a
			where a.lead_id = l.id
			order by a.created_at asc
			limit 1
		),
		'call_status_actor', case
			when l.call_status is null then null
			else coalesce((
				select jsonb_build_object(
					'actor_id', e.actor_id,
					'actor_name', p.display_name
				)
				from public.lead_events e
				join public.profiles p on p.id = e.actor_id
				where e.lead_id = l.id
					and e.event_category = 'call_status'
					and e.status_code = l.call_status
					and btrim(coalesce(p.display_name, '')) <> ''
				order by e.created_at desc
				limit 1
			), (
				select jsonb_build_object(
					'actor_id', a.manager_id,
					'actor_name', p.display_name
				)
				from public.lead_contact_attempts a
				join public.profiles p on p.id = a.manager_id
				where a.lead_id = l.id
					and case a.result
						when 'reached' then 'reached'
						when 'no_answer' then 'no_answer'
						when 'cannot_talk' then 'callback_requested'
						when 'bad_lead' then 'reached'
						else null
					end = l.call_status
					and btrim(coalesce(p.display_name, '')) <> ''
				order by a.created_at desc
				limit 1
			))
		end,
		'reactivated_at', (
			select e.created_at
			from public.lead_events e
			where e.lead_id = l.id and e.event_type in ('activated', 'reopened', 'lead_reopened')
			order by e.created_at desc
			limit 1
		),
		'contract', coalesce((
			select jsonb_build_object(
				'contract_number', c.contract_number,
				'amount', c.amount,
				'currency', c.currency,
				'signed_at', c.signed_at
			)
			from public.lead_contracts c
			where c.lead_id = l.id
				and c.status = 'signed'
				and c.contract_number is not null
				and c.amount is not null
				and c.currency is not null
			order by c.signed_at desc nulls last, c.created_at desc
			limit 1
		), (
			select jsonb_build_object(
				'contract_number', e.new_value->>'contract_number',
				'amount', (e.new_value->>'amount')::numeric,
				'currency', e.new_value->>'currency',
				'signed_at', coalesce(e.new_value->>'signed_at', e.created_at::text)
			)
			from public.lead_events e
			where e.lead_id = l.id
				and e.event_type in ('successful', 'contract_signed')
				and e.new_value ? 'amount'
			order by e.created_at desc
			limit 1
		)),
		'callback_due_at', case when l.client_status in ('closed_lost','contract_signed') then null else l.callback_due_at end,
		'showroom_due_at', case when l.client_status in ('closed_lost','contract_signed') then null else (
			select v.scheduled_at
			from public.lead_showroom_visits v
			where v.lead_id = l.id
				and v.kind = 'showroom'
				and v.status = 'scheduled'
			order by v.scheduled_at desc, v.created_at desc
			limit 1
		) end,
		'measurement_due_at', case when l.client_status in ('closed_lost','contract_signed') then null else (
			select v.scheduled_at
			from public.lead_showroom_visits v
			where v.lead_id = l.id
				and v.kind = 'measurement'
				and v.status = 'scheduled'
			order by v.scheduled_at desc, v.created_at desc
			limit 1
		) end,
		'latest_timeline_comment', (
			select jsonb_build_object(
				'comment', e.comment,
				'created_at', e.created_at,
				'event_type', e.event_type,
				'event_category', e.event_category,
				'status_code', e.status_code,
				'new_value', e.new_value
			)
			from public.lead_events e
			where e.lead_id = l.id
				and e.comment is not null
				and btrim(e.comment) <> ''
			order by e.created_at desc
			limit 1
		),
		'comment_reminder_due_at', case when l.client_status in ('closed_lost','contract_signed') then null else ` + leadcohorts.CommentReminderDueAtSQL + ` end,
		'comment_reminder_assigned_to', case when l.client_status in ('closed_lost','contract_signed') then null else (
			select case
				when jsonb_typeof(e.new_value->'assigned_to') = 'string'
					then e.new_value->>'assigned_to'
				else null
			end
			from public.lead_events e
			where e.lead_id = l.id
				and e.event_category = 'comment'
			order by e.created_at desc
			limit 1
		) end,
		'callback_due_context', ` + leadcohorts.CallbackDueContextSQL + `,
		'markers', coalesce((
			select jsonb_agg(jsonb_build_object(
				'kind', m.kind,
				'actor_id', m.actor_id,
				'actor_name', coalesce(mp.display_name, ''),
				'marked_at', m.marked_at
			) order by m.kind)
			from public.lead_markers m
			left join public.profiles mp on mp.id = m.actor_id
			where m.lead_id = l.id
		), '[]'::jsonb),
		'reactions', coalesce((
			select jsonb_agg(jsonb_build_object(
				'kind', rx.kind,
				'count', rx.user_count,
				'user_ids', rx.user_ids,
				'user_names', rx.user_names
			) order by rx.kind)
			from (
				select lr.kind,
					count(*) as user_count,
					jsonb_agg(lr.user_id order by lr.created_at, lr.user_id) as user_ids,
					jsonb_agg(coalesce(rp.display_name, '') order by lr.created_at, lr.user_id) as user_names
				from public.lead_reactions lr
				left join public.profiles rp on rp.id = lr.user_id
				where lr.lead_id = l.id
				group by lr.kind
			) rx
		), '[]'::jsonb),
		'last_activity_at', ` + leadLastActivitySQL + `
	)
`

// leadLastActivitySQL is the lead's latest activity: arrival or its newest event. The list's
// "activity" sort orders by it and applies the period filters to it.
const leadLastActivitySQL = `greatest(
			coalesce(l.source_created_at, l.created_at),
			(select max(ae.created_at) from public.lead_events ae where ae.lead_id = l.id)
		)`

// leadListSortActivity reports whether the list is sorted by recent activity (`sort=activity`)
// rather than by arrival (`sort=created`, the default).
func leadListSortActivity(query url.Values) (bool, *leadListFilterError) {
	switch strings.TrimSpace(query.Get("sort")) {
	case "", "created":
		return false, nil
	case "activity":
		return true, nil
	default:
		return false, &leadListFilterError{http.StatusBadRequest, "validation_error", "Invalid sort", map[string]string{"sort": "Must be created or activity"}}
	}
}

type leadCursor struct {
	CreatedAt time.Time
	ID        uuid.UUID
}

func encodeLeadCursor(cursor leadCursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(cursor.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + cursor.ID.String()))
}

func decodeLeadCursor(raw string) (leadCursor, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return leadCursor{}, err
	}
	parts := strings.Split(string(decoded), "|")
	if len(parts) != 2 {
		return leadCursor{}, errors.New("invalid cursor")
	}
	createdAt, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return leadCursor{}, err
	}
	id, err := uuid.Parse(parts[1])
	if err != nil {
		return leadCursor{}, err
	}
	return leadCursor{CreatedAt: createdAt, ID: id}, nil
}

// splitQueryValues splits a comma-separated query param into trimmed, non-empty values.
func splitQueryValues(raw string) []string {
	parts := strings.Split(raw, ",")
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		if v := strings.TrimSpace(part); v != "" {
			values = append(values, v)
		}
	}
	return values
}

func leadSearchWhere(search string, addArg func(any) string) string {
	likePlaceholder := addArg("%" + search + "%")
	return `(coalesce(l.name, '') ilike ` + likePlaceholder +
		` or coalesce(l.phone, '') ilike ` + likePlaceholder +
		` or coalesce(l.email, '') ilike ` + likePlaceholder +
		` or l.reference_id ilike ` + likePlaceholder + `)`
}

// clientStatusFilterWhere maps list filter values to SQL clauses.
// new_lead means truly new (no call yet); in_work is new_lead with a recorded call;
// active means anything not terminal (closed_lost, contract_signed).
// With ever, a concrete status also matches leads that held it before (a client_status
// event with that status_code); new_lead, in_work and active stay current-only.
func clientStatusFilterWhere(raw string, ever bool, addArg func(any) string) ([]string, bool) {
	switch raw {
	case "new_lead":
		return []string{
			"l.client_status = " + addArg("new_lead"),
			"l.call_status is null",
		}, true
	case "in_work":
		return []string{
			"l.client_status = " + addArg("new_lead"),
			"l.call_status is not null",
		}, true
	case "active":
		return []string{
			"l.client_status not in (" + addArg("closed_lost") + "," + addArg("contract_signed") + ")",
		}, true
	case "showroom_invited",
		"measurement_scheduled",
		"calculation_in_progress",
		"thinking",
		"postponed",
		"closed_lost",
		"contract_signed":
		status := addArg(raw)
		if !ever {
			return []string{"l.client_status = " + status}, true
		}
		return []string{"(l.client_status = " + status + " or exists (select 1 from public.lead_events e" +
			" where e.lead_id = l.id and e.event_category = 'client_status' and e.status_code = " + status + "))"}, true
	default:
		return nil, false
	}
}

// clientStatusFilterWhereMulti OR's together the clause group for each selected
// value (each group's own clauses stay AND'd), e.g. ["new_lead", "thinking"] ->
// "((l.client_status = $1 and l.call_status is null) or l.client_status = $2)".
func clientStatusFilterWhereMulti(values []string, ever bool, addArg func(any) string) (string, bool) {
	groups := make([]string, 0, len(values))
	for _, v := range values {
		clauses, ok := clientStatusFilterWhere(v, ever, addArg)
		if !ok {
			return "", false
		}
		if len(clauses) == 1 {
			groups = append(groups, clauses[0])
		} else {
			groups = append(groups, "("+strings.Join(clauses, " and ")+")")
		}
	}
	switch len(groups) {
	case 0:
		return "", true
	case 1:
		return groups[0], true
	default:
		return "(" + strings.Join(groups, " or ") + ")", true
	}
}

// callStatusFilterWhere maps list filter values to SQL clauses.
// none means no call recorded yet; callback_undated is callback_requested
// without a due date. It must stay a distinct clause group rather than a
// global "callback_due_at is null" AND, because a no_answer lead keeps its
// callback_due_at when client_status is thinking or postponed (see
// applyLeadActivity in activities.go) — ANDing it globally would wrongly
// drop those no_answer leads.
func callStatusFilterWhere(raw string, addArg func(any) string) ([]string, bool) {
	switch raw {
	case "none":
		return []string{"l.call_status is null"}, true
	case "callback_undated":
		return []string{
			"l.call_status = " + addArg("callback_requested"),
			"l.callback_due_at is null",
		}, true
	case "reached", "no_answer", "callback_requested":
		return []string{"l.call_status = " + addArg(raw)}, true
	default:
		return nil, false
	}
}

// ratingFilterWhere matches any of the selected CRM v2 ratings; leads without a rating never match.
func ratingFilterWhere(values []string, addArg func(any) string) (string, bool) {
	placeholders := make([]string, 0, len(values))
	for _, v := range values {
		if !isLeadRating(v) {
			return "", false
		}
		placeholders = append(placeholders, addArg(v))
	}
	switch len(placeholders) {
	case 0:
		return "", true
	case 1:
		return "l.rating = " + placeholders[0], true
	default:
		return "l.rating in (" + strings.Join(placeholders, ", ") + ")", true
	}
}

// callStatusFilterWhereMulti OR's together the clause group for each selected
// value (each group's own clauses stay AND'd), e.g. ["no_answer", "callback_undated"] ->
// "(l.call_status = $1 or (l.call_status = $2 and l.callback_due_at is null))".
func callStatusFilterWhereMulti(values []string, addArg func(any) string) (string, bool) {
	groups := make([]string, 0, len(values))
	for _, v := range values {
		clauses, ok := callStatusFilterWhere(v, addArg)
		if !ok {
			return "", false
		}
		if len(clauses) == 1 {
			groups = append(groups, clauses[0])
		} else {
			groups = append(groups, "("+strings.Join(clauses, " and ")+")")
		}
	}
	switch len(groups) {
	case 0:
		return "", true
	case 1:
		return groups[0], true
	default:
		return "(" + strings.Join(groups, " or ") + ")", true
	}
}

// leadListFilterError is a rejected listLeads / leadFacets query parameter.
type leadListFilterError struct {
	status  int
	code    string
	message string
	fields  map[string]string
}

// leadListWhere builds the WHERE clauses (over leads l joined with offices o) shared by
// listLeads and leadFacets. skip leaves one chip filter out ("v2Status" or "rating"): each chip
// group is counted without its own selection, as on the leads list design.
func leadListWhere(actor Actor, query url.Values, skip string) ([]string, []any, *leadListFilterError) {
	byActivity, sortErr := leadListSortActivity(query)
	if sortErr != nil {
		return nil, nil, sortErr
	}
	// The period filters bound the arrival time, or the last activity in the activity sort
	// (as in the v1 list: "active within N days", so older leads with fresh activity stay).
	periodSQL := "coalesce(l.source_created_at, l.created_at)"
	if byActivity {
		periodSQL = leadLastActivitySQL
	}
	where := []string{"true"}
	args := []any{}
	addArg := func(value any) string {
		args = append(args, value)
		return fmt.Sprintf("$%d", len(args))
	}
	if !actor.IsSuperAdmin() {
		ids := make([]uuid.UUID, 0, len(actor.OfficeIDs))
		for id := range actor.OfficeIDs {
			ids = append(ids, id)
		}
		where = append(where, "l.office_id = any("+addArg(ids)+"::uuid[])")
	}
	if raw := strings.TrimSpace(query.Get("officeId")); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil || !actor.CanAccessOffice(id) {
			return nil, nil, &leadListFilterError{http.StatusForbidden, "office_forbidden", "Office access denied", nil}
		}
		where = append(where, "l.office_id = "+addArg(id))
	}
	if raw := strings.TrimSpace(query.Get("assignedTo")); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			return nil, nil, &leadListFilterError{http.StatusBadRequest, "validation_error", "Invalid assigned manager", nil}
		}
		where = append(where, "l.assigned_to = "+addArg(id))
	}
	for _, filter := range []struct {
		query  string
		column string
	}{
		{"source", "l.source_system"},
		{"workflow", "l.workflow_status"},
	} {
		if raw := strings.TrimSpace(query.Get(filter.query)); raw != "" {
			where = append(where, filter.column+" = "+addArg(raw))
		}
	}
	if raw := strings.TrimSpace(query.Get("callStatus")); raw != "" {
		group, ok := callStatusFilterWhereMulti(splitQueryValues(raw), addArg)
		if !ok {
			return nil, nil, &leadListFilterError{http.StatusBadRequest, "validation_error", "Invalid status filter", map[string]string{"callStatus": "Unknown status"}}
		}
		if group != "" {
			where = append(where, group)
		}
	}
	if raw := strings.TrimSpace(query.Get("rating")); raw != "" && skip != "rating" {
		clause, ok := ratingFilterWhere(splitQueryValues(raw), addArg)
		if !ok {
			return nil, nil, &leadListFilterError{http.StatusBadRequest, "validation_error", "Invalid rating filter", map[string]string{"rating": "Unknown rating"}}
		}
		if clause != "" {
			where = append(where, clause)
		}
	}
	if raw := strings.TrimSpace(query.Get("clientStatus")); raw != "" {
		ever := query.Get("clientStatusEver") == "true"
		group, ok := clientStatusFilterWhereMulti(splitQueryValues(raw), ever, addArg)
		if !ok {
			return nil, nil, &leadListFilterError{http.StatusBadRequest, "validation_error", "Invalid status filter", map[string]string{"clientStatus": "Unknown status"}}
		}
		if group != "" {
			where = append(where, group)
		}
	}
	if raw := strings.TrimSpace(query.Get("v2Status")); raw != "" && skip != "v2Status" {
		clause, ok := v2StatusFilterWhere(splitQueryValues(raw), addArg)
		if !ok {
			return nil, nil, &leadListFilterError{http.StatusBadRequest, "validation_error", "Invalid status filter", map[string]string{"v2Status": "Unknown status"}}
		}
		if clause != "" {
			where = append(where, clause)
		}
	}
	for _, bound := range []struct {
		query string
		op    string
	}{
		{"createdFrom", ">="},
		{"createdTo", "<="},
	} {
		if raw := strings.TrimSpace(query.Get(bound.query)); raw != "" {
			day, err := time.Parse(time.DateOnly, raw)
			if err != nil {
				return nil, nil, &leadListFilterError{http.StatusBadRequest, "validation_error", "Invalid date filter", map[string]string{bound.query: "Must be a date (YYYY-MM-DD)"}}
			}
			// Calendar day in the lead's office time zone, like the list date column.
			where = append(where, "("+periodSQL+" at time zone o.timezone_name)::date "+bound.op+" "+addArg(day.Format(time.DateOnly))+"::date")
		}
	}
	if search := strings.TrimSpace(query.Get("search")); search != "" {
		where = append(where, leadSearchWhere(search, addArg))
	}
	if raw := strings.TrimSpace(query.Get("days")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 3660 {
			return nil, nil, &leadListFilterError{http.StatusBadRequest, "validation_error", "Invalid days filter", map[string]string{"days": "Must be an integer from 1 to 3660"}}
		}
		where = append(where, periodSQL+" >= now() - make_interval(days => "+addArg(parsed)+")")
	}
	archived := strings.TrimSpace(query.Get("archived"))
	switch archived {
	case "only":
		if !actor.IsSuperAdmin() {
			return nil, nil, &leadListFilterError{http.StatusForbidden, "archive_forbidden", "Archived leads are restricted", nil}
		}
		where = append(where, "l.archived_at is not null")
	case "all":
		if !actor.IsSuperAdmin() {
			where = append(where, "l.archived_at is null")
		}
	default:
		where = append(where, "l.archived_at is null")
	}
	return where, args, nil
}

func (s *Server) handleListLeads(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	if limit > 100 {
		limit = 100
	}

	where, args, filterErr := leadListWhere(actor, r.URL.Query(), "")
	if filterErr != nil {
		s.writeError(w, r, filterErr.status, filterErr.code, filterErr.message, filterErr.fields)
		return
	}
	addArg := func(value any) string {
		args = append(args, value)
		return fmt.Sprintf("$%d", len(args))
	}
	// The cursor holds the sort key of the last row: arrival time, or last activity.
	sortKey := "l.created_at"
	if byActivity, _ := leadListSortActivity(r.URL.Query()); byActivity {
		sortKey = leadLastActivitySQL
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("cursor")); raw != "" {
		cursor, err := decodeLeadCursor(raw)
		if err != nil {
			s.writeError(w, r, http.StatusBadRequest, "invalid_cursor", "Invalid cursor", nil)
			return
		}
		createdArg := addArg(cursor.CreatedAt)
		idArg := addArg(cursor.ID)
		where = append(where, "("+sortKey+", l.id) < ("+createdArg+"::timestamptz, "+idArg+"::uuid)")
	}
	args = append(args, limit+1)
	query := `select ` + leadJSONExpression + `, ` + sortKey + `, l.id
		from public.leads l
		join public.offices o on o.id = l.office_id
		left join public.profiles p on p.id = l.assigned_to
		where ` + strings.Join(where, " and ") + `
		order by 2 desc, l.id desc
		limit $` + strconv.Itoa(len(args))
	rows, err := s.pool.Query(r.Context(), query, args...)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "leads_load_failed", "Could not load leads", nil)
		return
	}
	defer rows.Close()
	items := make([]json.RawMessage, 0, limit)
	var nextCursor string
	var lastIncluded leadCursor
	for rows.Next() {
		var raw []byte
		var createdAt time.Time
		var id uuid.UUID
		if err := rows.Scan(&raw, &createdAt, &id); err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "leads_load_failed", "Could not load leads", nil)
			return
		}
		if len(items) == limit {
			nextCursor = encodeLeadCursor(lastIncluded)
			break
		}
		items = append(items, json.RawMessage(raw))
		lastIncluded = leadCursor{CreatedAt: createdAt, ID: id}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "nextCursor": nextCursor})
}

func (s *Server) leadJSON(r *http.Request, leadID uuid.UUID, includeArchived bool) (json.RawMessage, uuid.UUID, error) {
	actor, _ := actorFromContext(r.Context())
	where := "l.id = $1"
	args := []any{leadID}
	if !includeArchived || !actor.IsSuperAdmin() {
		where += " and l.archived_at is null"
	}
	if !actor.IsSuperAdmin() {
		ids := make([]uuid.UUID, 0, len(actor.OfficeIDs))
		for id := range actor.OfficeIDs {
			ids = append(ids, id)
		}
		where += " and l.office_id = any($2::uuid[])"
		args = append(args, ids)
	}
	var raw []byte
	var officeID uuid.UUID
	err := s.pool.QueryRow(r.Context(), `select `+leadJSONExpression+`, l.office_id
		from public.leads l join public.offices o on o.id=l.office_id
		left join public.profiles p on p.id=l.assigned_to where `+where, args...).Scan(&raw, &officeID)
	return json.RawMessage(raw), officeID, err
}

func (s *Server) handleGetLead(w http.ResponseWriter, r *http.Request) {
	leadID, err := uuid.Parse(r.PathValue("leadId"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid lead id", nil)
		return
	}
	lead, _, err := s.leadJSON(r, leadID, true)
	if errors.Is(err, pgx.ErrNoRows) {
		s.writeError(w, r, http.StatusNotFound, "lead_not_found", "Lead not found", nil)
		return
	}
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "lead_load_failed", "Could not load lead", nil)
		return
	}
	relations, err := s.loadLeadRelations(r, leadID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "lead_relations_load_failed", "Could not load lead history", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"lead": lead, "relations": relations})
}

func (s *Server) loadLeadRelations(r *http.Request, leadID uuid.UUID) (map[string][]json.RawMessage, error) {
	queries := []struct {
		key string
		sql string
	}{
		{"contactAttempts", `select to_jsonb(a) || jsonb_build_object('profiles', jsonb_build_object('display_name', p.display_name)) from public.lead_contact_attempts a left join public.profiles p on p.id=a.manager_id where a.lead_id=$1 order by a.created_at desc`},
		{"showroomVisits", `select to_jsonb(v) from public.lead_showroom_visits v where v.lead_id=$1 and v.kind in ('showroom','measurement') order by v.created_at desc`},
		{"contracts", `select to_jsonb(c) from public.lead_contracts c where c.lead_id=$1 order by c.created_at desc`},
		{"events", `select to_jsonb(e) || jsonb_build_object('profiles', case when p.id is null then null else jsonb_build_object('display_name', p.display_name) end) from public.lead_events e left join public.profiles p on p.id=e.actor_id where e.lead_id=$1 order by e.created_at desc`},
	}
	out := make(map[string][]json.RawMessage, len(queries))
	for _, item := range queries {
		rows, err := s.pool.Query(r.Context(), item.sql, leadID)
		if err != nil {
			return nil, err
		}
		values := []json.RawMessage{}
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return nil, err
			}
			values = append(values, json.RawMessage(raw))
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		out[item.key] = values
	}
	return out, nil
}

type createLeadRequest struct {
	OfficeID                uuid.UUID `json:"officeId"`
	Source                  string    `json:"source"`
	Name                    string    `json:"name"`
	Phone                   string    `json:"phone"`
	Email                   *string   `json:"email"`
	CityRegion              string    `json:"cityRegion"`
	ProductInterest         string    `json:"productInterest"`
	EstimatedBudget         *float64  `json:"estimatedBudget"`
	EstimatedBudgetCurrency *string   `json:"estimatedBudgetCurrency"`
	InitialMessage          string    `json:"initialMessage"`
	SourceCreatedAtLocal    string    `json:"sourceCreatedAtLocal"`
	// CRM v2 Create lead popup fields (task W8); all optional, v1 create requests omit them.
	Channel             *string  `json:"channel"`
	ReferredBy          *string  `json:"referredBy"`
	Products            []string `json:"products"`
	EstimatedBudgetText *string  `json:"estimatedBudgetText"`
	AboutClient         *string  `json:"aboutClient"`
}

const (
	maxReferredByLength  = 200
	maxAboutClientLength = 2000
)

// validateCreateLead checks the optional CRM v2 Create lead fields (task W8). The existing v1
// fields keep their own inline checks in handleCreateLead so v1 behaviour is unchanged.
func validateCreateLead(req createLeadRequest) map[string]string {
	fields := map[string]string{}
	if req.Channel != nil && !isLeadChannelForCreate(*req.Channel) {
		fields["channel"] = "Must be referral, phone, office, website, meta_ads, or google_ads"
	}
	if req.Products != nil {
		for _, product := range req.Products {
			if _, ok := leadProducts[product]; !ok {
				fields["products"] = "Must be kitchen, wardrobe, furniture, bathroom, hallway, or other"
				break
			}
		}
	}
	if req.EstimatedBudgetText != nil {
		if text := strings.TrimSpace(*req.EstimatedBudgetText); text != "" {
			if _, ok := parseBudgetText(text); !ok {
				fields["estimatedBudgetText"] = "Must be a number or a range, up to 60 characters"
			}
		}
	}
	if req.ReferredBy != nil && len([]rune(strings.TrimSpace(*req.ReferredBy))) > maxReferredByLength {
		fields["referredBy"] = "Must be at most 200 characters"
	}
	if req.AboutClient != nil && len([]rune(strings.TrimSpace(*req.AboutClient))) > maxAboutClientLength {
		fields["aboutClient"] = "Must be at most 2000 characters"
	}
	return fields
}

const sourceCreatedAtLocalLayout = "2006-01-02T15:04"

const createLeadInsertQuery = `
	with inserted as (
		insert into public.leads (
			office_id, source_system, source_channel, external_lead_id,
			source_created_at,
			name, phone, email, city_region, product_interest,
			estimated_budget, estimated_budget_currency, estimated_budget_rate_set_id,
			order_comment,
			channel, referred_by, products, estimated_budget_text, about_client
		) values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)
		on conflict (source_system,external_lead_id) do nothing
		returning *
	)
	select id, to_jsonb(inserted) from inserted
`

func parseSourceCreatedAtLocal(value, officeCode string) (time.Time, error) {
	locationName := ""
	switch officeCode {
	case "kyiv":
		locationName = "Europe/Kyiv"
	case "warsaw":
		locationName = "Europe/Warsaw"
	default:
		return time.Time{}, fmt.Errorf("unsupported office timezone: %s", officeCode)
	}

	location, err := time.LoadLocation(locationName)
	if err != nil {
		return time.Time{}, err
	}
	value = strings.TrimSpace(value)
	parsed, err := time.ParseInLocation(sourceCreatedAtLocalLayout, value, location)
	if err != nil || parsed.Format(sourceCreatedAtLocalLayout) != value {
		return time.Time{}, errors.New("invalid source local date and time")
	}
	return parsed, nil
}

func createLeadInsertArgs(
	req createLeadRequest,
	sourceSystem, sourceChannel, externalID string,
	sourceCreatedAt time.Time,
	budgetCurrency string,
	budgetRateSetID *uuid.UUID,
) []any {
	return []any{
		req.OfficeID,
		sourceSystem,
		sourceChannel,
		externalID,
		sourceCreatedAt,
		strings.TrimSpace(req.Name),
		strings.TrimSpace(req.Phone),
		cleanPtr(req.Email),
		clean(req.CityRegion),
		clean(req.ProductInterest),
		req.EstimatedBudget,
		budgetCurrency,
		budgetRateSetID,
		clean(req.InitialMessage),
		req.Channel,
		cleanPtr(req.ReferredBy),
		uniqueStrings(req.Products),
		cleanPtr(req.EstimatedBudgetText),
		cleanPtr(req.AboutClient),
	}
}

func manualLeadNotification(leadID uuid.UUID, req createLeadRequest, sourceSystem, officeCode string, sourceCreatedAt time.Time) notifications.LeadInfo {
	name := strings.TrimSpace(req.Name)
	phone := strings.TrimSpace(req.Phone)
	return notifications.LeadInfo{
		ID:              leadID,
		Name:            &name,
		Phone:           &phone,
		Email:           cleanPtr(req.Email),
		ClientInfo:      clean(req.InitialMessage),
		ProductInterest: clean(req.ProductInterest),
		CreatedAt:       &sourceCreatedAt,
		OfficeCode:      officeCode,
		SourceSystem:    sourceSystem,
	}
}

func (s *Server) handleCreateLead(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if !requireIdempotencyKey(s, w, r) {
		return
	}
	var req createLeadRequest
	if err := decodeJSON(w, r, 64*1024, &req); err != nil || req.OfficeID == uuid.Nil || strings.TrimSpace(req.Name) == "" || strings.TrimSpace(req.Phone) == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid lead data", nil)
		return
	}
	if !actor.CanAccessOffice(req.OfficeID) {
		s.writeError(w, r, http.StatusForbidden, "office_forbidden", "Office access denied", nil)
		return
	}
	if req.EstimatedBudget != nil && *req.EstimatedBudget < 0 {
		s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid lead data", map[string]string{
			"estimatedBudget": "Estimated budget must not be negative",
		})
		return
	}
	if fields := validateCreateLead(req); len(fields) > 0 {
		s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid lead data", fields)
		return
	}
	// CRM v2 free-text budget (contract §3.7): its lower bound overrides the numeric
	// estimatedBudget field so v1 and reports keep a numeric value. v1 never sends this field.
	budgetText := cleanPtr(req.EstimatedBudgetText)
	if budgetText != nil {
		lower, _ := parseBudgetText(*budgetText) // already validated above
		req.EstimatedBudget = &lower
		req.EstimatedBudgetText = budgetText
	}
	budgetCurrency := currencyEUR
	if req.EstimatedBudgetCurrency != nil {
		var valid bool
		budgetCurrency, valid = normalizeCurrency(*req.EstimatedBudgetCurrency)
		if !valid {
			s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid lead data", map[string]string{
				"estimatedBudgetCurrency": "Must be UAH, USD, EUR, or PLN",
			})
			return
		}
	}
	sourceSystem, sourceChannel := createSource(req.Source)
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "lead_create_failed", "Could not create lead", nil)
		return
	}
	defer tx.Rollback(r.Context())
	var officeCode string
	if err := tx.QueryRow(r.Context(), `select code from public.offices where id = $1`, req.OfficeID).Scan(&officeCode); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "lead_create_failed", "Could not load lead office", nil)
		return
	}
	if req.EstimatedBudgetCurrency == nil && budgetText != nil {
		// Contract §3.7: the free-text budget defaults to the office currency, not EUR.
		budgetCurrency = officeBudgetCurrency(officeCode)
	}
	sourceCreatedAt, err := parseSourceCreatedAtLocal(req.SourceCreatedAtLocal, officeCode)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid lead data", map[string]string{
			"sourceCreatedAtLocal": "Invalid local date and time",
		})
		return
	}
	var budgetRateSetID *uuid.UUID
	if req.EstimatedBudget != nil {
		rates, rateErr := loadCurrencyRateSetAt(r.Context(), tx, time.Now().UTC())
		if rateErr != nil {
			s.writeError(w, r, http.StatusInternalServerError, "lead_create_failed", "Could not load currency rates", nil)
			return
		}
		budgetRateSetID = &rates.ID
	}
	var leadID uuid.UUID
	var raw []byte
	externalID := "crm:" + uuid.NewSHA1(uuid.NameSpaceURL, []byte(actor.ID.String()+"|"+idempotencyKey)).String()
	inserted := true
	err = tx.QueryRow(r.Context(), createLeadInsertQuery, createLeadInsertArgs(req, sourceSystem, sourceChannel, externalID, sourceCreatedAt, budgetCurrency, budgetRateSetID)...).Scan(&leadID, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		inserted = false
		err = tx.QueryRow(r.Context(), `select id,to_jsonb(l) from public.leads l where source_system=$1 and external_lead_id=$2`, sourceSystem, externalID).Scan(&leadID, &raw)
	}
	if err == nil && inserted {
		_, err = tx.Exec(r.Context(), `insert into public.lead_events (lead_id, actor_id, event_type, new_value) values ($1,$2,'created',$3)`, leadID, actor.ID, map[string]any{"source": req.Source, "source_system": sourceSystem, "source_channel": sourceChannel})
		if err == nil {
			if err := s.outbox.Enqueue(r.Context(), tx, manualLeadNotification(leadID, req, sourceSystem, officeCode, sourceCreatedAt)); err != nil {
				s.writeError(w, r, http.StatusInternalServerError, "notification_enqueue_failed", "Could not enqueue lead notification", nil)
				return
			}
		}
	}
	if err == nil {
		err = tx.Commit(r.Context())
	}
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "lead_create_failed", "Could not create lead", nil)
		return
	}
	if inserted && s.notificationWaker != nil {
		s.notificationWaker.Wake()
	}
	status := http.StatusCreated
	if !inserted {
		status = http.StatusOK
	}
	writeJSON(w, status, json.RawMessage(raw))
}

// isLeadChannel reports whether value is a CRM v2 lead channel (leads_channel_check).
func isLeadChannel(value string) bool {
	switch value {
	case "referral", "phone", "office", "website", "meta_ads", "google_ads", "other":
		return true
	default:
		return false
	}
}

// isLeadChannelForCreate is isLeadChannel without "other": that value marks the legacy Google
// Sheet import for display only (contract §2, §6.11) and is not a channel a manager can pick
// when creating a new lead.
func isLeadChannelForCreate(value string) bool {
	switch value {
	case "referral", "phone", "office", "website", "meta_ads", "google_ads":
		return true
	default:
		return false
	}
}

// resolveAssignedToID computes the next assigned_to from UpdateLeadRequest.assignedToId (G4,
// D9). Super admin keeps its exact original semantics (Rule zero): an omitted/null or empty
// assignedToId always clears the assignment, a UUID string assigns it. Go's plain *string field
// cannot tell "field absent" from an explicit JSON null (both decode to a nil pointer), so for
// every other actor a nil pointer instead means "keep the lead's current assignee" — before G4
// they could edit a lead without touching its manager at all, and that must keep working; only
// an explicit empty string clears it for them. A UUID string reassigns for either actor. Pure
// logic, no DB access, so it is unit-testable on its own (see TestResolveAssignedToID).
func resolveAssignedToID(raw *string, isSuperAdmin bool, current *uuid.UUID) (*uuid.UUID, error) {
	if raw == nil {
		if isSuperAdmin {
			return nil, nil
		}
		return current, nil
	}
	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" {
		return nil, nil
	}
	id, err := uuid.Parse(trimmed)
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// equalUUIDPtr reports whether two optional UUIDs hold the same value.
func equalUUIDPtr(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// requiresLeadAssigneeCheck reports whether handleUpdateLead must verify the new assignee is an
// active member of the lead's office (G4, D9, 2026-09-25): only for a non-super-admin actor who
// is actually reassigning the lead to someone new, not for a super admin (unchanged, Rule zero)
// and not when the request merely echoes back the current assignee (the v1 Edit lead dialog
// always sends the lead's current assignedToId, so this keeps that request working unchanged).
// Pure decision logic, extracted for TestRequiresLeadAssigneeCheck.
func requiresLeadAssigneeCheck(isSuperAdmin bool, current, next *uuid.UUID) bool {
	return !isSuperAdmin && next != nil && !equalUUIDPtr(current, next)
}

// validateLeadAssignee checks the same rule GET /v1/managers and the comment "Assign to" (D5)
// use: an active, non-super_admin profile that belongs to the lead's office (G4). Reuses
// validateCommentAssignee's query instead of inventing a new one.
func validateLeadAssignee(r *http.Request, tx pgx.Tx, assigneeID, officeID uuid.UUID) error {
	return validateCommentAssignee(r, tx, assigneeID, officeID)
}

type updateLeadRequest struct {
	Name                    string   `json:"name"`
	Phone                   string   `json:"phone"`
	Email                   *string  `json:"email"`
	CityRegion              string   `json:"cityRegion"`
	ProductInterest         string   `json:"productInterest"`
	EstimatedBudget         *float64 `json:"estimatedBudget"`
	EstimatedBudgetCurrency *string  `json:"estimatedBudgetCurrency"`
	InitialMessage          string   `json:"initialMessage"`
	AssignedToID            *string  `json:"assignedToId"`
	EditedFields            []string `json:"editedFields"`
	// Channel is the CRM v2 lead channel; omitted keeps the current one.
	Channel *string `json:"channel"`
}

func (s *Server) handleUpdateLead(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	leadID, err := uuid.Parse(r.PathValue("leadId"))
	version, hasVersion := parseIfMatch(r)
	if err != nil || !hasVersion {
		s.writeError(w, r, http.StatusPreconditionRequired, "version_required", "If-Match lead version is required", nil)
		return
	}
	var req updateLeadRequest
	if err := decodeJSON(w, r, 64*1024, &req); err != nil || strings.TrimSpace(req.Name) == "" || strings.TrimSpace(req.Phone) == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid lead data", nil)
		return
	}
	var officeID uuid.UUID
	var currentAssignedTo *uuid.UUID
	var currentBudget *float64
	var currentBudgetCurrency string
	var currentBudgetRateSetID *uuid.UUID
	if err := s.pool.QueryRow(r.Context(), `
		select office_id, assigned_to, estimated_budget, estimated_budget_currency, estimated_budget_rate_set_id
		from public.leads
		where id=$1 and archived_at is null
	`, leadID).Scan(&officeID, &currentAssignedTo, &currentBudget, &currentBudgetCurrency, &currentBudgetRateSetID); err != nil {
		s.writeError(w, r, http.StatusNotFound, "lead_not_found", "Lead not found", nil)
		return
	}
	if req.EstimatedBudget != nil && *req.EstimatedBudget < 0 {
		s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid lead data", map[string]string{
			"estimatedBudget": "Estimated budget must not be negative",
		})
		return
	}
	budgetCurrency := currentBudgetCurrency
	if req.EstimatedBudgetCurrency != nil {
		var valid bool
		budgetCurrency, valid = normalizeCurrency(*req.EstimatedBudgetCurrency)
		if !valid {
			s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid lead data", map[string]string{
				"estimatedBudgetCurrency": "Must be UAH, USD, EUR, or PLN",
			})
			return
		}
	}
	if req.Channel != nil && !isLeadChannel(*req.Channel) {
		s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid lead data", map[string]string{
			"channel": "Must be referral, phone, office, website, meta_ads, google_ads, or other",
		})
		return
	}
	if !actor.CanEditLead(officeID) {
		s.writeError(w, r, http.StatusForbidden, "lead_edit_forbidden", "Lead editing is not allowed", nil)
		return
	}
	// G4 (D9, 2026-09-25): any actor who can edit the lead may now set assignedToId, not only
	// super admin. Super admin keeps its exact previous behaviour (no office-membership check).
	assignedTo, parseErr := resolveAssignedToID(req.AssignedToID, actor.IsSuperAdmin(), currentAssignedTo)
	if parseErr != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid assigned manager", nil)
		return
	}
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "lead_update_failed", "Could not update lead", nil)
		return
	}
	defer tx.Rollback(r.Context())
	if requiresLeadAssigneeCheck(actor.IsSuperAdmin(), currentAssignedTo, assignedTo) {
		if err := validateLeadAssignee(r, tx, *assignedTo, officeID); err != nil {
			if errors.Is(err, errCommentAssigneeInvalid) {
				s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid lead data", map[string]string{
					"assignedToId": "Must be an active member of the lead's office",
				})
				return
			}
			s.writeError(w, r, http.StatusInternalServerError, "lead_update_failed", "Could not verify assigned manager", nil)
			return
		}
	}
	budgetRateSetID := currentBudgetRateSetID
	budgetChanged := !optionalFloatEqual(currentBudget, req.EstimatedBudget) || budgetCurrency != currentBudgetCurrency
	if budgetChanged {
		budgetRateSetID = nil
		if req.EstimatedBudget != nil {
			rates, rateErr := loadCurrencyRateSetAt(r.Context(), tx, time.Now().UTC())
			if rateErr != nil {
				s.writeError(w, r, http.StatusInternalServerError, "lead_update_failed", "Could not load currency rates", nil)
				return
			}
			budgetRateSetID = &rates.ID
		}
	}
	var nextVersion int64
	err = tx.QueryRow(r.Context(), `
		update public.leads set name=$3, phone=$4, email=$5, city_region=$6,
		product_interest=$7, estimated_budget=$8, estimated_budget_currency=$9,
		estimated_budget_rate_set_id=$10, order_comment=$11, assigned_to=$12,
		channel=coalesce($13::text, channel),
		updated_at=now(), version=version+1
		where id=$1 and version=$2 and archived_at is null
		returning version
	`, leadID, version, strings.TrimSpace(req.Name), strings.TrimSpace(req.Phone), cleanPtr(req.Email), clean(req.CityRegion), clean(req.ProductInterest), req.EstimatedBudget, budgetCurrency, budgetRateSetID, clean(req.InitialMessage), assignedTo, req.Channel).Scan(&nextVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		s.writeError(w, r, http.StatusConflict, "version_conflict", "Lead was changed by another user", nil)
		return
	}
	if err == nil && len(req.EditedFields) > 0 {
		_, err = tx.Exec(r.Context(), `insert into public.lead_events (lead_id,actor_id,event_type,new_value) values ($1,$2,'lead_edited',$3)`, leadID, actor.ID, map[string]any{"fields": req.EditedFields, "edited_by_name": actor.DisplayName})
	}
	if err == nil {
		err = tx.Commit(r.Context())
	}
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "lead_update_failed", "Could not update lead", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"version": nextVersion})
}

func optionalFloatEqual(left, right *float64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

type eventUpdateRequest struct {
	Comment      string            `json:"comment"`
	AssigneeIDs  *[]uuid.UUID      `json:"assigneeIds,omitempty"`
	Translations map[string]string `json:"translations,omitempty"`
}

type officeWorkHistoryValue struct {
	AppointmentID string `json:"appointment_id"`
}

const deleteOfficeWorkAppointmentForHistoryEvent = `
	delete from public.lead_showroom_visits
	where id=$1 and lead_id=$2 and kind='office_work'
`

func linkedOfficeWorkAppointmentID(eventType string, newValue json.RawMessage) (uuid.UUID, bool, error) {
	if eventType != "office_work_scheduled" && eventType != "office_work_updated" {
		return uuid.Nil, false, nil
	}
	var value officeWorkHistoryValue
	if err := json.Unmarshal(newValue, &value); err != nil {
		return uuid.Nil, true, fmt.Errorf("decode office work history value: %w", err)
	}
	appointmentID, err := uuid.Parse(strings.TrimSpace(value.AppointmentID))
	if err != nil {
		return uuid.Nil, true, fmt.Errorf("parse office work appointment id: %w", err)
	}
	return appointmentID, true, nil
}

func (s *Server) authorizeLeadEventMutation(w http.ResponseWriter, r *http.Request, leadID, eventID uuid.UUID) (Actor, bool) {
	actor, ok := actorFromContext(r.Context())
	if !ok {
		s.writeError(w, r, http.StatusUnauthorized, "unauthorized", "Authentication required", nil)
		return Actor{}, false
	}
	var officeID uuid.UUID
	var eventActorID *uuid.UUID
	err := s.pool.QueryRow(r.Context(), `
		select l.office_id, e.actor_id
		from public.lead_events e
		join public.leads l on l.id = e.lead_id
		where e.id=$1 and e.lead_id=$2 and l.archived_at is null
	`, eventID, leadID).Scan(&officeID, &eventActorID)
	if err != nil {
		s.writeError(w, r, http.StatusNotFound, "event_not_found", "History event not found", nil)
		return Actor{}, false
	}
	authorID := uuid.Nil
	if eventActorID != nil {
		authorID = *eventActorID
	}
	if !actor.CanMutateLeadEvent(officeID, authorID) {
		s.writeError(w, r, http.StatusForbidden, "event_mutate_forbidden", "History event mutation is not allowed", nil)
		return Actor{}, false
	}
	return actor, true
}

func (s *Server) handleUpdateEvent(w http.ResponseWriter, r *http.Request) {
	leadID, leadErr := uuid.Parse(r.PathValue("leadId"))
	eventID, eventErr := uuid.Parse(r.PathValue("eventId"))
	var req eventUpdateRequest
	if leadErr != nil || eventErr != nil || decodeJSON(w, r, 32*1024, &req) != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid history event", nil)
		return
	}
	actor, ok := s.authorizeLeadEventMutation(w, r, leadID, eventID)
	if !ok {
		return
	}
	var eventType string
	if err := s.pool.QueryRow(r.Context(), `select event_type from public.lead_events where id=$1 and lead_id=$2`, eventID, leadID).Scan(&eventType); err != nil {
		s.writeError(w, r, http.StatusNotFound, "event_not_found", "History event not found", nil)
		return
	}
	if eventType == activityQuestion {
		s.handleUpdateLeadQuestion(w, r, actor, leadID, eventID, req)
		return
	}
	if req.AssigneeIDs != nil || len(req.Translations) > 0 {
		s.writeError(w, r, http.StatusBadRequest, "validation_error", "Question fields are only valid for question events", nil)
		return
	}
	editedByName := ""
	if actor.DisplayName != nil {
		editedByName = *actor.DisplayName
	}
	command, err := s.pool.Exec(r.Context(), `
		update public.lead_events
		set comment=nullif(trim($3),''),
		    comment_translation_en=null,
		    comment_translation_source_lang=null,
		    comment_translated_at=null,
		    new_value = coalesce(new_value, '{}'::jsonb) || jsonb_build_object(
		      'edit_audit', jsonb_build_object(
		        'fields', jsonb_build_array('message'),
		        'edited_at', now(),
		        'edited_by', $4::text,
		        'edited_by_name', $5::text))
		where id=$1 and lead_id=$2
	`, eventID, leadID, req.Comment, actor.ID.String(), editedByName)
	if err != nil || command.RowsAffected() == 0 {
		s.writeError(w, r, http.StatusNotFound, "event_not_found", "History event not found", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"changedFields": []string{"message"}})
}

func (s *Server) handleDeleteEvent(w http.ResponseWriter, r *http.Request) {
	leadID, leadErr := uuid.Parse(r.PathValue("leadId"))
	eventID, eventErr := uuid.Parse(r.PathValue("eventId"))
	if leadErr != nil || eventErr != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid history event", nil)
		return
	}
	if _, ok := s.authorizeLeadEventMutation(w, r, leadID, eventID); !ok {
		return
	}
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "event_delete_failed", "Could not delete history event", nil)
		return
	}
	defer tx.Rollback(r.Context())

	var eventType string
	var newValue json.RawMessage
	err = tx.QueryRow(r.Context(), `
		select event_type, new_value
		from public.lead_events
		where id=$1 and lead_id=$2
		for update
	`, eventID, leadID).Scan(&eventType, &newValue)
	if errors.Is(err, pgx.ErrNoRows) {
		s.writeError(w, r, http.StatusNotFound, "event_not_found", "History event not found", nil)
		return
	}
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "event_delete_failed", "Could not delete history event", nil)
		return
	}

	appointmentID, linkedOfficeWork, err := linkedOfficeWorkAppointmentID(eventType, newValue)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "event_delete_failed", "Could not delete linked office work", nil)
		return
	}
	if linkedOfficeWork {
		if _, err := tx.Exec(r.Context(), deleteOfficeWorkAppointmentForHistoryEvent, appointmentID, leadID); err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "event_delete_failed", "Could not delete linked office work", nil)
			return
		}
	}

	command, err := tx.Exec(r.Context(), `
		delete from public.lead_events where id=$1 and lead_id=$2
	`, eventID, leadID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "event_delete_failed", "Could not delete history event", nil)
		return
	}
	if command.RowsAffected() == 0 {
		s.writeError(w, r, http.StatusNotFound, "event_not_found", "History event not found", nil)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "event_delete_failed", "Could not delete history event", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleArchiveLead(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	leadID, err := uuid.Parse(r.PathValue("leadId"))
	if err != nil || !requireIdempotencyKey(s, w, r) {
		if err != nil {
			s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid lead id", nil)
		}
		return
	}
	var officeID uuid.UUID
	if err := s.pool.QueryRow(r.Context(), `select office_id from public.leads where id=$1`, leadID).Scan(&officeID); err != nil {
		s.writeError(w, r, http.StatusNotFound, "lead_not_found", "Lead not found", nil)
		return
	}
	if !actor.CanArchiveLead(officeID) {
		s.writeError(w, r, http.StatusForbidden, "archive_forbidden", "Lead archiving is not allowed", nil)
		return
	}
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "archive_failed", "Could not archive lead", nil)
		return
	}
	defer tx.Rollback(r.Context())
	if err := cancelScheduledAppointmentsForLead(r.Context(), tx, actor.ID, leadID); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "archive_failed", "Could not archive lead", nil)
		return
	}
	var changed bool
	err = tx.QueryRow(r.Context(), `with changed as (update public.leads set archived_at=now(),archived_by=$2,version=version+1,updated_at=now() where id=$1 and archived_at is null returning 1) select exists(select 1 from changed)`, leadID, actor.ID).Scan(&changed)
	if err == nil && changed {
		_, err = tx.Exec(r.Context(), `insert into public.lead_events (lead_id,actor_id,event_type,new_value) values ($1,$2,'archived',jsonb_build_object('archived',true))`, leadID, actor.ID)
	}
	if err == nil {
		err = tx.Commit(r.Context())
	}
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "archive_failed", "Could not archive lead", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"archived": true})
}

func (s *Server) handleRestoreLead(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	if !actor.IsSuperAdmin() {
		s.writeError(w, r, http.StatusForbidden, "restore_forbidden", "Only super admin can restore leads", nil)
		return
	}
	leadID, err := uuid.Parse(r.PathValue("leadId"))
	if err != nil || !requireIdempotencyKey(s, w, r) {
		if err != nil {
			s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid lead id", nil)
		}
		return
	}
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "restore_failed", "Could not restore lead", nil)
		return
	}
	defer tx.Rollback(r.Context())
	result, err := tx.Exec(r.Context(), `update public.leads set archived_at=null,archived_by=null,version=version+1,updated_at=now() where id=$1 and archived_at is not null`, leadID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "restore_failed", "Could not restore lead", nil)
		return
	}
	if result.RowsAffected() > 0 {
		_, err = tx.Exec(r.Context(), `insert into public.lead_events (lead_id,actor_id,event_type,new_value) values ($1,$2,'restored',jsonb_build_object('archived',false))`, leadID, actor.ID)
	}
	if err == nil {
		err = tx.Commit(r.Context())
	}
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "restore_failed", "Could not restore lead", nil)
		return
	}
	if result.RowsAffected() == 0 {
		var exists bool
		_ = s.pool.QueryRow(r.Context(), `select exists(select 1 from public.leads where id=$1)`, leadID).Scan(&exists)
		if !exists {
			s.writeError(w, r, http.StatusNotFound, "lead_not_found", "Lead not found", nil)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"restored": true})
}

func (s *Server) handleDeleteLead(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	if !actor.IsSuperAdmin() {
		s.writeError(w, r, http.StatusForbidden, "delete_forbidden", "Only super admin can permanently delete leads", nil)
		return
	}
	leadID, err := uuid.Parse(r.PathValue("leadId"))
	if err != nil || !requireIdempotencyKey(s, w, r) {
		if err != nil {
			s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid lead id", nil)
		}
		return
	}

	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "delete_failed", "Could not delete lead", nil)
		return
	}
	defer tx.Rollback(r.Context())

	// Super admin may delete any lead, archived or not.
	err = tx.QueryRow(r.Context(), `select 1 from public.leads where id=$1 for update`, leadID).Scan(new(int))
	if errors.Is(err, pgx.ErrNoRows) {
		s.writeError(w, r, http.StatusNotFound, "lead_not_found", "Lead not found", nil)
		return
	}
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "delete_failed", "Could not delete lead", nil)
		return
	}
	if _, err := tx.Exec(r.Context(), `update public.leads set converted_project_id=null where id=$1`, leadID); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "delete_failed", "Could not delete lead", nil)
		return
	}
	if _, err := tx.Exec(r.Context(), `delete from public.projects where lead_id=$1`, leadID); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "delete_failed", "Could not delete lead", nil)
		return
	}
	if _, err := tx.Exec(r.Context(), `delete from public.leads where id=$1`, leadID); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "delete_failed", "Could not delete lead", nil)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "delete_failed", "Could not delete lead", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func requireIdempotencyKey(s *Server, w http.ResponseWriter, r *http.Request) bool {
	if strings.TrimSpace(r.Header.Get("Idempotency-Key")) == "" {
		s.writeError(w, r, http.StatusBadRequest, "idempotency_key_required", "Idempotency-Key header is required", nil)
		return false
	}
	return true
}

func createSource(source string) (string, string) {
	switch source {
	case "facebook":
		return "meta_lead_ads", "facebook"
	case "google":
		return "google_ads", "google"
	case "website", "promo_expo", "other":
		return "manual", source
	default:
		return "manual", "manual"
	}
}

func clean(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

func cleanPtr(value *string) *string {
	if value == nil {
		return nil
	}
	return clean(*value)
}
