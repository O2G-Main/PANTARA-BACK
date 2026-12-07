package sqlstore

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Orang2-BU/pantara-back/internal/domain/errs"
	"github.com/Orang2-BU/pantara-back/internal/domain/resolution"
	"github.com/Orang2-BU/pantara-back/internal/domain/workspace"
)

// GetCanvas loads the collaborative whiteboard document for a project, returning an empty revision-0 canvas when unset.
func (r ProjectRepo) GetCanvas(ctx context.Context, orgID, projectID string) (workspace.CanvasDocument, error) {
	var doc workspace.CanvasDocument
	var elementsRaw string
	err := r.exec(ctx).QueryRowContext(ctx, r.q(`
		SELECT schema_version, project_id, revision, elements_json, updated_by, updated_at
		FROM project_canvases WHERE organization_id = $1 AND project_id = $2
	`), orgID, projectID).Scan(&doc.SchemaVersion, &doc.ProjectID, &doc.Revision, &elementsRaw, &doc.UpdatedBy, &doc.UpdatedAt)
	if err != nil {
		if isNoRows(err) {
			return workspace.CanvasDocument{
				SchemaVersion: 1,
				ProjectID:     projectID,
				Revision:      0,
				Elements:      []map[string]any{},
				UpdatedAt:     "",
				UpdatedBy:     "",
			}, nil
		}
		return workspace.CanvasDocument{}, err
	}
	if err := json.Unmarshal([]byte(elementsRaw), &doc.Elements); err != nil || doc.Elements == nil {
		doc.Elements = []map[string]any{}
	}
	return doc, nil
}

// SaveCanvas atomically checks the expected revision lock and writes the updated canvas document.
func (r ProjectRepo) SaveCanvas(ctx context.Context, orgID, projectID string, expectedRev int, doc workspace.CanvasDocument) (workspace.CanvasDocument, error) {
	var saved workspace.CanvasDocument
	err := r.WithinTx(ctx, func(txCtx context.Context) error {
		ex := r.exec(txCtx)
		var currentRev int
		err := ex.QueryRowContext(txCtx, r.q(`
			SELECT revision FROM project_canvases WHERE organization_id = $1 AND project_id = $2`+r.forUpdate()),
			orgID, projectID,
		).Scan(&currentRev)
		if err != nil && !isNoRows(err) {
			return err
		}
		if expectedRev != currentRev {
			return errs.WithCode(errs.KindConflict, "canvas_conflict", "Kanvas berubah di sesi lain. Unduh salinan Anda, lalu muat versi terbaru.")
		}
		if doc.Elements == nil {
			doc.Elements = []map[string]any{}
		}
		raw, err := json.Marshal(doc.Elements)
		if err != nil {
			return errs.Validation("Objek kanvas tidak valid.")
		}
		doc.SchemaVersion = 1
		doc.ProjectID = projectID
		doc.Revision = currentRev + 1
		if _, err := ex.ExecContext(txCtx, r.q(`
			INSERT INTO project_canvases (organization_id, project_id, schema_version, revision, elements_json, updated_by, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (organization_id, project_id) DO UPDATE SET
				schema_version = EXCLUDED.schema_version,
				revision = EXCLUDED.revision,
				elements_json = EXCLUDED.elements_json,
				updated_by = EXCLUDED.updated_by,
				updated_at = EXCLUDED.updated_at
		`), orgID, projectID, doc.SchemaVersion, doc.Revision, string(raw), doc.UpdatedBy, doc.UpdatedAt); err != nil {
			return err
		}
		saved = doc
		return nil
	})
	return saved, err
}

// ResolutionRepo implements port.ResolutionRepository over Postgres and SQLite.
type ResolutionRepo struct{ *Store }

func (r ResolutionRepo) List(ctx context.Context, orgID string) ([]resolution.Plan, error) {
	rows, err := r.exec(ctx).QueryContext(ctx, r.q(`
		SELECT data_json FROM resolution_plans WHERE organization_id = $1 ORDER BY updated_at DESC, id DESC
	`), orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]resolution.Plan, 0)
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var plan resolution.Plan
		if err := json.Unmarshal([]byte(raw), &plan); err == nil {
			if plan.Approvals == nil {
				plan.Approvals = []resolution.Approval{}
			}
			if plan.Input.Changes == nil {
				plan.Input.Changes = []resolution.Change{}
			}
			out = append(out, plan)
		}
	}
	return out, rows.Err()
}

func (r ResolutionRepo) getOne(ctx context.Context, orgID, id, suffix string) (resolution.Plan, error) {
	var raw string
	err := r.exec(ctx).QueryRowContext(ctx, r.q(`
		SELECT data_json FROM resolution_plans WHERE organization_id = $1 AND id = $2`+suffix),
		orgID, id,
	).Scan(&raw)
	if err != nil {
		if isNoRows(err) {
			return resolution.Plan{}, errs.NotFound("Rencana tidak ditemukan.")
		}
		return resolution.Plan{}, err
	}
	var plan resolution.Plan
	if err := json.Unmarshal([]byte(raw), &plan); err != nil {
		return resolution.Plan{}, errs.Internal("gagal membaca rencana penyesuaian", err)
	}
	if plan.Approvals == nil {
		plan.Approvals = []resolution.Approval{}
	}
	if plan.Input.Changes == nil {
		plan.Input.Changes = []resolution.Change{}
	}
	return plan, nil
}

func (r ResolutionRepo) Get(ctx context.Context, orgID, id string) (resolution.Plan, error) {
	return r.getOne(ctx, orgID, id, "")
}

func (r ResolutionRepo) GetForUpdate(ctx context.Context, orgID, id string) (resolution.Plan, error) {
	return r.getOne(ctx, orgID, id, r.forUpdate())
}

func (r ResolutionRepo) Save(ctx context.Context, orgID string, plan resolution.Plan) error {
	if plan.Approvals == nil {
		plan.Approvals = []resolution.Approval{}
	}
	if plan.Input.Changes == nil {
		plan.Input.Changes = []resolution.Change{}
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	createdAt := plan.CreatedAt
	if createdAt == "" {
		createdAt = time.Now().UTC().Format(time.RFC3339)
	}
	_, err = r.exec(ctx).ExecContext(ctx, r.q(`
		INSERT INTO resolution_plans (organization_id, id, task_id, creator_email, status, data_json, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (organization_id, id) DO UPDATE SET
			task_id = EXCLUDED.task_id,
			status = EXCLUDED.status,
			data_json = EXCLUDED.data_json,
			updated_at = EXCLUDED.updated_at
	`), orgID, plan.ID, plan.Input.TaskID, plan.CreatedBy, plan.Status, string(raw), createdAt, plan.UpdatedAt)
	return err
}
