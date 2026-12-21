package crmapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	platformauth "github.com/dzebovski/kolss-platform-api/internal/auth"
	"github.com/dzebovski/kolss-platform-api/internal/metaleads"
	"github.com/dzebovski/kolss-platform-api/internal/notifications"
	"github.com/dzebovski/kolss-platform-api/internal/storage"
)

type Options struct {
	Pool              *pgxpool.Pool
	Verifier          *platformauth.Verifier
	AllowedOrigins    []string
	SupabaseURL       string
	SupabaseSecretKey string
	CRMSiteURLPublic  string
	Outbox            notifications.Outbox
	NotificationWaker notifications.Waker
	Storage           storage.ObjectStorage
	Translator        Translator
	Logger            *slog.Logger
	MetaIntegration   *metaleads.Integration
}

type Server struct {
	pool              *pgxpool.Pool
	verifier          *platformauth.Verifier
	allowedOrigins    map[string]struct{}
	supabaseURL       string
	supabaseSecretKey string
	crmSiteURLPublic  string
	outbox            notifications.Outbox
	notificationWaker notifications.Waker
	storage           storage.ObjectStorage
	translator        Translator
	logger            *slog.Logger
	metaIntegration   *metaleads.Integration
}

func New(opts Options) *Server {
	origins := make(map[string]struct{}, len(opts.AllowedOrigins))
	for _, origin := range opts.AllowedOrigins {
		origins[strings.TrimSpace(origin)] = struct{}{}
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{
		pool:              opts.Pool,
		verifier:          opts.Verifier,
		allowedOrigins:    origins,
		supabaseURL:       strings.TrimRight(opts.SupabaseURL, "/"),
		supabaseSecretKey: opts.SupabaseSecretKey,
		crmSiteURLPublic:  strings.TrimRight(opts.CRMSiteURLPublic, "/"),
		outbox:            opts.Outbox,
		notificationWaker: opts.NotificationWaker,
		storage:           opts.Storage,
		translator:        opts.Translator,
		logger:            logger,
		metaIntegration:   opts.MetaIntegration,
	}
}

func (s *Server) Handler() http.Handler {
	router := chi.NewRouter()
	s.RegisterRoutes(router)
	return router
}

func (s *Server) RegisterRoutes(router chi.Router) {
	router.Group(func(r chi.Router) {
		r.Use(s.BaseMiddleware)
		r.Use(s.recoverPanic)
		if s.metaIntegration != nil {
			r.Get("/v1/integrations/meta/webhook", s.metaIntegration.VerifyWebhook)
			r.Post("/v1/integrations/meta/webhook", s.metaIntegration.ReceiveWebhook)
		}

		r.Group(func(r chi.Router) {
			r.Use(s.AuthMiddleware)
			r.Get("/v1/me", s.handleMe)
			r.Get("/v1/offices", s.handleOffices)
			r.Get("/v1/loss-reasons", s.handleLossReasons)
			r.Get("/v1/leads", s.handleListLeads)
			r.Get("/v1/leads/facets", s.handleLeadFacets)
			r.Post("/v1/leads", s.handleCreateLead)
			r.Get("/v1/leads/{leadId}", s.handleGetLead)
			r.Patch("/v1/leads/{leadId}", s.handleUpdateLead)
			r.Patch("/v1/leads/{leadId}/info", s.handleUpdateLeadInfo)
			r.Put("/v1/leads/{leadId}/markers/{kind}", s.handleSetLeadMarker)
			r.Delete("/v1/leads/{leadId}/markers/{kind}", s.handleDeleteLeadMarker)
			r.Put("/v1/leads/{leadId}/reactions/{kind}", s.handleSetLeadReaction)
			r.Delete("/v1/leads/{leadId}/reactions/{kind}", s.handleDeleteLeadReaction)
			r.Patch("/v1/leads/{leadId}/events/{eventId}", s.handleUpdateEvent)
			r.Delete("/v1/leads/{leadId}/events/{eventId}", s.handleDeleteEvent)
			r.Patch("/v1/leads/{leadId}/events/{eventId}/correction", s.handleCorrectEvent)
			r.Post("/v1/leads/{leadId}/events/{eventId}/translate", s.handleTranslateEvent)
			r.Post("/v1/leads/{leadId}/events/{eventId}/answer", s.handleAnswerLeadQuestion)
			r.Patch("/v1/leads/{leadId}/events/{eventId}/answer", s.handleUpdateLeadQuestionAnswer)
			r.Post("/v1/leads/{leadId}/events/{eventId}/answer/translate", s.handleTranslateLeadQuestionAnswer)
			r.Post("/v1/translate", s.handleTranslateText)
			r.Post("/v1/leads/{leadId}/archive", s.handleArchiveLead)
			r.Post("/v1/leads/{leadId}/restore", s.handleRestoreLead)
			r.Post("/v1/leads/{leadId}/delete", s.handleDeleteLead)
			r.Post("/v1/leads/{leadId}/duplicate", s.handleMarkLeadDuplicate)
			r.Post("/v1/leads/{leadId}/activities", s.handleLeadActivity)
			r.Post("/v1/leads/{leadId}/actions/{action}", s.handleDeprecatedLeadAction)
			r.Get("/v1/appointments", s.handleListAppointments)
			r.Post("/v1/appointments", s.handleCreateAppointment)
			r.Patch("/v1/appointments/{appointmentId}", s.handleUpdateAppointment)
			r.Get("/v1/tasks", s.handleListTasks)
			r.Get("/v1/tasks/counts", s.handleTaskCounts)
			r.Post("/v1/tasks", s.handleCreateTask)
			r.Get("/v1/tasks/{taskId}", s.handleGetTask)
			r.Patch("/v1/tasks/{taskId}", s.handleUpdateTask)
			r.Get("/v1/task-lists", s.handleListTaskLists)
			r.Post("/v1/task-lists", s.handleCreateTaskList)
			r.Get("/v1/task-lists/{listId}", s.handleGetTaskList)
			r.Patch("/v1/task-lists/{listId}", s.handleUpdateTaskList)
			r.Get("/v1/users", s.handleListUsers)
			r.Get("/v1/managers", s.handleListManagers)
			r.Post("/v1/users", s.handleCreateUser)
			r.Get("/v1/users/{userId}", s.handleGetUser)
			r.Patch("/v1/users/{userId}", s.handleUpdateUser)
			r.Post("/v1/users/{userId}/deactivate", s.handleDeactivateUser)
			r.Post("/v1/users/{userId}/reactivate", s.handleReactivateUser)
			r.Post("/v1/users/{userId}/delete", s.handleDeleteUser)
			r.Get("/v1/dashboard/overview", s.handleDashboardOverview)
			r.Get("/v1/dashboard/manager-tasks", s.handleDashboardManagerTasks)
			r.Get("/v1/reports/leads", s.handleLeadReport)
			r.Get("/v1/reports/sales-funnel", s.handleSalesFunnelReport)
			r.Get("/v1/settings/currency-rates", s.handleGetCurrencyRates)
			r.Put("/v1/settings/currency-rates", s.handleUpdateCurrencyRates)
			r.Get("/v1/files/{fileId}/download-url", s.handleFileDownloadURL)
			r.Post("/v1/leads/{leadId}/documents/uploads", s.handleCreateDocumentUpload)
			r.Get("/v1/leads/{leadId}/documents", s.handleListDocuments)
			r.Post("/v1/leads/{leadId}/documents", s.handleConfirmDocument)
			r.Post("/v1/leads/{leadId}/project", s.handleCreateProject)
			r.Get("/v1/projects", s.handleListProjects)
			r.Get("/v1/projects/facets", s.handleProjectFacets)
			r.Get("/v1/projects/board", s.handleProjectBoard)
			r.Get("/v1/projects/{projectId}", s.handleGetProject)
			r.Patch("/v1/projects/{projectId}", s.handleUpdateProjectDetails)
			r.Patch("/v1/projects/{projectId}/lead-info", s.handleUpdateProjectLeadInfo)
			r.Put("/v1/projects/{projectId}/estimate", s.handleUpdateProjectEstimate)
			r.Post("/v1/projects/{projectId}/comments", s.handleAddProjectComment)
			r.Patch("/v1/projects/{projectId}/comments/{eventId}", s.handleUpdateProjectComment)
			r.Get("/v1/projects/{projectId}/timeline", s.handleListProjectTimeline)
			r.Get("/v1/projects/{projectId}/activities", s.handleListProjectActivities)
			r.Post("/v1/projects/{projectId}/status", s.handleChangeProjectStatus)
			r.Post("/v1/projects/{projectId}/cancel", s.handleCancelProject)
			r.Post("/v1/projects/{projectId}/restore", s.handleRestoreProject)
			r.Post("/v1/projects/{projectId}/finish", s.handleFinishProject)
			r.Post("/v1/projects/{projectId}/payments", s.handleAddProjectPayment)
			r.Patch("/v1/projects/{projectId}/payments/{paymentId}", s.handleUpdateProjectPayment)
			r.Delete("/v1/projects/{projectId}/payments/{paymentId}", s.handleDeleteProjectPayment)
			r.Post("/v1/projects/{projectId}/files/uploads", s.handleCreateProjectFileUpload)
			r.Post("/v1/projects/{projectId}/files", s.handleConfirmProjectDocument)
			r.Delete("/v1/projects/{projectId}/files/{fileId}", s.handleDeleteProjectDocument)
			r.Get("/v1/clients", s.handleListClients)
			r.Get("/v1/clients/facets", s.handleClientFacets)
			r.Get("/v1/clients/match", s.handleMatchClient)
			r.Get("/v1/clients/{clientId}", s.handleGetClient)
			r.Patch("/v1/clients/{clientId}", s.handleUpdateClient)
			r.Post("/v1/clients/{clientId}/merge", s.handleMergeClients)
			// HR portal (HB4)
			r.Get("/v1/hr/me", s.handleHRMe)
			r.Get("/v1/hr/calendar", s.handleHRCalendar)
			r.Get("/v1/hr/entries", s.handleHREntries)
			r.Post("/v1/hr/absences", s.handleHRCreateAbsence)
			r.Patch("/v1/hr/absences/{absenceId}", s.handleHRUpdateAbsence)
			r.Delete("/v1/hr/absences/{absenceId}", s.handleHRDeleteAbsence)
			r.Put("/v1/hr/shifts", s.handleHRPutShifts)
			r.Delete("/v1/hr/shifts/{shiftId}", s.handleHRDeleteShift)
			r.Get("/v1/hr/employees", s.handleHRTeam)
			r.Post("/v1/hr/employees", s.handleHRCreateEmployee)
			r.Get("/v1/hr/accounts", s.handleHRAccounts)
			r.Get("/v1/hr/employees/{employeeId}", s.handleHRGetEmployee)
			r.Patch("/v1/hr/employees/{employeeId}", s.handleHRUpdateEmployee)
			r.Get("/v1/hr/employees/{employeeId}/patterns", s.handleHRListPatterns)
			r.Post("/v1/hr/employees/{employeeId}/patterns", s.handleHRCreatePattern)
			r.Put("/v1/hr/employees/{employeeId}/leave-limits/{year}", s.handleHRPutLeaveLimit)
			r.Get("/v1/hr/settings/{officeId}", s.handleHRGetSettings)
			r.Put("/v1/hr/settings/{officeId}", s.handleHRPutSettings)
			r.Get("/v1/hr/holidays", s.handleHRListHolidays)
			r.Post("/v1/hr/holidays", s.handleHRCreateHoliday)
			r.Patch("/v1/hr/holidays/{holidayId}", s.handleHRUpdateHoliday)
			r.Delete("/v1/hr/holidays/{holidayId}", s.handleHRDeleteHoliday)
			r.Get("/v1/hr/reports", s.handleHRReport)
			r.Get("/v1/hr/reports/export", s.handleHRReportExport)
			// Finance portal (FB0)
			r.Put("/v1/users/{userId}/finance-access", s.handlePutFinanceAccess)
			r.Delete("/v1/users/{userId}/finance-access", s.handleDeleteFinanceAccess)
			r.Get("/v1/finance/overview", s.handleFinOverview)
			r.Get("/v1/finance/lookups", s.handleFinLookups)
			r.Get("/v1/finance/entries", s.handleFinListEntries)
			r.Post("/v1/finance/entries", s.handleFinCreateEntry)
			r.Post("/v1/finance/entries/bulk", s.handleFinBulkEntries)
			r.Get("/v1/finance/entries/{entryId}", s.handleFinGetEntry)
			r.Patch("/v1/finance/entries/{entryId}", s.handleFinUpdateEntry)
			r.Delete("/v1/finance/entries/{entryId}", s.handleFinDeleteEntry)
			r.Post("/v1/finance/files", s.handleFinCreateFile)
			r.Post("/v1/finance/files/{fileId}/confirm", s.handleFinConfirmFile)
			r.Get("/v1/finance/files/{fileId}/download-url", s.handleFinFileDownloadURL)
			r.Delete("/v1/finance/files/{fileId}", s.handleFinDeleteFile)
			r.Get("/v1/finance/projects", s.handleFinListProjects)
			r.Get("/v1/finance/projects/{projectId}/suggestions", s.handleFinProjectSuggestions)
			r.Put("/v1/finance/projects/{projectId}/suggestions/skips", s.handleFinProjectSuggestionSkips)
			r.Get("/v1/finance/crm-leads", s.handleFinCrmLeads)
			r.Post("/v1/finance/projects", s.handleFinCreateProject)
			r.Get("/v1/finance/projects/{projectId}", s.handleFinGetProject)
			r.Patch("/v1/finance/projects/{projectId}", s.handleFinUpdateProject)
			r.Post("/v1/finance/projects/{projectId}/lines", s.handleFinCreateProjectLine)
			r.Patch("/v1/finance/projects/{projectId}/lines/{lineId}", s.handleFinUpdateProjectLine)
			r.Delete("/v1/finance/projects/{projectId}/lines/{lineId}", s.handleFinDeleteProjectLine)
			r.Get("/v1/finance/reports/{kind}", s.handleFinReport)
			r.Post("/v1/finance/imports/preview", s.handleFinImportPreview)
			r.Get("/v1/finance/imports", s.handleFinListImports)
			r.Post("/v1/finance/imports", s.handleFinImportCommit)
			r.Post("/v1/finance/imports/{importId}/undo", s.handleFinUndoImport)
			r.Get("/v1/finance/categories", s.handleFinListCategories)
			r.Post("/v1/finance/categories", s.handleFinCreateCategory)
			r.Patch("/v1/finance/categories/{categoryId}", s.handleFinUpdateCategory)
			r.Get("/v1/finance/people", s.handleFinListPeople)
			r.Post("/v1/finance/people", s.handleFinCreatePerson)
			r.Patch("/v1/finance/people/{personId}", s.handleFinUpdatePerson)
			r.Get("/v1/finance/month-closes", s.handleFinListMonthCloses)
			r.Post("/v1/finance/month-closes/{month}/close", s.handleFinCloseMonth)
			r.Post("/v1/finance/month-closes/{month}/reopen", s.handleFinReopenMonth)
			r.Post("/v1/finance/cash-count", s.handleFinCashCount)
			r.Get("/v1/finance/settings", s.handleFinGetSettings)
			r.Put("/v1/finance/settings", s.handleFinPutSettings)
		})

		for _, pattern := range crmCORSRoutePatterns {
			r.Options(pattern, s.handleOptions)
		}
	})
}

func (s *Server) recoverPanic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				if recovered == http.ErrAbortHandler {
					panic(recovered)
				}
				s.logger.Error(
					"crm api panic recovered",
					"panic", recovered,
					"request_id", requestID(r.Context()),
					"path", r.URL.Path,
					"stack", string(debug.Stack()),
				)
				if r.Header.Get("Connection") != "Upgrade" {
					writeJSON(w, http.StatusInternalServerError, errorResponse{
						Code:      "internal_error",
						Message:   "Internal server error",
						RequestID: requestID(r.Context()),
					})
				}
			}
		}()
		next.ServeHTTP(w, r)
	})
}

