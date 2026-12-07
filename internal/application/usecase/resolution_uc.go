package usecase

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/Orang2-BU/pantara-back/internal/application/port"
	"github.com/Orang2-BU/pantara-back/internal/domain/auth"
	"github.com/Orang2-BU/pantara-back/internal/domain/decision"
	"github.com/Orang2-BU/pantara-back/internal/domain/errs"
	"github.com/Orang2-BU/pantara-back/internal/domain/member"
	"github.com/Orang2-BU/pantara-back/internal/domain/notification"
	"github.com/Orang2-BU/pantara-back/internal/domain/resolution"
	"github.com/Orang2-BU/pantara-back/internal/domain/task"
	"github.com/Orang2-BU/pantara-back/internal/domain/workspace"
)

var validStrategies = map[string]bool{
	"reschedule": true,
	"reallocate": true,
	"split":      true,
	"support":    true,
	"staffing":   true,
}

// ResolutionUseCase orchestrates preview, approval workflow, transactional application, and support completion.
type ResolutionUseCase struct {
	tx          port.TxManager
	ws          port.WorkspaceRepository
	comps       port.CompetencyRepository
	members     port.MemberRepository
	tasks       port.TaskRepository
	decs        port.DecisionRepository
	hr          port.HRRepository
	resolutions port.ResolutionRepository
	auth        port.AuthRepository
	notifs      port.NotificationRepository
	bus         port.EventBus
	clock       port.Clock
}

func NewResolutionUseCase(
	tx port.TxManager,
	ws port.WorkspaceRepository,
	comps port.CompetencyRepository,
	members port.MemberRepository,
	tasks port.TaskRepository,
	decs port.DecisionRepository,
	hr port.HRRepository,
	resolutions port.ResolutionRepository,
	authRepo port.AuthRepository,
	notifs port.NotificationRepository,
	bus port.EventBus,
	clock port.Clock,
) *ResolutionUseCase {
	return &ResolutionUseCase{
		tx:          tx,
		ws:          ws,
		comps:       comps,
		members:     members,
		tasks:       tasks,
		decs:        decs,
		hr:          hr,
		resolutions: resolutions,
		auth:        authRepo,
		notifs:      notifs,
		bus:         bus,
		clock:       clock,
	}
}

func (uc *ResolutionUseCase) todayString() string {
	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		loc = time.FixedZone("WIB", 7*3600)
	}
	return uc.clock.Now().In(loc).Format("2006-01-02")
}

func (uc *ResolutionUseCase) publish(ctx context.Context, orgID, evtType, taskID string) {
	if uc.bus != nil {
		uc.bus.Publish(ctx, port.Event{OrganizationID: orgID, Type: evtType, TaskID: taskID})
	}
}

// PlanVisibleTo enforces least-privilege visibility on resolution plans.
func PlanVisibleTo(
	p resolution.Plan,
	claims auth.Claims,
	managedDiv string,
	memberByID map[string]member.Member,
	taskByID map[string]task.Task,
) bool {
	if claims.Role == auth.RoleAdmin {
		return true
	}
	if claims.Role == auth.RoleManager {
		root, ok := taskByID[p.Input.TaskID]
		if !ok {
			return false
		}
		return taskInManagerDivision(root, managedDiv, memberByID, claims.Email)
	}
	if claims.Role.IsHR() {
		for _, a := range p.Approvals {
			if a.Kind == "hr" {
				return true
			}
		}
		return false
	}
	own := claims.MemberID
	if own == "" {
		return false
	}
	for _, a := range p.Approvals {
		if a.MemberID == own {
			return true
		}
	}
	if p.Status == "applied" && p.Audit != nil {
		for _, t := range p.Audit.After {
			for _, asg := range t.Assignments {
				if asg.MemberID == own {
					return true
				}
			}
			for _, sup := range t.SupportAssignments {
				if sup.MemberID == own {
					return true
				}
			}
		}
	}
	return false
}

// SafePlanForActor strips private sibling workloads/HR notes for non-manager/non-HR callers.
func SafePlanForActor(p resolution.Plan, claims auth.Claims, taskByID map[string]task.Task) resolution.Plan {
	if claims.Role.CanManage() || claims.Role.IsHR() {
		return p
	}
	own := claims.MemberID
	cp := p
	changes := make([]resolution.Change, 0)
	for _, c := range p.Input.Changes {
		isMine := c.MemberID != nil && *c.MemberID == own
		if !isMine {
			if t, ok := taskByID[c.TaskID]; ok {
				for _, a := range t.Assignments {
					if a.MemberID == own {
						isMine = true
						break
					}
				}
			}
		}
		if isMine {
			changes = append(changes, c)
		}
	}
	cp.Input.Changes = changes

	parts := make([]resolution.Part, 0)
	for _, part := range p.Input.Parts {
		if part.MemberID == own {
			parts = append(parts, part)
		}
	}
	cp.Input.Parts = parts
	cp.Input.HRRequest = ""
	cp.Audit = nil

	approvals := make([]resolution.Approval, 0)
	for _, a := range p.Approvals {
		if a.MemberID == own {
			approvals = append(approvals, a)
		}
	}
	cp.Approvals = approvals
	return cp
}

type resolutionSnapshot struct {
	today      string
	tasks      []task.Task
	taskByID   map[string]task.Task
	members    []member.Member
	memberByID map[string]member.Member
	settings   workspace.EngineSettings
	hrSettings workspace.HRSettings
	compValid  map[string]bool
	revision   string
}

