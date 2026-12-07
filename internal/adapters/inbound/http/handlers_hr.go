package httpadapter

import (
	"net/http"
	"net/url"

	"github.com/Orang2-BU/pantara-back/internal/application/usecase"
	"github.com/Orang2-BU/pantara-back/internal/domain/workspace"
	"github.com/go-chi/chi/v5"
)

type hrHandlers struct {
	uc *usecase.HRUseCase
}

func (h *hrHandlers) listDivisions(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	divs, err := h.uc.ListDivisions(r.Context(), claims.OrganizationID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"divisions": divs})
}

func (h *hrHandlers) createDivision(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	name, err := h.uc.CreateDivision(r.Context(), claims.OrganizationID, body.Name)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeCreated(w, map[string]any{"division": name})
}

func (h *hrHandlers) renameDivision(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	rawOld := chi.URLParam(r, "name")
	oldName, uErr := url.PathUnescape(rawOld)
	if uErr != nil || oldName == "" {
		oldName = rawOld
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	newName, err := h.uc.RenameDivision(r.Context(), claims.OrganizationID, oldName, body.Name)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"division": newName})
}

func (h *hrHandlers) setDivisionManager(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	var body struct {
		Division     string `json:"division"`
		ManagerEmail string `json:"managerEmail"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	scope, err := h.uc.SetDivisionManager(r.Context(), claims, body.Division, body.ManagerEmail)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"scope": scope})
}

func (h *hrHandlers) saveTeam(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	var body struct {
		Division string `json:"division"`
		Name     string `json:"name"`
		Previous string `json:"previous"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	team, err := h.uc.SaveTeam(r.Context(), claims, body.Division, body.Name, body.Previous)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"team": team})
}

func (h *hrHandlers) placeMembers(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	var body struct {
		IDs      []string `json:"ids"`
		Division string   `json:"division"`
		Team     *string  `json:"team"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	members, err := h.uc.PlaceMembers(r.Context(), claims, body.IDs, body.Division, body.Team)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"members": members})
}

func (h *hrHandlers) getSettings(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	s, err := h.uc.GetHRSettings(r.Context(), claims.OrganizationID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"settings": s})
}

func (h *hrHandlers) updateSettings(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	var body workspace.HRSettings
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	s, err := h.uc.UpdateHRSettings(r.Context(), claims.OrganizationID, body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"settings": s})
}

func (h *hrHandlers) getPerformanceConfig(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	cfg, err := h.uc.GetPerformanceConfig(r.Context(), claims.OrganizationID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"config": cfg})
}

func (h *hrHandlers) updatePerformanceConfig(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	var body workspace.PerformanceConfig
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	cfg, err := h.uc.UpdatePerformanceConfig(r.Context(), claims.OrganizationID, body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"config": cfg})
}

func (h *hrHandlers) createRequest(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	var body struct {
		Title       string `json:"title"`
		Description string `json:"description"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	req, err := h.uc.CreateHRRequest(r.Context(), claims, body.Title, body.Description)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeCreated(w, map[string]any{"request": req})
}

func (h *hrHandlers) listRequests(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	status := r.URL.Query().Get("status")
	reqs, err := h.uc.ListHRRequests(r.Context(), claims.OrganizationID, status)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"requests": reqs})
}

func (h *hrHandlers) markRequestRead(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	req, err := h.uc.MarkHRRequestRead(r.Context(), claims.OrganizationID, id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"request": req})
}

func (h *hrHandlers) handleRequest(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	req, err := h.uc.HandleHRRequest(r.Context(), claims.OrganizationID, id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"request": req})
}

func (h *hrHandlers) listLeaveRequests(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	status := r.URL.Query().Get("status")
	reqs, err := h.uc.ListLeaveRequests(r.Context(), claims.OrganizationID, status)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"leaveRequests": reqs})
}

func (h *hrHandlers) decideLeave(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	reqID := chi.URLParam(r, "reqId")
	var body struct {
		Approve bool `json:"approve"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	m, err := h.uc.DecideLeaveByHR(r.Context(), claims, reqID, body.Approve)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"member": m})
}

func (h *hrHandlers) getFollowUps(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	fu, err := h.uc.GetFollowUps(r.Context(), claims.OrganizationID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"followUps": fu})
}

func (h *hrHandlers) saveContractFollowUp(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	memberID := chi.URLParam(r, "memberId")
	var body workspace.ContractProfile
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	fu, err := h.uc.SaveContractFollowUp(r.Context(), claims, memberID, body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"followUps": fu})
}

func (h *hrHandlers) saveRenewalFollowUp(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	var body struct {
		Key      string `json:"key"`
		Outcome  string `json:"outcome"`
		Reason   string `json:"reason"`
		Evidence string `json:"evidence"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	fu, err := h.uc.SaveRenewalFollowUp(r.Context(), claims, body.Key, workspace.ContractDraft{
		Outcome:  body.Outcome,
		Reason:   body.Reason,
		Evidence: body.Evidence,
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"followUps": fu})
}

func (h *hrHandlers) saveDevelopmentFollowUp(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	var body struct {
		Key          string `json:"key"`
		Goal         string `json:"goal"`
		Evidence     string `json:"evidence"`
		Action       string `json:"action"`
		ReviewDate   string `json:"reviewDate"`
		CompetencyID string `json:"competencyId"`
		Level        int    `json:"level"`
		Target       int    `json:"target"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	fu, err := h.uc.SaveDevelopmentFollowUp(r.Context(), claims, body.Key, workspace.DevelopmentDraft{
		Goal:         body.Goal,
		Evidence:     body.Evidence,
		Action:       body.Action,
		ReviewDate:   body.ReviewDate,
		CompetencyID: body.CompetencyID,
		Level:        body.Level,
		Target:       body.Target,
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"followUps": fu})
}

func (h *hrHandlers) listPerformanceReviews(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	period := r.URL.Query().Get("period")
	memberID := r.URL.Query().Get("memberId")
	revs, err := h.uc.ListPerformanceReviews(r.Context(), claims.OrganizationID, period, memberID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"reviews": revs})
}

func (h *hrHandlers) createPerformanceReview(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	var body usecase.CreatePerformanceReviewInput
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	rev, err := h.uc.CreatePerformanceReview(r.Context(), claims, body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeCreated(w, map[string]any{"review": rev})
}
