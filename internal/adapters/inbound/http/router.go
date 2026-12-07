package httpadapter

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/Orang2-BU/pantara-back/internal/application/port"
	"github.com/Orang2-BU/pantara-back/internal/application/usecase"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
)

// RouterDeps bundles all inbound HTTP adapter dependencies cleanly.
type RouterDeps struct {
	AuthUC             *usecase.AuthUseCase
	WorkspaceUC        *usecase.WorkspaceUseCase
	CatalogUC          *usecase.CatalogUseCase
	TaskUC             *usecase.TaskUseCase
	SelfUC             *usecase.SelfUseCase
	ReportNotifUC      *usecase.ReportAndNotifUseCase
	HRUC               *usecase.HRUseCase
	HubUC              *usecase.HubUseCase
	CanvasUC           *usecase.CanvasUseCase
	ResolutionUC       *usecase.ResolutionUseCase
	EventBus           port.EventBus
	Security           port.SecurityStore
	HealthCheck        func(ctx context.Context) error
	CORSAllowedOrigins []string
	CookieSecure       bool
	CookieSecureAuto   bool
	CookieDomain       string
	IncludeDevTokens   bool
	Logger             *slog.Logger
}

// NewRouter builds the complete Chi HTTP router for Pantara v1 endpoints, RBAC guards, and health checks.
func NewRouter(deps RouterDeps) http.Handler {
	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)
	r.Use(requestLogger(deps.Logger))
	r.Use(middleware.Compress(5))
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins:   deps.CORSAllowedOrigins,
		AllowedMethods:   []string{"GET", "POST", "PATCH", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Accept", "Authorization", "Content-Type", "X-CSRFToken", "X-Request-Id"},
		ExposedHeaders:   []string{"X-Request-Id"},
		AllowCredentials: true,
		MaxAge:           300,
	}))

	// Liveness & readiness probes (required for Dokploy / load balancers)
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeOK(w, map[string]string{"status": "ok", "service": "pantara-api"})
	})
	r.Get("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if deps.HealthCheck != nil {
			if err := deps.HealthCheck(r.Context()); err != nil {
				writeJSON(w, http.StatusServiceUnavailable, ErrorEnvelope{
					Error: ErrorBody{Code: "NOT_READY", Message: "Database belum siap menerima permintaan."},
				})
				return
			}
		}
		writeOK(w, map[string]string{"status": "ready"})
	})

	cookies := cookieConfig{Secure: deps.CookieSecure, Auto: deps.CookieSecureAuto, Domain: deps.CookieDomain}
	ah := &authHandlers{uc: deps.AuthUC, cookies: cookies}
	wh := &workspaceHandlers{uc: deps.WorkspaceUC}
	ch := &catalogHandlers{uc: deps.CatalogUC, includeDevTokens: deps.IncludeDevTokens}
	th := &taskHandlers{uc: deps.TaskUC}
	sh := &selfHandlers{uc: deps.SelfUC}
	nh := &analyticsHandlers{uc: deps.ReportNotifUC, bus: deps.EventBus}
	hh := &hrHandlers{uc: deps.HRUC}
	hubh := &hubHandlers{uc: deps.HubUC}
	canh := &canvasHandlers{uc: deps.CanvasUC}
	resh := &resolutionHandlers{uc: deps.ResolutionUC}

	r.Route("/api/v1", func(api chi.Router) {
		// Public auth endpoints (tight brute-force rate limit on login/register/reset/invite)
		api.Group(func(pub chi.Router) {
			pub.Get("/auth/csrf", ah.csrf)
			pub.With(authRateLimit(deps.Security, 30, time.Minute)).Post("/auth/register", ah.register)
			pub.With(authRateLimit(deps.Security, 30, time.Minute)).Post("/auth/login", ah.login)
			pub.With(authRateLimit(deps.Security, 20, time.Minute)).Post("/auth/forgot-password", ah.forgotPassword)
			pub.With(authRateLimit(deps.Security, 60, time.Minute)).Post("/auth/refresh", ah.refresh)
			pub.Post("/auth/logout", ah.logout)
			pub.With(authRateLimit(deps.Security, 20, time.Minute)).Post("/auth/reset-password", ah.resetPassword)
			pub.With(authRateLimit(deps.Security, 60, time.Minute)).Get("/auth/invitations/{token}", ah.inspectInvite)
			pub.With(authRateLimit(deps.Security, 30, time.Minute)).Post("/auth/accept-invite", ah.acceptInvite)
		})

		// Authenticated tenant-scoped routes
		api.Group(func(authed chi.Router) {
			authed.Use(authenticate(deps.AuthUC))
			authed.Use(apiRateLimit(deps.Security))

			// Account & session self-management (all signed-in roles)
			authed.Get("/auth/me", ah.me)
			authed.Post("/auth/logout-all", ah.logoutAll)
			authed.Patch("/account/profile", ah.updateProfile)
			authed.Post("/account/password", ah.changePassword)
			authed.Patch("/account/notifications", ah.updateNotifyPrefs)

			// Shared bootstrap & periods (read by all authenticated roles; org-scoped in usecase)
			authed.Get("/workspace/bootstrap", wh.bootstrap)
			authed.Get("/workspace/periods", wh.listPeriods)
			authed.Get("/competencies", ch.listCompetencies)
			authed.Get("/projects", ch.listProjects)
			authed.Get("/projects/{id}", ch.getProject)
			authed.Get("/projects/{id}/canvas", canh.get)
			authed.Put("/projects/{id}/canvas", canh.save)
			authed.Get("/tasks/{id}", th.get) // role=anggota restricted to own assigned/@mentioned tasks inside GetTask
			authed.Patch("/tasks/{id}/workflow", th.workflow)
			authed.Patch("/tasks/{id}/execution-data", th.executionData)
			authed.Post("/tasks/{id}/support-complete", resh.supportComplete)
			authed.Post("/tasks/{id}/comments", th.addComment)
			authed.Get("/resolutions", resh.list)
			authed.With(requireManager).Post("/resolutions/preview", resh.preview)
			authed.With(requireManager).Post("/resolutions", resh.save)
			authed.With(requireManager).Post("/resolutions/{id}/explanation", resh.explain)
			authed.Post("/resolutions/{id}/{kind}", resh.operate)
			authed.Get("/hub", hubh.overview)
			authed.Get("/notifications", nh.listNotifications)
			authed.Post("/notifications/read-all", nh.markAllNotificationsRead)
			authed.Post("/notifications/{id}/read", nh.markNotificationRead)
			authed.Get("/notifications/stream", nh.streamNotifications)

			// Employee Self-Service (/saya) & shared HR request submission
			authed.Get("/saya/overview", sh.overview)
			authed.Patch("/saya/profile", sh.updateProfile)
			authed.Put("/saya/availability", sh.updateAvailability)
			authed.Post("/saya/tasks/{id}/respond", sh.respondTask)
			authed.Patch("/saya/tasks/{id}/progress", sh.updateProgress)
			authed.Post("/saya/tasks/{id}/extra-time", sh.requestExtraTime)
			authed.Post("/saya/tasks/{id}/change-request", sh.requestTaskChange)
			authed.Post("/saya/leave-requests", sh.createLeaveRequest)
			authed.Post("/hr/requests", hh.createRequest)

			// Shared Manager + HR + Admin operations
			authed.Group(func(mhr chi.Router) {
				mhr.Use(requireManagerOrHR)

				mhr.Get("/members", ch.listMembers)
				mhr.Get("/members/{id}", ch.getMember)
				mhr.Post("/members", ch.createMember)
				mhr.Post("/members/{id}/invite-resend", ch.resendInvite)
				mhr.Patch("/members/{id}", ch.updateMember)
				mhr.Post("/teams", hh.saveTeam)
				mhr.Post("/teams/members", hh.placeMembers)
				mhr.Get("/tasks", th.list)
				mhr.Get("/hr/performance-config", hh.getPerformanceConfig)
				mhr.Get("/hr/performance-reviews", hh.listPerformanceReviews)
				mhr.Post("/hub/announcements", hubh.createAnnouncement)
				mhr.Patch("/hub/announcements/{id}", hubh.updateAnnouncement)
				mhr.Delete("/hub/announcements/{id}", hubh.deleteAnnouncement)
				mhr.Put("/hub/departments/{id}/guests", hubh.setDepartmentGuest)
			})

			// Manager + Admin routes
			authed.Group(func(mgr chi.Router) {
				mgr.Use(requireManager)

				// Competencies CRUD
				mgr.Post("/competencies", ch.createCompetency)
				mgr.Patch("/competencies/{id}", ch.updateCompetency)
				mgr.Delete("/competencies/{id}", ch.deleteCompetency)

				// Projects CRUD
				mgr.Post("/projects", ch.createProject)
				mgr.Patch("/projects/{id}", ch.updateProject)
				mgr.Delete("/projects/{id}", ch.deleteProject)

				// Engine weights & reserveRatio settings (Manager adjusts reserveRatio on /kapasitas)
				mgr.Get("/workspace/settings", wh.getSettings)
				mgr.Patch("/workspace/settings", wh.updateSettings)

				// Manager-specific member actions & parallel leave decisions
				mgr.Post("/members/{id}/competencies/{compId}/verify", ch.verifyCompetency)
				mgr.Post("/members/{id}/remind", ch.remindMember)
				mgr.Post("/members/{id}/leave-requests/{reqId}/decision", ch.decideLeaveByManager)

				// Tasks, CSV import, AI Task DNA, Recommendation, Simulation, Assignment, Extra Time & Batch
				mgr.Post("/tasks", th.create)
				mgr.Post("/tasks/import", th.importCSV)
				mgr.Patch("/tasks/{id}", th.update)
				mgr.Delete("/tasks/{id}", th.deleteOrArchive)
				mgr.Post("/tasks/{id}/flow-start", th.flowStart)
				mgr.Post("/tasks/{id}/analyze-dna", th.analyzeDNA)
				mgr.Put("/tasks/{id}/confirm-dna", th.confirmDNA)
				mgr.Get("/tasks/{id}/candidates", th.candidates)
				mgr.Get("/tasks/{id}/candidates/explanations", th.candidateExplanations)
				mgr.Post("/tasks/{id}/review-work", th.reviewWork)
				mgr.Post("/tasks/{id}/simulate", th.simulate)
				mgr.Post("/tasks/{id}/assign", th.assign)
				mgr.Post("/tasks/{id}/reject", th.reject)
				mgr.Post("/tasks/{id}/unassign", th.unassign)
				mgr.Patch("/tasks/{id}/status", th.updateStatus)
				mgr.Post("/tasks/{id}/extra-time/decision", th.decideExtraTime)
				mgr.Patch("/tasks/{id}/result-note", th.updateResultNote)
				mgr.Post("/tasks/{id}/change-request/review", th.reviewChangeRequest)
				mgr.Get("/batch/preview", th.batchPreview)
				mgr.Post("/batch/commit", th.batchCommit)

				// Manager monthly performance evaluation
				mgr.Post("/manager/performance-reviews", hh.createPerformanceReview)

				// Analytics & Decision Log
				mgr.Get("/decisions", nh.listDecisions)
				mgr.Get("/report", nh.report)
				mgr.Patch("/report/baseline", nh.updateBaseline)
				mgr.Get("/capacity", nh.capacity)
				mgr.Get("/skill-map", nh.skillMap)
				mgr.Get("/relation-graph", nh.relationGraph)
			})

			// HR + Admin routes
			authed.Group(func(hrOnly chi.Router) {
				hrOnly.Use(requireHR)

				hrOnly.Put("/members/{id}/availability", ch.updateMemberAvailability)
				hrOnly.Post("/members/import", ch.importMembers)
				hrOnly.Get("/hr/divisions", hh.listDivisions)
				hrOnly.Post("/hr/divisions", hh.createDivision)
				hrOnly.Patch("/hr/divisions/{name}", hh.renameDivision)
				hrOnly.Put("/hr/division-managers", hh.setDivisionManager)
				hrOnly.Post("/hr/members/place", hh.placeMembers)
				hrOnly.Get("/hr/settings", hh.getSettings)
				hrOnly.Put("/hr/settings", hh.updateSettings)
				hrOnly.Put("/hr/performance-config", hh.updatePerformanceConfig)
				hrOnly.Get("/hr/requests", hh.listRequests)
				hrOnly.Post("/hr/requests/{id}/read", hh.markRequestRead)
				hrOnly.Post("/hr/requests/{id}/handle", hh.handleRequest)
				hrOnly.Get("/hr/leave-requests", hh.listLeaveRequests)
				hrOnly.Post("/hr/leave-requests/{reqId}/decision", hh.decideLeave)
				hrOnly.Get("/hr/follow-ups", hh.getFollowUps)
				hrOnly.Put("/hr/follow-ups/contracts/{memberId}", hh.saveContractFollowUp)
				hrOnly.Put("/hr/follow-ups/renewals", hh.saveRenewalFollowUp)
				hrOnly.Put("/hr/follow-ups/development", hh.saveDevelopmentFollowUp)
			})

			// Admin-only routes (organization settings, onboarding, work periods, member access/active, billing)
			authed.Group(func(adm chi.Router) {
				adm.Use(requireAdmin)

				adm.Get("/workspace", wh.getOrg)
				adm.Patch("/workspace", wh.updateOrg)
				adm.Post("/workspace/onboarding", wh.completeOnboarding)
				adm.Post("/workspace/periods", wh.createPeriod)
				adm.Post("/workspace/periods/{id}/activate", wh.activatePeriod)
				adm.Get("/workspace/billing", wh.getBilling)
				adm.Patch("/members/{id}/access", ch.setMemberAccessAndActive)
			})
		})
	})

	return r
}