func computeResolutionRevision(today string, tasks []task.Task, members []member.Member, hrSettings workspace.HRSettings) string {
	ts := make([]task.Task, len(tasks))
	copy(ts, tasks)
	sort.Slice(ts, func(i, j int) bool { return ts[i].ID < ts[j].ID })

	ms := make([]member.Member, len(members))
	copy(ms, members)
	sort.Slice(ms, func(i, j int) bool { return ms[i].ID < ms[j].ID })

	type compactTask struct {
		ID                 string                   `json:"id"`
		Title              string                   `json:"title"`
		Description        string                   `json:"description"`
		StartDate          string                   `json:"startDate"`
		DueDate            string                   `json:"dueDate"`
		DueTime            string                   `json:"dueTime"`
		RemainingHours     float64                  `json:"remainingHours"`
		Status             task.Status              `json:"status"`
		WorkStage          task.WorkStage           `json:"workStage"`
		IsContainer        bool                     `json:"isContainer"`
		ParentTaskID       string                   `json:"parentTaskId"`
		Proposal           bool                     `json:"proposal"`
		Assignments        []task.Assignment        `json:"assignments"`
		SupportAssignments []task.SupportAssignment `json:"supportAssignments"`
		DNA                *task.TaskDNA            `json:"dna"`
	}
	ct := make([]compactTask, len(ts))
	for i, t := range ts {
		ct[i] = compactTask{
			ID: t.ID, Title: t.Title, Description: t.Description,
			StartDate: t.StartDate, DueDate: t.DueDate, DueTime: t.DueTime,
			RemainingHours: t.RemainingHours, Status: t.Status, WorkStage: t.WorkStage,
			IsContainer: t.IsContainer, ParentTaskID: t.ParentTaskID, Proposal: t.Proposal,
			Assignments: t.Assignments, SupportAssignments: t.SupportAssignments, DNA: t.DNA,
		}
	}
	raw, _ := json.Marshal(struct {
		Today      string               `json:"today"`
		Tasks      []compactTask        `json:"tasks"`
		Members    []member.Member      `json:"members"`
		HRSettings workspace.HRSettings `json:"hrSettings"`
	}{
		Today: today, Tasks: ct, Members: ms, HRSettings: hrSettings,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:24]
}

func (uc *ResolutionUseCase) loadSnapshot(ctx context.Context, orgID string) (resolutionSnapshot, error) {
	period, err := uc.ws.GetActivePeriod(ctx, orgID)
	if err != nil {
		return resolutionSnapshot{}, err
	}
	members, err := uc.members.List(ctx, orgID, period.ID, false)
	if err != nil {
		return resolutionSnapshot{}, err
	}
	tasks, err := uc.tasks.List(ctx, orgID, period.ID, false)
	if err != nil {
		return resolutionSnapshot{}, err
	}
	settings, err := uc.ws.GetEngineSettings(ctx, orgID)
	if err != nil {
		return resolutionSnapshot{}, err
	}
	hrSettings := workspace.DefaultHRSettings()
	if uc.hr != nil {
		if hs, hsErr := uc.hr.GetHRSettings(ctx, orgID); hsErr == nil {
			hrSettings = hs
		}
	}
	comps, _ := uc.comps.List(ctx, orgID, false)
	compValid := make(map[string]bool, len(comps))
	for _, c := range comps {
		compValid[c.ID] = true
	}

	mByID := make(map[string]member.Member, len(members))
	for _, m := range members {
		if m.WorkHoursOverride != nil {
			m.WeeklyLimit = *m.WorkHoursOverride
		}
		mByID[m.ID] = m
	}
	tByID := make(map[string]task.Task, len(tasks))
	for _, t := range tasks {
		tByID[t.ID] = t
	}
	today := uc.todayString()
	return resolutionSnapshot{
		today:      today,
		tasks:      tasks,
		taskByID:   tByID,
		members:    members,
		memberByID: mByID,
		settings:   settings,
		hrSettings: hrSettings,
		compValid:  compValid,
		revision:   computeResolutionRevision(today, tasks, members, hrSettings),
	}, nil
}

func validateResolutionInput(in *resolution.Input, compValid map[string]bool) error {
	in.TaskID = strings.TrimSpace(in.TaskID)
	if in.TaskID == "" || len([]rune(in.TaskID)) > 160 {
		return errs.Validation("Tugas rencana tidak valid.")
	}
	if !validStrategies[in.Strategy] {
		return errs.Validation("Strategi penyesuaian tidak valid.")
	}
	if utf8.RuneCountInString(in.Reason) > 4000 {
		return errs.Validation("Alasan penyesuaian maksimal 4000 karakter.")
	}
	if len(in.Changes) > 30 {
		return errs.Validation("Perubahan tugas maksimal 30 entri.")
	}
	for _, c := range in.Changes {
		if strings.TrimSpace(c.TaskID) == "" || len([]rune(c.TaskID)) > 160 {
			return errs.Validation("Identitas tugas perubahan tidak valid.")
		}
		if c.RemainingHours != nil && (math.IsNaN(*c.RemainingHours) || math.IsInf(*c.RemainingHours, 0) || *c.RemainingHours <= 0 || *c.RemainingHours > 10000) {
			return errs.Validation("Estimasi harus berupa jam positif.")
		}
		if c.Description != nil && utf8.RuneCountInString(*c.Description) > 4000 {
			return errs.Validation("Deskripsi maksimal 4000 karakter.")
		}
		if c.Requirements != nil {
			if len(*c.Requirements) > 30 {
				return errs.Validation("Kebutuhan tugas maksimal 30 kompetensi.")
			}
			for _, req := range *c.Requirements {
				if !compValid[req.CompetencyID] || req.Level < 0 || req.Level > 3 || req.P < 0 || req.P > 1 || utf8.RuneCountInString(req.Quote) > 4000 {
					return errs.Validation("Kebutuhan tugas tidak valid.")
				}
			}
		}
	}
	if len(in.Parts) > 20 {
		return errs.Validation("Daftar bagian tugas maksimal 20 bagian.")
	}
	for _, p := range in.Parts {
		if strings.TrimSpace(p.ID) == "" || utf8.RuneCountInString(p.ID) > 160 ||
			utf8.RuneCountInString(p.Title) > 255 || utf8.RuneCountInString(p.Description) > 4000 ||
			p.Hours <= 0 || p.Hours > 10000 || !ymdDateRe.MatchString(p.DueDate) {
			return errs.Validation("Format bagian tugas tidak valid.")
		}
		for _, item := range p.Checklist {
			if utf8.RuneCountInString(item) > 1000 {
				return errs.Validation("Langkah checklist maksimal 1000 karakter.")
			}
		}
		for _, req := range p.Requirements {
			if !compValid[req.CompetencyID] || req.Level < 0 || req.Level > 3 || req.P < 0 || req.P > 1 {
				return errs.Validation("Kebutuhan bagian tugas tidak valid.")
			}
		}
	}
	if in.Support != nil {
		if strings.TrimSpace(in.Support.MemberID) == "" || in.Support.Hours <= 0 || in.Support.Hours > 10000 || utf8.RuneCountInString(in.Support.Note) > 4000 {
			return errs.Validation("Detail pendamping tidak valid.")
		}
	}
	if utf8.RuneCountInString(in.HRRequest) > 4000 {
		return errs.Validation("Permintaan HR maksimal 4000 karakter.")
	}
	return nil
}

func (uc *ResolutionUseCase) requireInputScope(ctx context.Context, claims auth.Claims, snap resolutionSnapshot, in resolution.Input) error {
	if !claims.Role.CanManage() {
		return errs.Forbidden("Hanya Manager yang dapat mengelola rencana penyesuaian.")
	}
	div, enforced, err := resolveManagerDivisionScope(ctx, uc.hr, claims)
	if err != nil {
		return err
	}
	root, ok := snap.taskByID[in.TaskID]
	if !ok {
		return errs.NotFound("Tugas tidak ditemukan.")
	}
	if !enforced {
		return nil
	}
	if div == "" || !taskInManagerDivision(root, div, snap.memberByID, claims.Email) {
		return errs.Forbidden("Tugas berada di luar divisi Anda.")
	}
	checkMember := func(mid string) error {
		if mid == "" {
			return nil
		}
		m, ok := snap.memberByID[mid]
		if !ok || m.Access != auth.RoleMember || !memberInDivision(m, div) {
			return errs.Forbidden("Rencana atau penerima berada di luar divisi Anda.")
		}
		return nil
	}
	for _, c := range in.Changes {
		if c.MemberID != nil {
			if err := checkMember(*c.MemberID); err != nil {
				return err
			}
		}
	}
	for _, p := range in.Parts {
		if err := checkMember(p.MemberID); err != nil {
			return err
		}
	}
	if in.Support != nil {
		if err := checkMember(in.Support.MemberID); err != nil {
			return err
		}
	}
	return nil
}

func isTaskMutableForResolution(t task.Task, ok bool) bool {
	return ok && !t.IsContainer && t.Status != task.StatusDone && t.WorkStage != task.WorkStageReview && !t.Proposal
}

func taskShareForMember(t task.Task, memberID string) float64 {
	if t.IsContainer || t.Proposal || (t.Status != task.StatusRunning && t.Status != task.StatusWaiting) {
		return 0
	}
	var total, own float64
	for _, a := range t.Assignments {
		total += a.Hours
		if a.MemberID == memberID {
			own += a.Hours
		}
	}
	var base float64
	if total > 0 {
		base = t.RemainingHours * own / total
	}
	for _, s := range t.SupportAssignments {
		if s.MemberID == memberID && s.CompletedAt == "" {
			base += s.Hours
		}
	}
	return base
}

func calendarDays(startYMD, endYMD string) []string {
	s, err1 := time.Parse("2006-01-02", startYMD)
	e, err2 := time.Parse("2006-01-02", endYMD)
	if err1 != nil || err2 != nil || s.After(e) {
		return nil
	}
	out := make([]string, 0, int(e.Sub(s).Hours()/24)+1)
	for cur := s; !cur.After(e); cur = cur.AddDate(0, 0, 1) {
		out = append(out, cur.Format("2006-01-02"))
	}
	return out
}

func effectiveAvailableForResolution(m member.Member, hrSettings workspace.HRSettings) float64 {
	if m.AvailableHours == nil {
		return 0
	}
	avail := *m.AvailableHours
	if m.EmploymentType == member.EmploymentFreelancer {
		return avail
	}
	reserve := hrSettings.ReserveHours
	if m.ReserveHoursOverride != nil {
		reserve = *m.ReserveHoursOverride
	}
	return math.Max(0, avail-reserve)
}

func evaluateResolutionPreview(snap resolutionSnapshot, in resolution.Input, at string) resolution.Preview {
	blocked := make([]string, 0)
	warnings := make([]string, 0)
	approvals := make([]resolution.Approval, 0)
	changesMap := make(map[string]task.Task)

	addBlocker := func(msg string) {
		for _, b := range blocked {
			if b == msg {
				return
			}
		}
		blocked = append(blocked, msg)
	}
	addWarning := func(msg string) {
		for _, w := range warnings {
			if w == msg {
				return
			}
		}
		warnings = append(warnings, msg)
	}
	buildResult := func() resolution.Preview {
		after := make(map[string]task.Task, len(snap.taskByID)+len(changesMap))
		for k, v := range snap.taskByID {
			after[k] = v
		}
		for k, v := range changesMap {
			after[k] = v
		}
		affected := make(map[string]bool)
		collectAffected := func(t task.Task) {
			for _, a := range t.Assignments {
				if _, ok := snap.memberByID[a.MemberID]; ok {
					affected[a.MemberID] = true
				}
			}
			for _, s := range t.SupportAssignments {
				if _, ok := snap.memberByID[s.MemberID]; ok {
					affected[s.MemberID] = true
				}
			}
		}
		changeList := make([]task.Task, 0, len(changesMap))
		for id, ch := range changesMap {
			collectAffected(ch)
			if orig, ok := snap.taskByID[id]; ok {
				collectAffected(orig)
			}
			changeList = append(changeList, ch)
		}
		sort.Slice(changeList, func(i, j int) bool { return changeList[i].ID < changeList[j].ID })

		affectedIDs := make([]string, 0, len(affected))
		for mid := range affected {
			affectedIDs = append(affectedIDs, mid)
		}
		sort.Strings(affectedIDs)

		impacts := make([]resolution.Impact, 0, len(affectedIDs))
		for _, mid := range affectedIDs {
			var beforeHrs, afterHrs float64
			for _, t := range snap.taskByID {
				beforeHrs += taskShareForMember(t, mid)
			}
			for _, t := range after {
				afterHrs += taskShareForMember(t, mid)
			}
			var availPtr *float64
			if m, ok := snap.memberByID[mid]; ok && m.AvailableHours != nil {
				v := effectiveAvailableForResolution(m, snap.hrSettings)
				availPtr = &v
			}
			impacts = append(impacts, resolution.Impact{
				MemberID:  mid,
				Before:    beforeHrs,
				After:     afterHrs,
				Available: availPtr,
			})
		}
		return resolution.Preview{
			Revision:  snap.revision,
			Blockers:  blocked,
			Warnings:  warnings,
			Impacts:   impacts,
			Changes:   changeList,
			Approvals: approvals,
			Summary:   "Periksa perubahan dan dampaknya sebelum menetapkan rencana.",
		}
	}

	root, rootOK := snap.taskByID[in.TaskID]
	if !isTaskMutableForResolution(root, rootOK) {
		addBlocker("Tugas tidak tersedia untuk penyesuaian.")
		return buildResult()
	}
	if len([]rune(strings.TrimSpace(in.Reason))) < 10 {
		addBlocker("Jelaskan alasan penyesuaian minimal 10 karakter.")
	}
	seenChangeID := make(map[string]bool)
	for _, c := range in.Changes {
		if seenChangeID[c.TaskID] {
			addBlocker("Satu tugas tidak boleh diubah dua kali.")
		}
		seenChangeID[c.TaskID] = true
		if c.TaskID != root.ID {
			addBlocker("Rencana hanya boleh mengubah tugas yang sedang dibuka.")
		}
	}
	if in.Strategy == "split" && len(in.Changes) > 0 {
		addBlocker("Pemecahan tidak boleh mengubah tugas lain sekaligus.")
	}
	if in.Strategy != "split" && len(in.Parts) > 0 {
		addBlocker("Bagian tugas hanya digunakan saat memecah tugas.")
	}
	if in.Strategy != "support" && in.Support != nil {
		addBlocker("Pendamping hanya digunakan saat menambah pendamping.")
	}
	if in.Strategy != "staffing" && strings.TrimSpace(in.HRRequest) != "" {
		addBlocker("Permintaan HR hanya digunakan saat mencari bantuan.")
	}
	primary := ""
	if len(root.Assignments) > 0 {
		primary = root.Assignments[0].MemberID
	}
	if (in.Strategy == "reschedule" || in.Strategy == "support") && len(in.Changes) > 0 {
		for _, c := range in.Changes {
			if c.MemberID != nil && *c.MemberID != primary {
				addBlocker("Cara ini tidak boleh mengganti penanggung jawab utama.")
			}
		}
	}
	if in.Strategy != "reschedule" {
		for _, c := range in.Changes {
			if (c.StartDate != nil && *c.StartDate != root.StartDate) ||
				(c.DueDate != nil && *c.DueDate != root.DueDate) ||
				(c.DueTime != nil && *c.DueTime != root.DueTime) ||
				(c.RemainingHours != nil && *c.RemainingHours != root.RemainingHours) ||
				(c.Description != nil && *c.Description != root.Description) ||
				c.Requirements != nil {
				addBlocker("Jadwal, estimasi, dan kebutuhan hanya diubah melalui penyesuaian jadwal / lingkup.")
			}
		}
	}
	if (in.Strategy == "reallocate" || in.Strategy == "staffing") && len(in.Changes) > 0 && strings.TrimSpace(in.HRRequest) == "" {
		samePrimary := true
		for _, c := range in.Changes {
			if c.MemberID != nil && *c.MemberID != primary {
				samePrimary = false
				break
			}
		}
		if samePrimary {
			addBlocker("Pilih penanggung jawab baru yang berbeda dari penerima saat ini.")
		}
	}
	if in.Strategy == "split" {
		for _, s := range root.SupportAssignments {
			if s.CompletedAt == "" {
				addBlocker("Selesaikan bantuan pendamping sebelum membagi tugas agar lingkup bantuannya tidak hilang.")
				break
			}
		}
	}
	if hrReq := strings.TrimSpace(in.HRRequest); hrReq != "" && len([]rune(hrReq)) < 10 {
		addBlocker("Jelaskan kebutuhan bantuan HR minimal 10 karakter.")
	}
	if len(blocked) > 0 {
		return buildResult()
	}

	for _, ch := range in.Changes {
		src, ok := snap.taskByID[ch.TaskID]
		if !isTaskMutableForResolution(src, ok) {
			addBlocker("Ada tugas yang tidak dapat diubah atau berada di luar ruang kerja.")
			continue
		}
		nxt := src
		if ch.StartDate != nil {
			nxt.StartDate = *ch.StartDate
		}
		if ch.DueDate != nil {
			nxt.DueDate = *ch.DueDate
		}
		if ch.DueTime != nil {
			nxt.DueTime = *ch.DueTime
		}
		if ch.RemainingHours != nil {
			nxt.RemainingHours = *ch.RemainingHours
		}
		if ch.Description != nil {
			nxt.Description = *ch.Description
		}
		reqConfirmed := ch.RequirementsConfirmed != nil && *ch.RequirementsConfirmed
		if ch.Requirements != nil && !reqConfirmed {
			addBlocker("Konfirmasi keahlian setelah kebutuhan diubah.")
		}
		descChanged := ch.Description != nil && strings.TrimSpace(*ch.Description) != strings.TrimSpace(src.Description)
		if ch.Requirements != nil || descChanged {
			var nextDNA task.TaskDNA
			if src.DNA != nil {
				nextDNA = *src.DNA
			}
			normalizeDNASlices(&nextDNA)
			if ch.Requirements != nil {
				nextDNA.Requirements = *ch.Requirements
			}
			nextDNA.EffortHours = nxt.RemainingHours
			nextDNA.Confirmed = reqConfirmed
			nextDNA.Model = "manager-confirmed"
			nextDNA.Prompt = "resolution-v1"
			nxt.DNA = &nextDNA
		}
		if ch.MemberID != nil && *ch.MemberID != "" {
			nxt.Assignments = []task.Assignment{{MemberID: *ch.MemberID, Hours: nxt.RemainingHours}}
			isSame := false
			for _, a := range src.Assignments {
				if a.MemberID == *ch.MemberID {
					isSame = true
					break
				}
			}
			if !isSame {
				nxt.Status = task.StatusRunning
				nxt.WorkStage = task.WorkStageTodo
			}
		}
		if descChanged {
			if !reqConfirmed {
				addBlocker("Konfirmasi kebutuhan tugas setelah mengubah lingkup.")
				addWarning("Periksa kembali kebutuhan dan hasil karena lingkup berubah.")
			}
			if ch.RemainingHours == nil {
				addBlocker("Perubahan lingkup memerlukan estimasi baru.")
			}
		}
		changesMap[src.ID] = nxt
	}

	if in.Strategy == "split" {
		partIDs := make(map[string]bool, len(in.Parts))
		for _, p := range in.Parts {
			partIDs[p.ID] = true
		}
		if len(in.Parts) < 2 || len(partIDs) != len(in.Parts) {
			addBlocker("Buat setidaknya dua bagian dengan identitas berbeda.")
		}
		var sumHours float64
		for _, part := range in.Parts {
			sumHours += part.Hours
			if _, exists := snap.taskByID[part.ID]; exists {
				addBlocker("Identitas bagian tugas sudah digunakan.")
			}
			if strings.TrimSpace(part.Title) == "" || len([]rune(strings.TrimSpace(part.Description))) < 10 || part.MemberID == "" || !part.Confirmed {
				addBlocker("Lengkapi hasil, penerima, dan konfirmasi setiap bagian.")
			}
			cl := make([]task.ChecklistItem, len(part.Checklist))
			for idx, text := range part.Checklist {
				cl[idx] = task.ChecklistItem{ID: fmt.Sprintf("%s%d", part.ID, idx), Text: text, Done: false}
			}
			var baseDNA task.TaskDNA
			if root.DNA != nil {
				baseDNA = *root.DNA
			}
			normalizeDNASlices(&baseDNA)
			baseDNA.Requirements = part.Requirements
			if part.Dependencies != nil {
				deps := make([]task.Dependency, len(part.Dependencies))
				for idx, d := range part.Dependencies {
					deps[idx] = task.Dependency{TaskID: d, P: 1}
				}
				baseDNA.Dependencies = deps
			}
			baseDNA.EffortHours = part.Hours
			baseDNA.Confirmed = part.Confirmed
			baseDNA.Model = "manager-confirmed"
			baseDNA.Prompt = "resolution-v1"

			dueTime := part.DueTime
			if dueTime == "" {
				dueTime = root.DueTime
			}
			startDate := part.StartDate
			if startDate == "" {
				startDate = root.StartDate
			}
			child := task.Task{
				ID:              part.ID,
				OrganizationID:  root.OrganizationID,
				Division:        root.Division,
				ManagerEmail:    root.ManagerEmail,
				DepartmentID:    root.DepartmentID,
				ProjectID:       root.ProjectID,
				PeriodID:        root.PeriodID,
				ParentTaskID:    root.ID,
				ParentTaskTitle: root.Title,
				Title:           strings.TrimSpace(part.Title),
				Description:     strings.TrimSpace(part.Description),
				StartDate:       startDate,
				DueDate:         part.DueDate,
				DueTime:         dueTime,
				Priority:        root.Priority,
				Status:          task.StatusRunning,
				WorkStage:       task.WorkStageTodo,
				Assignments:     []task.Assignment{{MemberID: part.MemberID, Hours: part.Hours}},
				RemainingHours:  part.Hours,
				RequiresReview:  root.RequiresReview,
				Checklist:       cl,
				DNA:             &baseDNA,
				CompetencyIDs:   []string{},
				CreatedAt:       at,
			}
			changesMap[part.ID] = child
		}
		container := root
		container.IsContainer = true
		container.OriginalChecklist = append([]task.ChecklistItem(nil), root.Checklist...)
		container.Checklist = []task.ChecklistItem{}
		container.Assignments = []task.Assignment{}
		container.SupportAssignments = []task.SupportAssignment{}
		container.RemainingHours = 0
		changesMap[root.ID] = container
		if math.Abs(sumHours-root.RemainingHours) > 0.01 {
			addWarning("Total estimasi bagian berbeda dari estimasi awal.")
		}
	}

	if in.Strategy == "support" {
		target, ok := changesMap[root.ID]
		if !ok {
			target = root
		}
		if in.Support == nil || len([]rune(strings.TrimSpace(in.Support.Note))) < 10 || len(target.Assignments) == 0 {
			addBlocker("Pilih pekerja utama dan jelaskan bantuan yang diperlukan.")
		} else {
			dup := false
			for _, a := range target.Assignments {
				if a.MemberID == in.Support.MemberID {
					dup = true
				}
			}
			for _, s := range target.SupportAssignments {
				if s.MemberID == in.Support.MemberID {
					dup = true
				}
			}
			if dup {
				addBlocker("Pendamping harus berbeda dan belum mendampingi tugas ini.")
			}
			nextSup := append([]task.SupportAssignment(nil), target.SupportAssignments...)
			nextSup = append(nextSup, task.SupportAssignment{
				MemberID:    in.Support.MemberID,
				Hours:       in.Support.Hours,
				Note:        in.Support.Note,
				ConfirmedAt: at,
			})
			target.SupportAssignments = nextSup
			changesMap[root.ID] = target
			approvals = append(approvals, resolution.Approval{
				Kind:     "participant",
				MemberID: in.Support.MemberID,
				Status:   "pending",
			})
		}
	}

	if in.Strategy == "staffing" && strings.TrimSpace(in.HRRequest) != "" {
		if len([]rune(strings.TrimSpace(in.HRRequest))) < 10 {
			addBlocker("Jelaskan kebutuhan HR minimal 10 karakter.")
		}
		approvals = append(approvals, resolution.Approval{Kind: "hr", Status: "pending"})
	}

	if len(changesMap) == 0 && len(approvals) == 0 {
		addBlocker("Pilih perubahan yang akan diterapkan.")
	}

	after := make(map[string]task.Task, len(snap.taskByID)+len(changesMap))
	for k, v := range snap.taskByID {
		after[k] = v
	}
	for k, v := range changesMap {
		after[k] = v
	}

	var hasCycle func(tid string, seen map[string]bool) bool
	hasCycle = func(tid string, seen map[string]bool) bool {
		if seen[tid] {
			return true
		}
		t, ok := after[tid]
		if !ok || t.DNA == nil {
			return false
		}
		seen[tid] = true
		defer delete(seen, tid)
		for _, dep := range t.DNA.Dependencies {
			if hasCycle(dep.TaskID, seen) {
				return true
			}
		}
		return false
	}

	for _, t := range changesMap {
		if t.IsContainer {
			continue
		}
		if hasCycle(t.ID, make(map[string]bool)) {
			addBlocker("Prasyarat membentuk lingkaran. Pilih urutan pekerjaan yang bisa dijalankan.")
		}
		dueT, dueErr := time.Parse("2006-01-02", t.DueDate)
		startStr := t.StartDate
		if startStr == "" {
			startStr = snap.today
		}
		startT, startErr := time.Parse("2006-01-02", startStr)
		todayT, _ := time.Parse("2006-01-02", snap.today)
		dueTimeStr := t.DueTime
		if dueTimeStr == "" {
			dueTimeStr = "17:00"
		}
		if dueErr != nil || startErr != nil || !dueTimeRe.MatchString(dueTimeStr) || dueT.Before(todayT) || startT.After(dueT) || dueT.Sub(startT).Hours() > 730*24 {
			addBlocker("Periksa tanggal mulai, tenggat, dan jam tugas.")
			continue
		}
		if t.DNA == nil || !t.DNA.Confirmed {
			addBlocker("Periksa dan konfirmasi kebutuhan tugas terlebih dahulu.")
		}
		for _, sup := range t.SupportAssignments {
			if sup.CompletedAt != "" {
				continue
			}
			for _, p := range t.Assignments {
				if p.MemberID == sup.MemberID {
					addBlocker("Pendamping tidak boleh merangkap penanggung jawab. Selesaikan bantuan sebelum memindahkan tugas kepadanya.")
				}
			}
		}
		source, hasSource := snap.taskByID[t.ID]
		combinedMemberIDs := make([]string, 0, len(t.Assignments)+len(t.SupportAssignments))
		for _, a := range t.Assignments {
			combinedMemberIDs = append(combinedMemberIDs, a.MemberID)
		}
		for _, s := range t.SupportAssignments {
			combinedMemberIDs = append(combinedMemberIDs, s.MemberID)
		}
		for _, mid := range combinedMemberIDs {
			m, mOK := snap.memberByID[mid]
			if !mOK || m.Access != auth.RoleMember || !m.IsActive || m.AvailableHours == nil || *m.AvailableHours <= 0 {
				addBlocker("Anggota tidak aktif, di luar ruang kerja, atau jam dasar belum diisi HR.")
				continue
			}
			schedStart := snap.today
			if t.StartDate != "" && t.StartDate > schedStart {
				schedStart = t.StartDate
			}
			schedDays := calendarDays(schedStart, t.DueDate)
			leaveSet := make(map[string]bool, len(m.LeaveDates))
			for _, ld := range m.LeaveDates {
				leaveSet[ld] = true
			}
			availDays := 0
			for _, d := range schedDays {
				if !leaveSet[d] {
					availDays++
				}
			}
			if availDays == 0 {
				addBlocker(m.Name + " tidak memiliki hari kerja tersedia sebelum tenggat.")
			}

			taskChanged := !hasSource ||
				source.Description != t.Description ||
				source.DueDate != t.DueDate ||
				source.StartDate != t.StartDate ||
				source.RemainingHours != t.RemainingHours ||
				len(source.Assignments) != len(t.Assignments) ||
				(len(t.Assignments) > 0 && source.Assignments[0].MemberID != t.Assignments[0].MemberID)
			if m.EmploymentType == member.EmploymentFreelancer && taskChanged {
				alreadyApproved := false
				for _, ap := range approvals {
					if ap.MemberID == m.ID {
						alreadyApproved = true
						break
					}
				}
				if !alreadyApproved {
					approvals = append(approvals, resolution.Approval{Kind: "participant", MemberID: m.ID, Status: "pending"})
				}
			}

			weeks := make(map[string]float64)
			for _, sched := range after {
				demand := taskShareForMember(sched, m.ID)
				if demand == 0 {
					continue
				}
				sStart := snap.today
				if sched.StartDate != "" && sched.StartDate > sStart {
					sStart = sched.StartDate
				}
				sEnd := snap.today
				if sched.DueDate > sEnd {
					sEnd = sched.DueDate
				}
				days := calendarDays(sStart, sEnd)
				if len(days) == 0 {
					continue
				}
				perDay := demand / float64(len(days))
				for _, d := range days {
					dt, _ := time.Parse("2006-01-02", d)
					yr, wk := dt.ISOWeek()
					weeks[fmt.Sprintf("%d-W%02d", yr, wk)] += perDay
				}
			}
			for _, hrs := range weeks {
				if hrs > m.WeeklyLimit+0.001 {
					addBlocker(m.Name + " melewati batas kerja yang ditentukan HR.")
					break
				}
			}
			var commitments float64
			for _, atask := range after {
				if atask.DueDate <= t.DueDate {
					commitments += taskShareForMember(atask, m.ID)
				}
			}
			availHrs := effectiveAvailableForResolution(m, snap.hrSettings)
			if commitments > availHrs/5.0*float64(availDays) {
				addWarning(m.Name + " masih berisiko kekurangan waktu sebelum tenggat.")
			}
		}

		if len(t.Assignments) > 0 && t.DNA != nil {
			if primaryMem, ok := snap.memberByID[t.Assignments[0].MemberID]; ok {
				skills := make(map[string]int, len(primaryMem.Competencies))
				for _, c := range primaryMem.Competencies {
					skills[c.ID] = int(c.Level)
				}
				for _, req := range t.DNA.Requirements {
					minReq := int(req.Level) - snap.settings.LevelTolerance
					if minReq < 0 {
						minReq = 0
					}
					if skills[req.CompetencyID] >= minReq {
						continue
					}
					covered := false
					for _, sup := range t.SupportAssignments {
						if sup.CompletedAt != "" {
							continue
						}
						if sm, ok := snap.memberByID[sup.MemberID]; ok {
							for _, c := range sm.Competencies {
								if c.ID == req.CompetencyID && c.Level >= req.Level {
									covered = true
									break
								}
							}
						}
					}
					if !covered {
						addBlocker("Keahlian yang diperlukan belum terpenuhi dan belum ada pendamping yang sesuai.")
					} else {
						addWarning("Pekerja utama memerlukan pendamping untuk memenuhi kebutuhan tugas.")
					}
				}
			}
		}
		if t.DNA != nil {
			for _, dep := range t.DNA.Dependencies {
				prereq, ok := after[dep.TaskID]
				if !ok || prereq.ID == t.ParentTaskID || prereq.DueDate > t.DueDate {
					addBlocker("Prasyarat belum sesuai dengan jadwal tugas.")
				}
			}
		}
	}

	return buildResult()
}

// ListPlans returns all visible resolution plans sanitized for the caller.
func (uc *ResolutionUseCase) ListPlans(ctx context.Context, claims auth.Claims) ([]resolution.Plan, error) {
	snap, err := uc.loadSnapshot(ctx, claims.OrganizationID)
	if err != nil {
		return nil, err
	}
	plans, err := uc.resolutions.List(ctx, claims.OrganizationID)
	if err != nil {
		return nil, err
	}
	managedDiv, _, err := resolveManagerDivisionScope(ctx, uc.hr, claims)
	if err != nil {
		return nil, err
	}
	out := make([]resolution.Plan, 0, len(plans))
	for _, p := range plans {
		if !PlanVisibleTo(p, claims, managedDiv, snap.memberByID, snap.taskByID) {
			continue
		}
		out = append(out, SafePlanForActor(p, claims, snap.taskByID))
	}
	return out, nil
}

// Preview evaluates a candidate resolution plan without modifying persisted state.
func (uc *ResolutionUseCase) Preview(ctx context.Context, claims auth.Claims, in resolution.Input) (resolution.Preview, error) {
	snap, err := uc.loadSnapshot(ctx, claims.OrganizationID)
	if err != nil {
		return resolution.Preview{}, err
	}
	if err := validateResolutionInput(&in, snap.compValid); err != nil {
		return resolution.Preview{}, err
	}
	if err := uc.requireInputScope(ctx, claims, snap, in); err != nil {
		return resolution.Preview{}, err
	}
	at := uc.clock.Now().UTC().Format(time.RFC3339)
	return evaluateResolutionPreview(snap, in, at), nil
}

// SavePlan validates and saves (or replaces a non-locked) resolution plan as a draft.
func (uc *ResolutionUseCase) SavePlan(ctx context.Context, claims auth.Claims, planID string, in resolution.Input) (resolution.Plan, error) {
	planID = strings.TrimSpace(planID)
	if planID == "" || len([]rune(planID)) > 160 {
		return resolution.Plan{}, errs.Validation("Identitas rencana tidak valid.")
	}
	snap, err := uc.loadSnapshot(ctx, claims.OrganizationID)
	if err != nil {
		return resolution.Plan{}, err
	}
	if err := validateResolutionInput(&in, snap.compValid); err != nil {
		return resolution.Plan{}, err
	}
	if err := uc.requireInputScope(ctx, claims, snap, in); err != nil {
		return resolution.Plan{}, err
	}

	at := uc.clock.Now().UTC().Format(time.RFC3339)
	var saved resolution.Plan
	err = uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		old, getErr := uc.resolutions.GetForUpdate(txCtx, claims.OrganizationID, planID)
		if getErr == nil {
			if old.Status != "draft" && old.Status != "stale" && old.Status != "cancelled" && old.Status != "ready" {
				return errs.Forbidden("Rencana tidak dapat ditimpa.")
			}
		} else if errs.KindOf(getErr) != errs.KindNotFound {
			return getErr
		}
		checked := evaluateResolutionPreview(snap, in, at)
		createdAt := at
		if getErr == nil && old.CreatedAt != "" {
			createdAt = old.CreatedAt
		}
		saved = resolution.Plan{
			SchemaVersion: 1,
			ID:            planID,
			Input:         in,
			Revision:      checked.Revision,
			Status:        "draft",
			Approvals:     checked.Approvals,
			CreatedBy:     strings.ToLower(strings.TrimSpace(claims.Email)),
			CreatedAt:     createdAt,
			UpdatedAt:     at,
		}
		return uc.resolutions.Save(txCtx, claims.OrganizationID, saved)
	})
	if err != nil {
		return resolution.Plan{}, err
	}
	uc.publish(ctx, claims.OrganizationID, "resolution_updated", in.TaskID)
	return SafePlanForActor(saved, claims, snap.taskByID), nil
}