var crmCORSRoutePatterns = []string{
	"/v1/me",
	"/v1/offices",
	"/v1/loss-reasons",
	"/v1/leads",
	"/v1/leads/facets",
	"/v1/leads/{leadId}",
	"/v1/leads/{leadId}/info",
	"/v1/leads/{leadId}/markers/{kind}",
	"/v1/leads/{leadId}/reactions/{kind}",
	"/v1/leads/{leadId}/events/{eventId}",
	"/v1/leads/{leadId}/events/{eventId}/correction",
	"/v1/leads/{leadId}/events/{eventId}/translate",
	"/v1/leads/{leadId}/events/{eventId}/answer",
	"/v1/leads/{leadId}/events/{eventId}/answer/translate",
	"/v1/translate",
	"/v1/leads/{leadId}/archive",
	"/v1/leads/{leadId}/restore",
	"/v1/leads/{leadId}/delete",
	"/v1/leads/{leadId}/duplicate",
	"/v1/leads/{leadId}/activities",
	"/v1/leads/{leadId}/actions/{action}",
	"/v1/appointments",
	"/v1/appointments/{appointmentId}",
	"/v1/tasks",
	"/v1/tasks/counts",
	"/v1/tasks/{taskId}",
	"/v1/task-lists",
	"/v1/task-lists/{listId}",
	"/v1/users",
	"/v1/managers",
	"/v1/users/{userId}",
	"/v1/users/{userId}/deactivate",
	"/v1/users/{userId}/reactivate",
	"/v1/users/{userId}/delete",
	"/v1/dashboard/overview",
	"/v1/dashboard/manager-tasks",
	"/v1/reports/leads",
	"/v1/reports/sales-funnel",
	"/v1/settings/currency-rates",
	"/v1/files/{fileId}/download-url",
	"/v1/leads/{leadId}/documents/uploads",
	"/v1/leads/{leadId}/documents",
	"/v1/leads/{leadId}/project",
	"/v1/projects",
	"/v1/projects/facets",
	"/v1/projects/board",
	"/v1/projects/{projectId}",
	"/v1/projects/{projectId}/lead-info",
	"/v1/projects/{projectId}/estimate",
	"/v1/projects/{projectId}/comments",
	"/v1/projects/{projectId}/comments/{eventId}",
	"/v1/projects/{projectId}/timeline",
	"/v1/projects/{projectId}/activities",
	"/v1/projects/{projectId}/status",
	"/v1/projects/{projectId}/cancel",
	"/v1/projects/{projectId}/restore",
	"/v1/projects/{projectId}/finish",
	"/v1/projects/{projectId}/payments",
	"/v1/projects/{projectId}/payments/{paymentId}",
	"/v1/projects/{projectId}/files/uploads",
	"/v1/projects/{projectId}/files",
	"/v1/projects/{projectId}/files/{fileId}",
	"/v1/clients",
	"/v1/clients/facets",
	"/v1/clients/match",
	"/v1/clients/{clientId}",
	"/v1/clients/{clientId}/merge",
	"/v1/hr/me",
	"/v1/hr/calendar",
	"/v1/hr/entries",
	"/v1/hr/absences",
	"/v1/hr/absences/{absenceId}",
	"/v1/hr/shifts",
	"/v1/hr/shifts/{shiftId}",
	"/v1/hr/employees",
	"/v1/hr/accounts",
	"/v1/hr/employees/{employeeId}",
	"/v1/hr/employees/{employeeId}/patterns",
	"/v1/hr/employees/{employeeId}/leave-limits/{year}",
	"/v1/hr/settings/{officeId}",
	"/v1/hr/holidays",
	"/v1/hr/holidays/{holidayId}",
	"/v1/hr/reports",
	"/v1/hr/reports/export",
	"/v1/users/{userId}/finance-access",
	"/v1/finance/overview",
	"/v1/finance/lookups",
	"/v1/finance/entries",
	"/v1/finance/entries/bulk",
	"/v1/finance/entries/{entryId}",
	"/v1/finance/files",
	"/v1/finance/files/{fileId}",
	"/v1/finance/files/{fileId}/confirm",
	"/v1/finance/files/{fileId}/download-url",
	"/v1/finance/projects",
	"/v1/finance/projects/{projectId}",
	"/v1/finance/projects/{projectId}/suggestions",
	"/v1/finance/projects/{projectId}/suggestions/skips",
	"/v1/finance/crm-leads",
	"/v1/finance/projects/{projectId}/lines",
	"/v1/finance/projects/{projectId}/lines/{lineId}",
	"/v1/finance/reports/{kind}",
	"/v1/finance/imports",
	"/v1/finance/imports/preview",
	"/v1/finance/imports/{importId}/undo",
	"/v1/finance/categories",
	"/v1/finance/categories/{categoryId}",
	"/v1/finance/people",
	"/v1/finance/people/{personId}",
	"/v1/finance/month-closes",
	"/v1/finance/month-closes/{month}/close",
	"/v1/finance/month-closes/{month}/reopen",
	"/v1/finance/cash-count",
	"/v1/finance/settings",
}

