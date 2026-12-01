package sqlstore

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"github.com/Orang2-BU/pantara-back/internal/domain/errs"
	"github.com/Orang2-BU/pantara-back/internal/domain/workspace"
)

// HubRepo implements port.HubRepository over Postgres and SQLite.
type HubRepo struct{ *Store }

// DepartmentIDForName produces the canonical deterministic hub identifier matching frontend encodeURIComponent.
func DepartmentIDForName(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	escaped := strings.ReplaceAll(url.PathEscape(trimmed), "+", "%2B")
	return "div-" + escaped
}

func (r HubRepo) ListDepartments(ctx context.Context, orgID string) ([]workspace.Department, error) {
	rows, err := r.exec(ctx).QueryContext(ctx, r.q(`
		SELECT organization_id, id, name, guests_json FROM departments WHERE organization_id = $1 ORDER BY name ASC
	`), orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]workspace.Department, 0)
	for rows.Next() {
		var d workspace.Department
		var raw string
		if err := rows.Scan(&d.OrganizationID, &d.ID, &d.Name, &raw); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(raw), &d.Guests)
		if d.Guests == nil {
			d.Guests = []string{}
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (r HubRepo) GetDepartment(ctx context.Context, orgID, id string) (workspace.Department, error) {
	var d workspace.Department
	var raw string
	err := r.exec(ctx).QueryRowContext(ctx, r.q(`
		SELECT organization_id, id, name, guests_json FROM departments WHERE organization_id = $1 AND id = $2
	`), orgID, id).Scan(&d.OrganizationID, &d.ID, &d.Name, &raw)
	if err != nil {
		if isNoRows(err) {
			return workspace.Department{}, errs.NotFound("Hub departemen tidak ditemukan.")
		}
		return workspace.Department{}, err
	}
	_ = json.Unmarshal([]byte(raw), &d.Guests)
	if d.Guests == nil {
		d.Guests = []string{}
	}
	return d, nil
}

func (r HubRepo) UpsertDepartment(ctx context.Context, d workspace.Department, at time.Time) error {
	if d.ID == "" {
		d.ID = DepartmentIDForName(d.Name)
	}
	if d.Guests == nil {
		d.Guests = []string{}
	}
	raw, _ := json.Marshal(d.Guests)
	_, err := r.exec(ctx).ExecContext(ctx, r.q(`
		INSERT INTO departments (organization_id, id, name, guests_json, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (organization_id, id) DO UPDATE SET
			name = EXCLUDED.name,
			guests_json = EXCLUDED.guests_json,
			updated_at = EXCLUDED.updated_at
	`), d.OrganizationID, d.ID, d.Name, string(raw), at, at)
	return err
}

func (r HubRepo) RenameDepartmentByName(ctx context.Context, orgID, oldName, newName string, at time.Time) error {
	_, err := r.exec(ctx).ExecContext(ctx, r.q(`
		UPDATE departments SET name = $1, updated_at = $2 WHERE organization_id = $3 AND LOWER(name) = LOWER($4)
	`), newName, at, orgID, oldName)
	return err
}

func (r HubRepo) ListAnnouncements(ctx context.Context, orgID string) ([]workspace.Announcement, error) {
	rows, err := r.exec(ctx).QueryContext(ctx, r.q(`
		SELECT organization_id, id, title, body, author, email, created_at
		FROM announcements WHERE organization_id = $1 ORDER BY created_at DESC, id DESC
	`), orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]workspace.Announcement, 0)
	for rows.Next() {
		var a workspace.Announcement
		if err := rows.Scan(&a.OrganizationID, &a.ID, &a.Title, &a.Body, &a.Author, &a.Email, &a.At); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (r HubRepo) GetAnnouncement(ctx context.Context, orgID, id string) (workspace.Announcement, error) {
	var a workspace.Announcement
	err := r.exec(ctx).QueryRowContext(ctx, r.q(`
		SELECT organization_id, id, title, body, author, email, created_at
		FROM announcements WHERE organization_id = $1 AND id = $2
	`), orgID, id).Scan(&a.OrganizationID, &a.ID, &a.Title, &a.Body, &a.Author, &a.Email, &a.At)
	if err != nil {
		if isNoRows(err) {
			return workspace.Announcement{}, errs.NotFound("Pengumuman tidak ditemukan.")
		}
		return workspace.Announcement{}, err
	}
	return a, nil
}

func (r HubRepo) SaveAnnouncement(ctx context.Context, a workspace.Announcement, updatedAt time.Time) error {
	_, err := r.exec(ctx).ExecContext(ctx, r.q(`
		INSERT INTO announcements (organization_id, id, title, body, author, email, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (organization_id, id) DO UPDATE SET
			title = EXCLUDED.title,
			body = EXCLUDED.body,
			updated_at = EXCLUDED.updated_at
	`), a.OrganizationID, a.ID, a.Title, a.Body, a.Author, a.Email, a.At, updatedAt)
	return err
}

func (r HubRepo) DeleteAnnouncement(ctx context.Context, orgID, id string) error {
	res, err := r.exec(ctx).ExecContext(ctx, r.q(`
		DELETE FROM announcements WHERE organization_id = $1 AND id = $2
	`), orgID, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errs.NotFound("Pengumuman tidak ditemukan.")
	}
	return nil
}
