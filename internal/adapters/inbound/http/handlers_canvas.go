package httpadapter

import (
	"net/http"

	"github.com/Orang2-BU/pantara-back/internal/application/usecase"
	"github.com/go-chi/chi/v5"
)

type canvasHandlers struct {
	uc *usecase.CanvasUseCase
}

func (h *canvasHandlers) get(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	projectID := chi.URLParam(r, "id")
	doc, canEdit, err := h.uc.GetCanvas(r.Context(), claims, projectID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"document": doc, "canEdit": canEdit})
}

func (h *canvasHandlers) save(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	projectID := chi.URLParam(r, "id")
	var body struct {
		SchemaVersion int              `json:"schemaVersion"`
		Revision      int              `json:"revision"`
		Elements      []map[string]any `json:"elements"`
	}
	if err := decodeJSONLimit(w, r, &body, usecase.MaxCanvasBodyBytes); err != nil {
		writeError(w, r, err)
		return
	}
	doc, err := h.uc.SaveCanvas(r.Context(), claims, projectID, body.SchemaVersion, body.Revision, body.Elements)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"document": doc, "canEdit": true})
}
