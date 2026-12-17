package crmapi

// Finance portal — access granted in the CRM Accounts admin (F-D12). Super admin only.
//   PUT    /v1/users/{userId}/finance-access {role: basic|manager}
//   DELETE /v1/users/{userId}/finance-access
// Every change is written to fin_access_log.

import (
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
)

type finAccessRequest struct {
	Role string `json:"role"`
}

func (s *Server) handlePutFinanceAccess(w http.ResponseWriter, r *http.Request) {
	if !s.requireSuperAdmin(w, r) {
		return
	}
	actor, _ := actorFromContext(r.Context())
	userID, ok := finUUIDParam(r, "userId")
	if !ok {
		s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid user id", nil)
		return
	}
	var req finAccessRequest
	if err := decodeJSON(w, r, 4*1024, &req); err != nil || (req.Role != finRoleBasic && req.Role != finRoleManager) {
		s.finInvalid(w, r, map[string]string{"role": "basic or manager"})
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	defer tx.Rollback(ctx)
	var profileRole string
	err = tx.QueryRow(ctx, `select role::text from public.profiles where id = $1`, userID).Scan(&profileRole)
	if errors.Is(err, pgx.ErrNoRows) {
		s.writeError(w, r, http.StatusNotFound, "user_not_found", "User not found", nil)
		return
	}
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	if profileRole == "super_admin" {
		s.finInvalid(w, r, map[string]string{"role": "Super admins always have full Finance access"})
		return
	}
	var previous *string
	if err := tx.QueryRow(ctx, `select role from public.fin_members where profile_id = $1 for update`, userID).Scan(&previous); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.finFail(w, r, err)
		return
	}
	if previous == nil || *previous != req.Role {
		if _, err := tx.Exec(ctx, `
			insert into public.fin_members (profile_id, role, granted_by) values ($1, $2, $3)
			on conflict (profile_id) do update set role = excluded.role, updated_at = now()
		`, userID, req.Role, actor.ID); err != nil {
			s.finFail(w, r, err)
			return
		}
		action := "grant"
		if previous != nil {
			action = "change_role"
		}
		if _, err := tx.Exec(ctx, `insert into public.fin_access_log (profile_id, action, role, changed_by) values ($1, $2, $3, $4)`,
			userID, action, req.Role, actor.ID); err != nil {
			s.finFail(w, r, err)
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		s.finFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"userId": userID, "financeRole": req.Role})
}

func (s *Server) handleDeleteFinanceAccess(w http.ResponseWriter, r *http.Request) {
	if !s.requireSuperAdmin(w, r) {
		return
	}
	actor, _ := actorFromContext(r.Context())
	userID, ok := finUUIDParam(r, "userId")
	if !ok {
		s.writeError(w, r, http.StatusBadRequest, "validation_error", "Invalid user id", nil)
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `delete from public.fin_members where profile_id = $1`, userID)
	if err != nil {
		s.finFail(w, r, err)
		return
	}
	if tag.RowsAffected() > 0 {
		if _, err := tx.Exec(ctx, `insert into public.fin_access_log (profile_id, action, changed_by) values ($1, 'revoke', $2)`, userID, actor.ID); err != nil {
			s.finFail(w, r, err)
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		s.finFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"userId": userID, "financeRole": nil})
}
