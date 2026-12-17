package httpadapter

import (
	"encoding/json"
	"net/http"

	"github.com/Orang2-BU/pantara-back/internal/application/usecase"
	"github.com/Orang2-BU/pantara-back/internal/domain/engine"
	"github.com/Orang2-BU/pantara-back/internal/domain/errs"
	"github.com/Orang2-BU/pantara-back/internal/domain/task"
	"github.com/Orang2-BU/pantara-back/internal/domain/workspace"
	"github.com/go-chi/chi/v5"
)

type taskHandlers struct {
	uc *usecase.TaskUseCase
}

func (h *taskHandlers) list(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	periodID := r.URL.Query().Get("periodId")
	tasks, err := h.uc.ListTasks(r.Context(), claims.OrganizationID, periodID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"tasks": tasks})
}

func (h *taskHandlers) get(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	t, decs, err := h.uc.GetTask(r.Context(), claims, id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"task": t, "decisions": decs})
}

func (h *taskHandlers) create(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	var body usecase.CreateTaskInput
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	t, err := h.uc.CreateTask(r.Context(), claims, body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeCreated(w, map[string]any{"task": t})
}

func (h *taskHandlers) update(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	var body struct {
		ProjectID      *string               `json:"projectId"`
		DepartmentID   *string               `json:"departmentId"`
		Title          *string               `json:"title"`
		Description    *string               `json:"description"`
		StartDate      *string               `json:"startDate"`
		DueDate        *string               `json:"dueDate"`
		DueTime        *string               `json:"dueTime"`
		Priority       *task.Priority        `json:"priority"`
		Status         *task.Status          `json:"status"`
		RequiresReview *bool                 `json:"requiresReview"`
		Checklist      *[]task.ChecklistItem `json:"checklist"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	t, err := h.uc.UpdateTaskMetadata(r.Context(), claims, id, body.ProjectID, body.DepartmentID, body.Title, body.Description, body.StartDate, body.DueDate, body.DueTime, body.Priority, body.Status, body.RequiresReview, body.Checklist)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"task": t})
}

func (h *taskHandlers) deleteOrArchive(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	if err := h.uc.DeleteOrArchiveTask(r.Context(), claims, id); err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]bool{"ok": true})
}

func (h *taskHandlers) flowStart(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	if err := h.uc.MarkFlowStart(r.Context(), claims.OrganizationID, id); err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]bool{"ok": true})
}

func (h *taskHandlers) analyzeDNA(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	dna, err := h.uc.AnalyzeDNA(r.Context(), claims, id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, dna)
}

func (h *taskHandlers) confirmDNA(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	var body usecase.ConfirmDNAInput
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	dna, err := h.uc.ConfirmDNA(r.Context(), claims, id, body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, dna)
}

func (h *taskHandlers) candidates(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	preset := workspace.PresetID(r.URL.Query().Get("preset"))
	t, ranked, weights, overrun, usedPreset, err := h.uc.RankCandidates(r.Context(), claims, id, preset)
	if err != nil {
		writeError(w, r, err)
		return
	}
	recID := "rec-" + id + "-" + string(usedPreset)
	writeOK(w, map[string]any{
		"schemaVersion":    1,
		"recommendationId": recID,
		"preset":           usedPreset,
		"task":             t,
		"candidates":       ranked.Candidates,
		"filtered":         ranked.Filtered,
		"weights":          weights,
		"overrun": map[string]any{
			"ratio":     overrun.Factor,
			"n":         overrun.Samples,
			"estimated": overrun.Samples < engine.MinSamples,
		},
	})
}

func (h *taskHandlers) candidateExplanations(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	recID := r.URL.Query().Get("recommendationId")
	if _, _, err := h.uc.GetTask(r.Context(), claims, id); err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{
		"taskId":           id,
		"recommendationId": recID,
		"explanations": map[string]any{
			"status": "unavailable",
			"items":  []any{},
		},
	})
}

func (h *taskHandlers) simulate(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	var body struct {
		Assignments []task.Assignment `json:"assignments"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	sim, err := h.uc.Simulate(r.Context(), claims, id, body.Assignments)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"simulation": sim})
}

func (h *taskHandlers) assign(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	var body usecase.AssignInput
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	t, dec, err := h.uc.Assign(r.Context(), claims, id, body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"task": t, "decision": dec})
}