// OperatePlan executes request, answer, apply, or cancel transitions atomically.
func (uc *ResolutionUseCase) OperatePlan(
	ctx context.Context,
	claims auth.Claims,
	planID, kind string,
	accept *bool,
	note, commitKey string,
) (resolution.Plan, []task.Task, error) {
	if kind == "request" || kind == "apply" || kind == "cancel" {
		if !claims.Role.CanManage() {
			return resolution.Plan{}, nil, errs.Forbidden("Hanya Manager yang dapat melakukan aksi ini.")
		}
	}

	now := uc.clock.Now().UTC()
	at := now.Format(time.RFC3339)
	var outPlan resolution.Plan
	var outTasks []task.Task
	var outTaskByID map[string]task.Task
	var notices []notification.Notice

	filterTasksForCaller := func(raw []task.Task, div string, enforced bool, memberByID map[string]member.Member) []task.Task {
		if !enforced {
			return raw
		}
		filtered := make([]task.Task, 0, len(raw))
		for _, t := range raw {
			if taskInManagerDivision(t, div, memberByID, claims.Email) {
				filtered = append(filtered, t)
			}
		}
		return filtered
	}

	err := uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		snap, err := uc.loadSnapshot(txCtx, claims.OrganizationID)
		if err != nil {
			return err
		}
		outTaskByID = snap.taskByID
		plan, err := uc.resolutions.GetForUpdate(txCtx, claims.OrganizationID, planID)
		if err != nil {
			return err
		}
		managedDiv, divEnforced, err := resolveManagerDivisionScope(txCtx, uc.hr, claims)
		if err != nil {
			return err
		}
		if !PlanVisibleTo(plan, claims, managedDiv, snap.memberByID, snap.taskByID) {
			return errs.Forbidden("Rencana ini bukan bagian pekerjaan Anda.")
		}
		if kind == "request" || kind == "apply" || kind == "cancel" {
			if err := uc.requireInputScope(txCtx, claims, snap, plan.Input); err != nil {
				return err
			}
		}
		if kind == "apply" && plan.Status == "applied" && commitKey != "" && plan.CommitKey == commitKey {
			outPlan = plan
			outTasks = filterTasksForCaller(snap.tasks, managedDiv, divEnforced, snap.memberByID)
			return nil
		}

		var checked resolution.Preview
		if kind == "request" || kind == "answer" || kind == "apply" {
			if plan.Revision != snap.revision {
				return errs.Conflict("Data sudah berubah. Periksa ulang dampak dan simpan pratinjau baru.")
			}
			checked = evaluateResolutionPreview(snap, plan.Input, at)
			if len(checked.Blockers) > 0 {
				return errs.Validation(checked.Blockers[0])
			}
		}

		switch kind {
		case "request":
			if plan.Status != "draft" && plan.Status != "ready" {
				return errs.Validation("Rencana tidak dapat dikirim.")
			}
			hasPending := false
			for _, a := range plan.Approvals {
				if a.Status == "pending" {
					hasPending = true
					if a.Kind == "hr" {
						if users, uErr := uc.auth.ListUsersByOrg(txCtx, claims.OrganizationID); uErr == nil {
							for _, u := range users {
								if u.IsActive && u.Role.IsHR() {
									notices = append(notices, notification.Notice{
										ID: fmt.Sprintf("res-req-%s-%s", plan.ID, u.ID), OrganizationID: claims.OrganizationID, UserID: u.ID,
										Title: "Permintaan penyesuaian pekerjaan", Subtitle: snap.taskByID[plan.Input.TaskID].Title,
										Href: "/hr/inbox", Kind: notification.KindReminder, CreatedAt: now,
									})
								}
							}
						}
					} else if a.MemberID != "" {
						if u, uErr := uc.auth.GetUserByMemberID(txCtx, claims.OrganizationID, a.MemberID); uErr == nil {
							notices = append(notices, notification.Notice{
								ID: fmt.Sprintf("res-req-%s-%s", plan.ID, u.ID), OrganizationID: claims.OrganizationID, UserID: u.ID,
								Title: "Permintaan bantuan atau penyesuaian", Subtitle: snap.taskByID[plan.Input.TaskID].Title,
								Href: "/saya", Kind: notification.KindReminder, CreatedAt: now,
							})
						}
					}
				}
			}
			if hasPending {
				plan.Status = "waiting"
			} else {
				plan.Status = "ready"
			}

		case "answer":
			if plan.Status != "waiting" || accept == nil {
				return errs.Validation("Rencana tidak menunggu jawaban.")
			}
			idx := -1
			for i, a := range plan.Approvals {
				if a.Status != "pending" {
					continue
				}
				if a.Kind == "hr" && claims.Role.IsHR() {
					idx = i
					break
				}
				if a.Kind == "participant" && claims.MemberID != "" && a.MemberID == claims.MemberID && claims.Role == auth.RoleMember {
					idx = i
					break
				}
			}
			if idx < 0 {
				return errs.Forbidden("Anda tidak berhak menjawab permintaan ini.")
			}
			note = strings.TrimSpace(note)
			if !*accept && len([]rune(note)) < 10 {
				return errs.Validation("Jelaskan alasan penolakan minimal 10 karakter.")
			}
			if *accept {
				plan.Approvals[idx].Status = "accepted"
			} else {
				plan.Approvals[idx].Status = "rejected"
			}
			plan.Approvals[idx].Note = note
			plan.Approvals[idx].AnsweredAt = at
			if !*accept {
				plan.Status = "cancelled"
			} else {
				allAccepted := true
				for _, a := range plan.Approvals {
					if a.Status != "accepted" {
						allAccepted = false
						break
					}
				}
				if allAccepted {
					plan.Status = "ready"
				}
			}

		case "cancel":
			if plan.Status == "applied" {
				return errs.Conflict("Penetapan yang berlaku tidak dapat dibatalkan diam-diam.")
			}
			plan.Status = "cancelled"

		case "apply":
			if plan.Status != "ready" || strings.TrimSpace(commitKey) == "" || len([]rune(commitKey)) > 160 {
				return errs.Validation("Rencana belum siap ditetapkan.")
			}
			for _, a := range plan.Approvals {
				if a.Status != "accepted" {
					return errs.Validation("Rencana belum siap ditetapkan.")
				}
			}
			if len(checked.Changes) == 0 {
				return errs.Validation("HR sudah menindaklanjuti. Pilih anggota bantuan dan periksa rencana baru.")
			}
			before := make([]task.Task, 0, len(checked.Changes))
			for _, ch := range checked.Changes {
				if orig, ok := snap.taskByID[ch.ID]; ok {
					before = append(before, orig)
				}
			}
			plan.Audit = &resolution.Audit{
				Before:   before,
				After:    checked.Changes,
				Warnings: checked.Warnings,
				At:       at,
			}

			// Persist parent container first so parent references stay consistent.
			ordered := make([]task.Task, len(checked.Changes))
			copy(ordered, checked.Changes)
			sort.SliceStable(ordered, func(i, j int) bool {
				return (ordered[i].ParentTaskID == "") && (ordered[j].ParentTaskID != "")
			})

			for _, ch := range ordered {
				prev, hasPrev := snap.taskByID[ch.ID]
				if hasPrev {
					if ch.ChangeRequest != nil && ch.ChangeRequest.Status == "pending" {
						cr := *ch.ChangeRequest
						cr.Status = "reviewed"
						ch.ChangeRequest = &cr
					}
					for idx := range ch.DeadlineRequests {
						dr := &ch.DeadlineRequests[idx]
						if dr.Status == "menunggu" && dr.PreviousDate == prev.DueDate && dr.DueDate == ch.DueDate && dr.DueTime == ch.DueTime {
							for _, a := range ch.Assignments {
								if a.MemberID == dr.MemberID {
									dr.Status = "disetujui"
									dr.DecidedAt = at
									dr.DecidedBy = claims.Name
									dr.Response = plan.Input.Reason
									break
								}
							}
						}
					}
					snapBefore := map[string]any{
						"title": ch.Title, "dueDate": prev.DueDate, "remainingHours": prev.RemainingHours,
						"assignments": prev.Assignments, "status": prev.Status,
					}
					ch.ResolutionHistory = append(ch.ResolutionHistory, task.ResolutionHistoryEntry{
						PlanID: plan.ID, Before: snapBefore, At: at,
					})
				}
				ch.Activity = append(ch.Activity, task.ActivityEntry{
					ID: uuid.NewString(), Actor: claims.Name,
					Text: "Rencana penyesuaian diterapkan · " + plan.Input.Reason, At: at,
				})
				ch.UpdatedAt = now
				if hasPrev {
					if err := uc.tasks.Update(txCtx, ch); err != nil {
						return err
					}
				} else {
					ch.CreatedBy = claims.UserID
					if err := uc.tasks.Create(txCtx, ch); err != nil {
						return err
					}
				}
				if !ch.IsContainer && len(ch.Assignments) > 0 {
					mids := make([]string, len(ch.Assignments))
					for i, a := range ch.Assignments {
						mids[i] = a.MemberID
					}
					if code, cErr := uc.decs.NextDecisionCode(txCtx, claims.OrganizationID); cErr == nil {
						_ = uc.decs.Create(txCtx, decision.Decision{
							ID: code, OrganizationID: claims.OrganizationID, TaskID: ch.ID, DecidedBy: claims.UserID,
							MemberIDs: mids, Rank: nil, Preset: workspace.PresetSeimbang, ReasonCode: "info",
							Note: plan.Input.Reason, DecidedAt: at, DecisionMs: 0, ConflictsSeen: len(checked.Warnings),
						})
					}
					for _, a := range ch.Assignments {
						if u, uErr := uc.auth.GetUserByMemberID(txCtx, claims.OrganizationID, a.MemberID); uErr == nil {
							notices = append(notices, notification.Notice{
								ID:             fmt.Sprintf("res-apply-%s-%s-%s", plan.ID, ch.ID, a.MemberID),
								OrganizationID: claims.OrganizationID, UserID: u.ID,
								Title: "Penyesuaian pekerjaan: " + ch.Title, Subtitle: plan.Input.Reason,
								Href: "/saya", Kind: notification.KindTaskAssigned, CreatedAt: now,
							})
						}
					}
				}
			}

			plan.Status = "applied"
			plan.CommitKey = commitKey
			if period, pErr := uc.ws.GetActivePeriod(txCtx, claims.OrganizationID); pErr == nil {
				if latestTasks, lErr := uc.tasks.List(txCtx, claims.OrganizationID, period.ID, false); lErr == nil {
					latestByID := make(map[string]task.Task, len(latestTasks))
					for _, lt := range latestTasks {
						latestByID[lt.ID] = lt
					}
					outTaskByID = latestByID
					outTasks = filterTasksForCaller(latestTasks, managedDiv, divEnforced, snap.memberByID)
				}
			}

		default:
			return errs.Validation("Aksi rencana tidak dikenal.")
		}

		plan.UpdatedAt = at
		if err := uc.resolutions.Save(txCtx, claims.OrganizationID, plan); err != nil {
			return err
		}
		outPlan = plan
		return nil
	})
	if err != nil {
		return resolution.Plan{}, nil, err
	}
	for _, n := range notices {
		_ = uc.notifs.Upsert(ctx, n)
	}
	uc.publish(ctx, claims.OrganizationID, "resolution_updated", outPlan.Input.TaskID)
	if kind == "apply" {
		uc.publish(ctx, claims.OrganizationID, "task_updated", outPlan.Input.TaskID)
	}
	if len(notices) > 0 {
		uc.publish(ctx, claims.OrganizationID, "notification", outPlan.Input.TaskID)
	}
	return SafePlanForActor(outPlan, claims, outTaskByID), outTasks, nil
}

