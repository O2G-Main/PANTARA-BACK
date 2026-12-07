package usecase

import (
	"context"
	"net/mail"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/Orang2-BU/pantara-back/internal/adapters/outbound/sqlstore"
	"github.com/Orang2-BU/pantara-back/internal/application/port"
	"github.com/Orang2-BU/pantara-back/internal/domain/auth"
	"github.com/Orang2-BU/pantara-back/internal/domain/errs"
	"github.com/Orang2-BU/pantara-back/internal/domain/notification"
	"github.com/Orang2-BU/pantara-back/internal/domain/workspace"
)

// HubOverview bundles synchronized division hubs, workspace announcements, and participant directory.
type HubOverview struct {
	Departments   []workspace.Department     `json:"departments"`
	Announcements []workspace.Announcement   `json:"announcements"`
	Directory     []workspace.DirectoryEntry `json:"directory"`
}

// HubUseCase manages Collaboration Hub department guests, organization announcements, and directory lookups.
type HubUseCase struct {
	tx      port.TxManager
	ws      port.WorkspaceRepository
	members port.MemberRepository
	hr      port.HRRepository
	hub     port.HubRepository
	auth    port.AuthRepository
	notifs  port.NotificationRepository
	bus     port.EventBus
	clock   port.Clock
}

// NewHubUseCase constructs a HubUseCase with persistence, notifications, and realtime event broadcasting.
func NewHubUseCase(
	tx port.TxManager,
	ws port.WorkspaceRepository,
	members port.MemberRepository,
	hr port.HRRepository,
	hub port.HubRepository,
	authRepo port.AuthRepository,
	notifs port.NotificationRepository,
	bus port.EventBus,
	clock port.Clock,
) *HubUseCase {
	return &HubUseCase{
		tx:      tx,
		ws:      ws,
		members: members,
		hr:      hr,
		hub:     hub,
		auth:    authRepo,
		notifs:  notifs,
		bus:     bus,
		clock:   clock,
	}
}

func (uc *HubUseCase) publish(ctx context.Context, orgID, evtType string) {
	if uc.bus != nil {
		uc.bus.Publish(ctx, port.Event{OrganizationID: orgID, Type: evtType})
	}
}

// canonicalHubEmail maps legacy admin/manajer emails consistently with frontend hubEmail().
func canonicalHubEmail(email string) string {
	lower := strings.ToLower(strings.TrimSpace(email))
	if lower == "krisna@pantara.id" || lower == "manajer@pantara.id" {
		return "manager@pantara.id"
	}
	return lower
}

