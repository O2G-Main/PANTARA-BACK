package httpadapter

import (
	"net/http"

	"github.com/Orang2-BU/pantara-back/internal/application/usecase"
	"github.com/Orang2-BU/pantara-back/internal/domain/resolution"
	"github.com/Orang2-BU/pantara-back/internal/domain/task"
	"github.com/go-chi/chi/v5"
)

type resolutionHandlers struct {
	uc *usecase.ResolutionUseCase
}

func (h *resolutionHandlers) list(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	plans, err := h.uc.ListPlans(r.Context(), claims)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"plans": plans})
}

func (h *resolutionHandlers) preview(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	var body struct {
		ID    string           `json:"id"`
		Input resolution.Input `json:"input"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	prev, err := h.uc.Preview(r.Context(), claims, body.Input)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, prev)
}

func (h *resolutionHandlers) save(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	var body struct {
		ID    string           `json:"id"`
		Input resolution.Input `json:"input"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	plan, err := h.uc.SavePlan(r.Context(), claims, body.ID, body.Input)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"plan": plan})
}

func (h *resolutionHandlers) operate(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	kind := chi.URLParam(r, "kind")
	var body struct {
		Accept *bool  `json:"accept"`
		Note   string `json:"note"`
		Key    string `json:"key"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSON(w, r, &body); err != nil {
			writeError(w, r, err)
			return
		}
	}
	plan, tasks, err := h.uc.OperatePlan(r.Context(), claims, id, kind, body.Accept, body.Note, body.Key)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if tasks == nil {
		tasks = []task.Task{}
	}
	writeOK(w, map[string]any{"plan": plan, "tasks": tasks})
}

func (h *resolutionHandlers) explain(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	var body struct {
		Revision string `json:"revision"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	nar, err := h.uc.ExplainPlan(r.Context(), claims, id, body.Revision)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, nar)
}

func (h *resolutionHandlers) supportComplete(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	taskID := chi.URLParam(r, "id")
	t, err := h.uc.CompleteSupport(r.Context(), claims, taskID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"task": t})
}
