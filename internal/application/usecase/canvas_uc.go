package usecase

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Orang2-BU/pantara-back/internal/application/port"
	"github.com/Orang2-BU/pantara-back/internal/domain/auth"
	"github.com/Orang2-BU/pantara-back/internal/domain/errs"
	"github.com/Orang2-BU/pantara-back/internal/domain/project"
	"github.com/Orang2-BU/pantara-back/internal/domain/workspace"
)

const (
	MaxCanvasElements  = 600
	MaxCanvasJSONBytes = 12_000_000
	MaxCanvasBodyBytes = 12_500_000
)

var (
	canvasIDRe      = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,80}$`)
	canvasColorRe   = regexp.MustCompile(`^#[a-fA-F0-9]{6}$`)
	canvasFillRe    = regexp.MustCompile(`^(transparent|#[a-fA-F0-9]{6})$`)
	canvasDataURLRe = regexp.MustCompile(`^data:image/(png|jpeg|webp);base64,([A-Za-z0-9+/]+=*)$`)

	canvasAllowedFields = map[string]bool{
		"id": true, "kind": true, "x": true, "y": true, "width": true, "height": true,
		"rotation": true, "color": true, "fill": true, "lineWidth": true, "text": true,
		"src": true, "taskId": true, "points": true, "fromId": true, "toId": true,
		"paths": true, "fontFamily": true, "fontSize": true, "fontWeight": true,
		"italic": true, "textAlign": true, "cells": true,
	}
	canvasAllowedKinds = map[string]bool{
		"rectangle": true, "rounded": true, "ellipse": true, "diamond": true, "triangle": true,
		"pentagon": true, "hexagon": true, "star": true, "parallelogram": true, "cylinder": true,
		"note": true, "line": true, "double-arrow": true, "elbow-arrow": true, "curve-arrow": true,
		"text": true, "image": true, "task": true, "stroke": true, "arrow": true, "table": true,
	}
	canvasPathKinds = map[string]bool{
		"arrow": true, "line": true, "double-arrow": true, "elbow-arrow": true, "curve-arrow": true,
	}
	canvasFontFamilies = map[string]bool{
		"sans": true, "serif": true, "mono": true, "handwritten": true,
	}
	canvasTextAligns = map[string]bool{
		"left": true, "center": true, "right": true,
	}
)

// CanvasUseCase manages project whiteboards with element validation and optimistic concurrency.
type CanvasUseCase struct {
	projects port.ProjectRepository
	tasks    port.TaskRepository
	hr       port.HRRepository
	bus      port.EventBus
	clock    port.Clock
}

func NewCanvasUseCase(
	projects port.ProjectRepository,
	tasks port.TaskRepository,
	hr port.HRRepository,
	bus port.EventBus,
	clock port.Clock,
) *CanvasUseCase {
	return &CanvasUseCase{
		projects: projects,
		tasks:    tasks,
		hr:       hr,
		bus:      bus,
		clock:    clock,
	}
}

func (uc *CanvasUseCase) authorizeCanvas(ctx context.Context, claims auth.Claims, proj project.Project) (canEdit bool, err error) {
	if claims.Role.IsHR() {
		return false, nil
	}
	if claims.Role == auth.RoleAdmin {
		return true, nil
	}
	allTasks, err := uc.tasks.List(ctx, claims.OrganizationID, "", false)
	if err != nil {
		return false, err
	}
	if claims.Role == auth.RoleManager {
		div, enforced, dErr := resolveManagerDivisionScope(ctx, uc.hr, claims)
		if dErr != nil {
			return false, dErr
		}
		if enforced && div == "" {
			return false, errs.Forbidden("Kanvas berada di luar divisi Anda.")
		}
		if proj.Division != "" && strings.EqualFold(proj.Division, div) {
			return true, nil
		}
		for _, t := range allTasks {
			if t.ProjectID == proj.ID && strings.EqualFold(strings.TrimSpace(t.Division), div) {
				return true, nil
			}
		}
		return false, errs.Forbidden("Kanvas berada di luar divisi Anda.")
	}
	for _, t := range allTasks {
		if t.ProjectID != proj.ID || t.Proposal {
			continue
		}
		for _, a := range t.Assignments {
			if a.MemberID == claims.MemberID {
				return true, nil
			}
		}
		for _, s := range t.SupportAssignments {
			if s.MemberID == claims.MemberID {
				return true, nil
			}
		}
	}
	return false, errs.Forbidden("Anda belum terlibat dalam pekerjaan ini.")
}