// ExplainPlan produces a safe rule-based narrative citing only verified facts for a plan.
func (uc *ResolutionUseCase) ExplainPlan(ctx context.Context, claims auth.Claims, planID, revisionStr string) (resolution.Narrative, error) {
	if !claims.Role.CanManage() {
		return resolution.Narrative{}, errs.Forbidden("Hanya Manager yang dapat melihat ringkasan dampak.")
	}
	snap, err := uc.loadSnapshot(ctx, claims.OrganizationID)
	if err != nil {
		return resolution.Narrative{}, err
	}
	plan, err := uc.resolutions.Get(ctx, claims.OrganizationID, planID)
	if err != nil {
		return resolution.Narrative{}, err
	}
	if err := uc.requireInputScope(ctx, claims, snap, plan.Input); err != nil {
		return resolution.Narrative{}, err
	}
	if revisionStr != plan.Revision || plan.Revision != snap.revision {
		return resolution.Narrative{}, errs.Conflict("Data rencana sudah berubah. Periksa ulang pratinjau.")
	}
	checked := evaluateResolutionPreview(snap, plan.Input, uc.clock.Now().UTC().Format(time.RFC3339))
	reasons := make([]resolution.NarrativeReason, 0, len(checked.Blockers)+len(checked.Warnings))
	for _, b := range checked.Blockers {
		reasons = append(reasons, resolution.NarrativeReason{Text: b, EvidenceIDs: []string{}})
	}
	for _, w := range checked.Warnings {
		reasons = append(reasons, resolution.NarrativeReason{Text: w, EvidenceIDs: []string{}})
	}
	return resolution.Narrative{
		Status:   "unavailable",
		Source:   "rules",
		PlanID:   plan.ID,
		Revision: plan.Revision,
		Summary:  "Penjelasan AI belum tersedia. Gunakan perubahan, dampak jam, dan peringatan yang dihitung dari data tugas.",
		Reasons:  reasons,
	}, nil
}