func (h *taskHandlers) reject(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	var body struct {
		Preset     workspace.PresetID `json:"preset"`
		ReasonCode string             `json:"reasonCode"`
		Note       string             `json:"note"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	t, dec, err := h.uc.RejectRecommendation(r.Context(), claims, id, body.Preset, body.ReasonCode, body.Note)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"task": t, "decision": dec})
}

func (h *taskHandlers) unassign(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	t, err := h.uc.Unassign(r.Context(), claims, id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"task": t})
}

func (h *taskHandlers) updateStatus(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	var body struct {
		Status       task.Status `json:"status"`
		ActualHours  *float64    `json:"actualHours"`
		QualityScore *float64    `json:"qualityScore"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	t, err := h.uc.UpdateStatus(r.Context(), claims, id, body.Status, body.ActualHours, body.QualityScore)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"task": t})
}

func (h *taskHandlers) workflow(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	var body struct {
		Stage       task.WorkStage `json:"stage"`
		Reason      string         `json:"reason"`
		ActualHours *float64       `json:"actualHours"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	t, err := h.uc.TransitionWorkflow(r.Context(), claims, id, body.Stage, body.Reason, body.ActualHours)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"task": t})
}

func (h *taskHandlers) addComment(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	var body struct {
		Text     string   `json:"text"`
		Mentions []string `json:"mentions"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	t, c, err := h.uc.AddComment(r.Context(), claims, id, body.Text, body.Mentions)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeCreated(w, map[string]any{"task": t, "comment": c})
}

func (h *taskHandlers) decideExtraTime(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	var body struct {
		Approve bool `json:"approve"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	t, err := h.uc.DecideExtraTime(r.Context(), claims, id, body.Approve)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"task": t})
}

func (h *taskHandlers) importCSV(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	var body struct {
		CSV    string `json:"csv"`
		DryRun bool   `json:"dryRun"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	rows, err := h.uc.ImportTasksCSV(r.Context(), claims, body.CSV, body.DryRun)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"rows": rows})
}

func (h *taskHandlers) updateResultNote(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	var body struct {
		Note string `json:"note"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	t, err := h.uc.UpdateResultNote(r.Context(), claims, id, body.Note)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"task": t})
}

func (h *taskHandlers) reviewChangeRequest(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	t, err := h.uc.ReviewChangeRequest(r.Context(), claims, id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"task": t})
}

func (h *taskHandlers) executionData(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	var raw map[string]json.RawMessage
	if err := decodeJSON(w, r, &raw); err != nil {
		writeError(w, r, err)
		return
	}
	patch := usecase.ExecutionDataPatch{}
	for key, val := range raw {
		switch key {
		case "remainingHours":
			var v float64
			if err := json.Unmarshal(val, &v); err != nil {
				writeError(w, r, errs.Validation("Sisa estimasi tidak valid."))
				return
			}
			patch.RemainingHours = &v
			patch.HasRemainingHours = true
		case "resultNote":
			var v string
			if err := json.Unmarshal(val, &v); err != nil {
				writeError(w, r, errs.Validation("Ringkasan hasil tidak valid."))
				return
			}
			patch.ResultNote = &v
			patch.HasResultNote = true
		case "deliverableUrl":
			var v string
			if err := json.Unmarshal(val, &v); err != nil {
				writeError(w, r, errs.Validation("Tautan hasil tidak valid."))
				return
			}
			patch.DeliverableURL = &v
			patch.HasDeliverableURL = true
		case "checklist":
			var v []task.ChecklistItem
			if err := json.Unmarshal(val, &v); err != nil {
				writeError(w, r, errs.Validation("Format checklist tidak valid."))
				return
			}
			patch.Checklist = &v
			patch.HasChecklist = true
		default:
			writeError(w, r, errs.Validation("Ada data di luar kewenangan pengerjaan."))
			return
		}
	}
	t, err := h.uc.UpdateExecutionData(r.Context(), claims, id, patch)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"task": t})
}

func (h *taskHandlers) reviewWork(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	var body struct {
		Approve *bool  `json:"approve"`
		Note    string `json:"note"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	if body.Approve == nil {
		writeError(w, r, errs.Validation("Keputusan tinjauan tidak valid."))
		return
	}
	t, err := h.uc.ReviewWork(r.Context(), claims, id, *body.Approve, body.Note)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"task": t})
}

func (h *taskHandlers) batchPreview(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	preset := workspace.PresetID(r.URL.Query().Get("preset"))
	pairs, err := h.uc.BatchPreview(r.Context(), claims, preset)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"pairs": pairs})
}

func (h *taskHandlers) batchCommit(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	var body struct {
		Preset workspace.PresetID        `json:"preset"`
		Items  []usecase.BatchCommitItem `json:"items"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	updated, err := h.uc.BatchCommit(r.Context(), claims, body.Preset, body.Items)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"tasks": updated})
}