// GetCanvas returns the collaborative whiteboard document and whether the caller can edit it.
func (uc *CanvasUseCase) GetCanvas(ctx context.Context, claims auth.Claims, projectID string) (workspace.CanvasDocument, bool, error) {
	proj, err := uc.projects.Get(ctx, claims.OrganizationID, projectID)
	if err != nil {
		return workspace.CanvasDocument{}, false, err
	}
	canEdit, err := uc.authorizeCanvas(ctx, claims, proj)
	if err != nil {
		return workspace.CanvasDocument{}, false, err
	}
	doc, err := uc.projects.GetCanvas(ctx, claims.OrganizationID, proj.ID)
	if err != nil {
		return workspace.CanvasDocument{}, false, err
	}
	return doc, canEdit, nil
}

// SaveCanvas validates elements and atomically commits a new revision when expectedRevision matches.
func (uc *CanvasUseCase) SaveCanvas(ctx context.Context, claims auth.Claims, projectID string, schemaVersion, expectedRevision int, elements []map[string]any) (workspace.CanvasDocument, error) {
	proj, err := uc.projects.Get(ctx, claims.OrganizationID, projectID)
	if err != nil {
		return workspace.CanvasDocument{}, err
	}
	canEdit, err := uc.authorizeCanvas(ctx, claims, proj)
	if err != nil {
		return workspace.CanvasDocument{}, err
	}
	if !canEdit {
		return workspace.CanvasDocument{}, errs.Forbidden("HR dapat membaca kanvas, tanpa mengubah isinya.")
	}
	if schemaVersion != 1 || expectedRevision < 0 {
		return workspace.CanvasDocument{}, errs.WithCode(errs.KindValidation, "canvas_invalid", "Versi dokumen kanvas tidak valid.")
	}
	if err := uc.validateCanvasElements(ctx, claims.OrganizationID, proj.ID, elements); err != nil {
		return workspace.CanvasDocument{}, err
	}
	doc := workspace.CanvasDocument{
		SchemaVersion: 1,
		ProjectID:     proj.ID,
		Elements:      elements,
		UpdatedAt:     uc.clock.Now().UTC().Format(time.RFC3339),
		UpdatedBy:     claims.Name,
	}
	saved, err := uc.projects.SaveCanvas(ctx, claims.OrganizationID, proj.ID, expectedRevision, doc)
	if err != nil {
		return workspace.CanvasDocument{}, err
	}
	if uc.bus != nil {
		uc.bus.Publish(ctx, port.Event{OrganizationID: claims.OrganizationID, Type: "canvas_updated"})
	}
	return saved, nil
}

func canvasErr(msg string) error {
	return errs.WithCode(errs.KindValidation, "canvas_invalid", msg)
}

func canvasNumber(v any, low, high float64) (float64, bool) {
	n, ok := v.(float64)
	if !ok {
		if i, iok := v.(int); iok {
			n = float64(i)
			ok = true
		}
	}
	if !ok || math.IsNaN(n) || math.IsInf(n, 0) || n < low || n > high {
		return 0, false
	}
	return n, true
}

func validateCanvasPoints(raw any) (int, bool) {
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 || len(arr) > 8000 {
		return 0, false
	}
	for _, pt := range arr {
		m, ok := pt.(map[string]any)
		if !ok || len(m) != 2 {
			return 0, false
		}
		if _, okX := canvasNumber(m["x"], 0, 20000); !okX {
			return 0, false
		}
		if _, okY := canvasNumber(m["y"], 0, 20000); !okY {
			return 0, false
		}
	}
	return len(arr), true
}

