package usecase

import (
	"context"
	"strings"

	"github.com/Orang2-BU/pantara-back/internal/application/port"
	"github.com/Orang2-BU/pantara-back/internal/domain/auth"
	"github.com/Orang2-BU/pantara-back/internal/domain/errs"
	"github.com/Orang2-BU/pantara-back/internal/domain/member"
	"github.com/Orang2-BU/pantara-back/internal/domain/task"
)

func resolveManagerDivisionScope(ctx context.Context, hr port.HRRepository, claims auth.Claims) (division string, enforced bool, err error) {
	if claims.Role != auth.RoleManager || hr == nil {
		return "", false, nil
	}
	div, err := hr.GetManagedDivision(ctx, claims.OrganizationID, claims.Email)
	if err != nil {
		return "", false, err
	}
	return strings.TrimSpace(div), true, nil
}

func memberInDivision(m member.Member, division string) bool {
	return division != "" && m.IsActive && strings.EqualFold(strings.TrimSpace(m.Division), strings.TrimSpace(division))
}

func taskInManagerDivision(t task.Task, division string, memberByID map[string]member.Member, managerEmail string) bool {
	if division == "" {
		return false
	}
	if strings.TrimSpace(t.Division) != "" && !strings.EqualFold(strings.TrimSpace(t.Division), division) {
		return false
	}
	if len(t.Assignments) == 0 && strings.TrimSpace(t.ManagerEmail) == "" && strings.TrimSpace(t.Division) == "" {
		return false
	}
	if strings.TrimSpace(t.Division) == "" && len(t.Assignments) == 0 && !strings.EqualFold(strings.TrimSpace(t.ManagerEmail), strings.TrimSpace(managerEmail)) {
		return false
	}
	for _, a := range t.Assignments {
		m, ok := memberByID[a.MemberID]
		if !ok || !memberInDivision(m, division) {
			return false
		}
	}
	return true
}

func requireManagerMemberScope(ctx context.Context, hr port.HRRepository, claims auth.Claims, m member.Member) error {
	div, enforced, err := resolveManagerDivisionScope(ctx, hr, claims)
	if err != nil {
		return err
	}
	if !enforced {
		return nil
	}
	if div == "" {
		return errs.Forbidden("HR belum menetapkan divisi Anda.")
	}
	if !strings.EqualFold(strings.TrimSpace(m.Division), div) {
		return errs.Forbidden("Anggota berada di luar divisi Anda.")
	}
	return nil
}