// CompleteSupport marks a helper's support assignment completed on a task.
func (uc *ResolutionUseCase) CompleteSupport(ctx context.Context, claims auth.Claims, taskID string) (task.Task, error) {
	if claims.Role != auth.RoleMember || claims.MemberID == "" {
		return task.Task{}, errs.Forbidden("Hanya pendamping dapat mencatat bantuan.")
	}
	now := uc.clock.Now().UTC()
	at := now.Format(time.RFC3339)
	var updated task.Task

	err := uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		t, err := uc.tasks.GetForUpdate(txCtx, claims.OrganizationID, taskID)
		if err != nil {
			return err
		}
		found := false
		for i := range t.SupportAssignments {
			if t.SupportAssignments[i].MemberID == claims.MemberID && t.SupportAssignments[i].CompletedAt == "" {
				t.SupportAssignments[i].CompletedAt = at
				found = true
				break
			}
		}
		if !found {
			return errs.Forbidden("Anda tidak memiliki bantuan aktif di tugas ini.")
		}
		t.Activity = append(t.Activity, task.ActivityEntry{
			ID: uuid.NewString(), Actor: claims.Name, Text: "Pendamping menyelesaikan bantuan", At: at,
		})
		t.UpdatedAt = now
		if err := uc.tasks.Update(txCtx, t); err != nil {
			return err
		}
		updated = t
		return nil
	})
	if err != nil {
		return task.Task{}, err
	}
	uc.publish(ctx, claims.OrganizationID, "task_updated", updated.ID)
	return updated, nil
}