func (uc *CanvasUseCase) validateCanvasElements(ctx context.Context, orgID, projectID string, elements []map[string]any) error {
	if elements == nil || len(elements) > MaxCanvasElements {
		return canvasErr("Kanvas maksimal 600 objek.")
	}
	ids := make(map[string]bool, len(elements))
	referencedTasks := make(map[string]bool)

	for _, item := range elements {
		if item == nil {
			return canvasErr("Identitas atau jenis objek kanvas tidak valid.")
		}
		for k := range item {
			if !canvasAllowedFields[k] {
				return canvasErr("Identitas atau jenis objek kanvas tidak valid.")
			}
		}
		id, _ := item["id"].(string)
		kind, _ := item["kind"].(string)
		if !canvasIDRe.MatchString(id) || ids[id] || !canvasAllowedKinds[kind] {
			return canvasErr("Identitas atau jenis objek kanvas tidak valid.")
		}
		ids[id] = true

		if _, hasCells := item["cells"]; hasCells || kind == "table" {
			rows, ok := item["cells"].([]any)
			if kind != "table" || !ok || len(rows) < 1 || len(rows) > 20 {
				return canvasErr("Tabel maksimal 20 baris dan 8 kolom; isi sel maksimal 500 karakter.")
			}
			firstRow, ok := rows[0].([]any)
			if !ok || len(firstRow) < 1 || len(firstRow) > 8 {
				return canvasErr("Tabel maksimal 20 baris dan 8 kolom; isi sel maksimal 500 karakter.")
			}
			colCount := len(firstRow)
			for _, rowRaw := range rows {
				row, ok := rowRaw.([]any)
				if !ok || len(row) != colCount {
					return canvasErr("Tabel maksimal 20 baris dan 8 kolom; isi sel maksimal 500 karakter.")
				}
				for _, cellRaw := range row {
					cell, ok := cellRaw.(string)
					if !ok || utf8.RuneCountInString(cell) > 500 {
						return canvasErr("Tabel maksimal 20 baris dan 8 kolom; isi sel maksimal 500 karakter.")
					}
				}
			}
		}

		if _, ok := canvasNumber(item["x"], -1_000_000, 1_000_000); !ok {
			return canvasErr("Posisi atau ukuran objek tidak valid.")
		}
		if _, ok := canvasNumber(item["y"], -1_000_000, 1_000_000); !ok {
			return canvasErr("Posisi atau ukuran objek tidak valid.")
		}
		if _, ok := canvasNumber(item["width"], 1, 20_000); !ok {
			return canvasErr("Posisi atau ukuran objek tidak valid.")
		}
		if _, ok := canvasNumber(item["height"], 1, 20_000); !ok {
			return canvasErr("Posisi atau ukuran objek tidak valid.")
		}
		if _, ok := canvasNumber(item["rotation"], -360, 360); !ok {
			return canvasErr("Posisi atau ukuran objek tidak valid.")
		}
		if _, ok := canvasNumber(item["lineWidth"], 1, 16); !ok {
			return canvasErr("Posisi atau ukuran objek tidak valid.")
		}

		color, _ := item["color"].(string)
		fill, _ := item["fill"].(string)
		if !canvasColorRe.MatchString(color) || !canvasFillRe.MatchString(fill) {
			return canvasErr("Warna objek tidak valid.")
		}

		if txtRaw, has := item["text"]; has {
			txt, ok := txtRaw.(string)
			if !ok || utf8.RuneCountInString(txt) > 5000 {
				return canvasErr("Teks maksimal 5.000 karakter.")
			}
		}

		if kind == "image" {
			src, ok := item["src"].(string)
			if !ok || len(src) > 800_000 {
				return canvasErr("Gambar kanvas terlalu besar.")
			}
			m := canvasDataURLRe.FindStringSubmatch(src)
			if len(m) != 3 {
				return canvasErr("Gambar harus PNG, JPEG, atau WebP.")
			}
			rawBytes, decErr := base64.StdEncoding.DecodeString(m[2])
			if decErr != nil {
				return canvasErr("Data gambar tidak valid.")
			}
			validSig := false
			switch m[1] {
			case "png":
				validSig = bytes.HasPrefix(rawBytes, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
			case "jpeg":
				validSig = bytes.HasPrefix(rawBytes, []byte{0xff, 0xd8})
			case "webp":
				validSig = len(rawBytes) >= 12 && bytes.HasPrefix(rawBytes, []byte("RIFF")) && bytes.Equal(rawBytes[8:12], []byte("WEBP"))
			}
			if !validSig {
				return canvasErr("Isi gambar tidak sesuai formatnya.")
			}
		}

		if kind == "task" {
			tid, _ := item["taskId"].(string)
			if strings.TrimSpace(tid) == "" {
				return canvasErr("Kartu tugas harus berasal dari pekerjaan yang sama.")
			}
			referencedTasks[strings.TrimSpace(tid)] = true
		}

		_, hasPaths := item["paths"]
		if canvasPathKinds[kind] || (kind == "stroke" && !hasPaths) {
			if _, ok := validateCanvasPoints(item["points"]); !ok {
				return canvasErr("Goresan atau panah tidak valid.")
			}
		}
		if hasPaths {
			paths, ok := item["paths"].([]any)
			if kind != "stroke" || !ok || len(paths) == 0 || len(paths) > 200 {
				return canvasErr("Gambar pena terlalu panjang atau tidak valid.")
			}
			totalPts := 0
			for _, pRaw := range paths {
				cnt, ok := validateCanvasPoints(pRaw)
				if !ok {
					return canvasErr("Gambar pena terlalu panjang atau tidak valid.")
				}
				totalPts += cnt
			}
			if totalPts > 8000 {
				return canvasErr("Gambar pena terlalu panjang atau tidak valid.")
			}
		}

		if ff, has := item["fontFamily"]; has {
			s, ok := ff.(string)
			if !ok || !canvasFontFamilies[s] {
				return canvasErr("Pengaturan font tidak valid.")
			}
		}
		if fs, has := item["fontSize"]; has {
			if _, ok := canvasNumber(fs, 8, 160); !ok {
				return canvasErr("Pengaturan font tidak valid.")
			}
		}
		if fw, has := item["fontWeight"]; has {
			w, ok := canvasNumber(fw, 400, 700)
			if !ok || (w != 400 && w != 600 && w != 700) {
				return canvasErr("Pengaturan font tidak valid.")
			}
		}
		if it, has := item["italic"]; has {
			if _, ok := it.(bool); !ok {
				return canvasErr("Pengaturan font tidak valid.")
			}
		}
		if ta, has := item["textAlign"]; has {
			s, ok := ta.(string)
			if !ok || !canvasTextAligns[s] {
				return canvasErr("Pengaturan font tidak valid.")
			}
		}

		for _, key := range []string{"fromId", "toId"} {
			if v, has := item[key]; has {
				ref, ok := v.(string)
				if !ok || ref == id {
					return canvasErr("Hubungan objek tidak valid.")
				}
			}
		}
	}

	if len(referencedTasks) > 0 {
		allTasks, err := uc.tasks.List(ctx, orgID, "", false)
		if err != nil {
			return err
		}
		sameProject := make(map[string]bool, len(allTasks))
		for _, t := range allTasks {
			if t.ProjectID == projectID {
				sameProject[t.ID] = true
			}
		}
		for tid := range referencedTasks {
			if !sameProject[tid] {
				return canvasErr("Kartu tugas harus berasal dari pekerjaan yang sama.")
			}
		}
	}

	for _, item := range elements {
		for _, key := range []string{"fromId", "toId"} {
			if ref, _ := item[key].(string); ref != "" && !ids[ref] {
				return canvasErr("Objek penghubung tidak ditemukan.")
			}
		}
	}

	rawBytes, err := json.Marshal(elements)
	if err != nil || len(rawBytes) > MaxCanvasJSONBytes {
		return canvasErr("Kanvas terlalu besar. Hapus gambar yang tidak diperlukan.")
	}
	return nil
}
