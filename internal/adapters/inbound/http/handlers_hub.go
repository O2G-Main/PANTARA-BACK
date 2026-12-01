package httpadapter

import (
	"net/http"

	"github.com/Orang2-BU/pantara-back/internal/application/usecase"
	"github.com/go-chi/chi/v5"
)

type hubHandlers struct {
	uc *usecase.HubUseCase
}

func (h *hubHandlers) overview(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	ov, err := h.uc.GetOverview(r.Context(), claims)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, ov)
}

func (h *hubHandlers) createAnnouncement(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	var body struct {
		ID    string `json:"id"`
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	post, err := h.uc.SaveAnnouncement(r.Context(), claims, body.ID, body.Title, body.Body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeCreated(w, map[string]any{"announcement": post})
}

func (h *hubHandlers) updateAnnouncement(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	var body struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	post, err := h.uc.SaveAnnouncement(r.Context(), claims, id, body.Title, body.Body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"announcement": post})
}

func (h *hubHandlers) deleteAnnouncement(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	if err := h.uc.DeleteAnnouncement(r.Context(), claims, id); err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]bool{"ok": true})
}

func (h *hubHandlers) setDepartmentGuest(w http.ResponseWriter, r *http.Request) {
	claims := mustClaims(r.Context())
	id := chi.URLParam(r, "id")
	var body struct {
		Email string `json:"email"`
		Add   bool   `json:"add"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	dept, err := h.uc.SetDepartmentGuest(r.Context(), claims, id, body.Email, body.Add)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeOK(w, map[string]any{"department": dept})
}