func (s *Server) BaseMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := strings.TrimSpace(r.Header.Get("X-Request-Id"))
		if requestID == "" {
			requestID = uuid.NewString()
		}
		w.Header().Set("X-Request-Id", requestID)
		w.Header().Set("Content-Type", "application/json")
		s.applyCORS(w, r)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		ctx := context.WithValue(r.Context(), requestIDContextKey{}, requestID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) AuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor, err := s.authenticate(r)
		if err != nil {
			s.writeError(w, r, http.StatusUnauthorized, "unauthorized", "Unauthorized", nil)
			return
		}
		effective, ok := s.applyImpersonation(w, r, actor)
		if !ok {
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), contextKey{}, effective)))
	})
}

func (s *Server) handleOptions(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

type requestIDContextKey struct{}

func requestID(ctx context.Context) string {
	value, _ := ctx.Value(requestIDContextKey{}).(string)
	return value
}

func (s *Server) authenticate(r *http.Request) (Actor, error) {
	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(authHeader, "Bearer ") || s.verifier == nil {
		return Actor{}, errors.New("missing bearer")
	}
	claims, err := s.verifier.Verify(r.Context(), strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer ")))
	if err != nil {
		return Actor{}, err
	}
	userID, err := uuid.Parse(claims.Subject)
	if err != nil {
		return Actor{}, err
	}
	actor, err := s.loadActor(r.Context(), userID)
	actor.Email = claims.Email
	return actor, err
}

func (s *Server) loadActor(ctx context.Context, userID uuid.UUID) (Actor, error) {
	var actor Actor
	actor.ID = userID
	actor.OfficeIDs = make(map[uuid.UUID]struct{})
	if err := s.pool.QueryRow(ctx, `
		select role::text, display_name, is_active
		from public.profiles where id = $1
	`, userID).Scan(&actor.Role, &actor.DisplayName, &actor.IsActive); err != nil || !actor.IsActive {
		return Actor{}, errors.New("inactive or missing profile")
	}
	rows, err := s.pool.Query(ctx, `select office_id from public.user_office_memberships where user_id = $1`, userID)
	if err != nil {
		return Actor{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var officeID uuid.UUID
		if err := rows.Scan(&officeID); err != nil {
			return Actor{}, err
		}
		actor.OfficeIDs[officeID] = struct{}{}
	}
	return actor, rows.Err()
}

func (s *Server) applyCORS(w http.ResponseWriter, r *http.Request) {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if _, ok := s.allowedOrigins[origin]; origin != "" && ok {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Vary", "Origin")
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key, If-Match, X-Request-Id, X-Impersonate-User-Id")
		w.Header().Set("Access-Control-Max-Age", "600")
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, limit int64, dst any) error {
	if limit <= 0 {
		limit = 64 * 1024
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	defer r.Body.Close()
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	// A second JSON value would otherwise be silently accepted, which is both
	// surprising to callers and makes request hashing/validation ambiguous.
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (s *Server) writeError(w http.ResponseWriter, r *http.Request, status int, code, message string, fields map[string]string) {
	if status >= http.StatusInternalServerError {
		s.logger.Error("crm api request failed", "status", status, "code", code, "request_id", requestID(r.Context()), "path", r.URL.Path)
	}
	writeJSON(w, status, errorResponse{Code: code, Message: message, FieldErrors: fields, RequestID: requestID(r.Context())})
}

func parseIfMatch(r *http.Request) (int64, bool) {
	raw := strings.Trim(strings.TrimSpace(r.Header.Get("If-Match")), `"`)
	if raw == "" {
		return 0, false
	}
	var value int64
	_, err := fmt.Sscan(raw, &value)
	return value, err == nil && value > 0
}

func retryDelay(attempt int) time.Duration {
	switch attempt {
	case 0:
		return 30 * time.Second
	case 1:
		return 2 * time.Minute
	case 2:
		return 10 * time.Minute
	case 3:
		return 30 * time.Minute
	default:
		return 2 * time.Hour
	}
}