// SyncDepartments guarantees every active division / member division has a persistent Department hub record.
func (uc *HubUseCase) SyncDepartments(ctx context.Context, orgID string) ([]workspace.Department, error) {
	existing, err := uc.hub.ListDepartments(ctx, orgID)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]workspace.Department, len(existing))
	byID := make(map[string]workspace.Department, len(existing))
	for _, d := range existing {
		byName[strings.ToLower(strings.TrimSpace(d.Name))] = d
		byID[d.ID] = d
	}

	divs, err := uc.hr.ListDivisions(ctx, orgID)
	if err != nil {
		return nil, err
	}
	now := uc.clock.Now().UTC()
	out := make([]workspace.Department, 0, len(existing)+len(divs))
	out = append(out, existing...)
	for _, div := range divs {
		name := strings.TrimSpace(div)
		if name == "" {
			continue
		}
		if _, ok := byName[strings.ToLower(name)]; ok {
			continue
		}
		id := sqlstore.DepartmentIDForName(name)
		for {
			if _, taken := byID[id]; !taken {
				break
			}
			id += "-"
		}
		dept := workspace.Department{
			ID:             id,
			OrganizationID: orgID,
			Name:           name,
			Guests:         []string{},
		}
		if err := uc.hub.UpsertDepartment(ctx, dept, now); err != nil {
			return nil, err
		}
		byName[strings.ToLower(name)] = dept
		byID[id] = dept
		out = append(out, dept)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// ListDirectory collects active member and manager/HR accounts for Hub guest picking.
func (uc *HubUseCase) ListDirectory(ctx context.Context, orgID string) ([]workspace.DirectoryEntry, error) {
	period, err := uc.ws.GetActivePeriod(ctx, orgID)
	if err != nil {
		return nil, err
	}
	members, err := uc.members.List(ctx, orgID, period.ID, false)
	if err != nil {
		return nil, err
	}
	users, err := uc.auth.ListUsersByOrg(ctx, orgID)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]workspace.DirectoryEntry, len(members)+len(users))
	for _, m := range members {
		email := strings.ToLower(strings.TrimSpace(m.Email))
		if email == "" {
			continue
		}
		seen[email] = workspace.DirectoryEntry{
			Email:    email,
			Name:     m.Name,
			Role:     string(m.Access),
			MemberID: m.ID,
		}
	}
	for _, u := range users {
		if !u.IsActive {
			continue
		}
		email := strings.ToLower(strings.TrimSpace(u.Email))
		if email == "" {
			continue
		}
		if _, ok := seen[email]; !ok {
			seen[email] = workspace.DirectoryEntry{
				Email:    email,
				Name:     u.Name,
				Role:     string(u.Role),
				MemberID: u.MemberID,
			}
		}
	}
	out := make([]workspace.DirectoryEntry, 0, len(seen))
	for _, entry := range seen {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// GetOverview returns the complete Hub snapshot authorized for the caller.
func (uc *HubUseCase) GetOverview(ctx context.Context, claims auth.Claims) (HubOverview, error) {
	depts, err := uc.SyncDepartments(ctx, claims.OrganizationID)
	if err != nil {
		return HubOverview{}, err
	}
	announcements, err := uc.hub.ListAnnouncements(ctx, claims.OrganizationID)
	if err != nil {
		return HubOverview{}, err
	}
	var dir []workspace.DirectoryEntry
	if claims.Role.CanManage() || claims.Role.IsHR() {
		dir, err = uc.ListDirectory(ctx, claims.OrganizationID)
		if err != nil {
			return HubOverview{}, err
		}
	}
	return HubOverview{
		Departments:   depts,
		Announcements: announcements,
		Directory:     dir,
	}, nil
}

// SetDepartmentGuest adds or removes an invited guest email from a division hub.
func (uc *HubUseCase) SetDepartmentGuest(ctx context.Context, claims auth.Claims, deptID, email string, add bool) (workspace.Department, error) {
	email = canonicalHubEmail(email)
	if _, err := mail.ParseAddress(email); err != nil || email == "" {
		return workspace.Department{}, errs.Validation("Format email peserta Hub tidak valid.")
	}
	if _, err := uc.SyncDepartments(ctx, claims.OrganizationID); err != nil {
		return workspace.Department{}, err
	}
	dept, err := uc.hub.GetDepartment(ctx, claims.OrganizationID, deptID)
	if err != nil {
		return workspace.Department{}, err
	}
	next := make([]string, 0, len(dept.Guests)+1)
	seen := make(map[string]struct{}, len(dept.Guests)+1)
	for _, g := range dept.Guests {
		norm := canonicalHubEmail(g)
		if norm == email && !add {
			continue
		}
		if _, dup := seen[norm]; !dup {
			seen[norm] = struct{}{}
			next = append(next, norm)
		}
	}
	if add {
		if _, dup := seen[email]; !dup {
			next = append(next, email)
		}
	}
	sort.Strings(next)
	dept.Guests = next
	if err := uc.hub.UpsertDepartment(ctx, dept, uc.clock.Now().UTC()); err != nil {
		return workspace.Department{}, err
	}
	uc.publish(ctx, claims.OrganizationID, "hub_updated")
	return dept, nil
}

// SaveAnnouncement creates a new organization announcement or edits an existing one authored by the caller.
func (uc *HubUseCase) SaveAnnouncement(ctx context.Context, claims auth.Claims, id, title, body string) (workspace.Announcement, error) {
	title = strings.TrimSpace(title)
	body = strings.TrimSpace(body)
	if len([]rune(title)) == 0 || len([]rune(title)) > 160 {
		return workspace.Announcement{}, errs.Validation("Judul pengumuman wajib diisi (maksimal 160 karakter).")
	}
	if len([]rune(body)) == 0 || len([]rune(body)) > 4000 {
		return workspace.Announcement{}, errs.Validation("Isi pengumuman wajib diisi (maksimal 4000 karakter).")
	}

	id = strings.TrimSpace(id)
	isNew := id == ""
	now := uc.clock.Now().UTC()
	var post workspace.Announcement
	var notices []notification.Notice

	err := uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		if !isNew {
			existing, getErr := uc.hub.GetAnnouncement(txCtx, claims.OrganizationID, id)
			if getErr == nil {
				if canonicalHubEmail(existing.Email) != canonicalHubEmail(claims.Email) {
					return errs.Forbidden("Hanya pembuat pengumuman yang dapat mengubah isinya.")
				}
				post = existing
			} else if errs.KindOf(getErr) == errs.KindNotFound {
				post = workspace.Announcement{
					ID:             id,
					OrganizationID: claims.OrganizationID,
					Author:         claims.Name,
					Email:          canonicalHubEmail(claims.Email),
					At:             now.Format("2006-01-02T15:04:05Z07:00"),
				}
				isNew = true
			} else {
				return getErr
			}
		} else {
			post = workspace.Announcement{
				ID:             uuid.NewString(),
				OrganizationID: claims.OrganizationID,
				Author:         claims.Name,
				Email:          canonicalHubEmail(claims.Email),
				At:             now.Format("2006-01-02T15:04:05Z07:00"),
			}
		}
		post.Title = title
		post.Body = body

		if err := uc.hub.SaveAnnouncement(txCtx, post, now); err != nil {
			return err
		}
		if isNew && uc.notifs != nil {
			users, _ := uc.auth.ListUsersByOrg(txCtx, claims.OrganizationID)
			for _, u := range users {
				if !u.IsActive || u.ID == claims.UserID {
					continue
				}
				notices = append(notices, notification.Notice{
					ID:             "hub-ann-" + post.ID + "-" + u.ID,
					OrganizationID: claims.OrganizationID,
					UserID:         u.ID,
					Title:          "Pengumuman baru: " + post.Title,
					Subtitle:       post.Author + " menerbitkan pengumuman di Hub",
					Href:           "/hub?tab=news",
					Kind:           notification.KindReminder,
					CreatedAt:      now,
				})
			}
		}
		return nil
	})
	if err != nil {
		return workspace.Announcement{}, err
	}
	for _, n := range notices {
		_ = uc.notifs.Upsert(ctx, n)
	}
	uc.publish(ctx, claims.OrganizationID, "hub_updated")
	if len(notices) > 0 {
		uc.publish(ctx, claims.OrganizationID, "notification")
	}
	return post, nil
}

// DeleteAnnouncement removes an organization announcement if requested by the author or a Manager.
func (uc *HubUseCase) DeleteAnnouncement(ctx context.Context, claims auth.Claims, id string) error {
	post, err := uc.hub.GetAnnouncement(ctx, claims.OrganizationID, id)
	if err != nil {
		return err
	}
	if canonicalHubEmail(post.Email) != canonicalHubEmail(claims.Email) && !claims.Role.CanManage() {
		return errs.Forbidden("Hanya pembuat pengumuman atau Manager yang dapat menarik pengumuman.")
	}
	if err := uc.hub.DeleteAnnouncement(ctx, claims.OrganizationID, id); err != nil {
		return err
	}
	uc.publish(ctx, claims.OrganizationID, "hub_updated")
	return nil
}
