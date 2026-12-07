package usecase

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Orang2-BU/pantara-back/internal/application/port"
	"github.com/Orang2-BU/pantara-back/internal/domain/auth"
	"github.com/Orang2-BU/pantara-back/internal/domain/decision"
	"github.com/Orang2-BU/pantara-back/internal/domain/engine"
	"github.com/Orang2-BU/pantara-back/internal/domain/errs"
	"github.com/Orang2-BU/pantara-back/internal/domain/member"
	"github.com/Orang2-BU/pantara-back/internal/domain/notification"
	"github.com/Orang2-BU/pantara-back/internal/domain/task"
	"github.com/Orang2-BU/pantara-back/internal/domain/workspace"
)

// TaskUseCase manages full task lifecycle, Task DNA, candidate ranking, simulation, assignment, and batch allocation.
type TaskUseCase struct {
	tx       port.TxManager
	ws       port.WorkspaceRepository
	comps    port.CompetencyRepository
	members  port.MemberRepository
	projects port.ProjectRepository
	tasks    port.TaskRepository
	decs     port.DecisionRepository
	auth     port.AuthRepository
	notifs   port.NotificationRepository
	hr       port.HRRepository
	ai       port.TaskDNAnalyzer
	bus      port.EventBus
	clock    port.Clock
}

func NewTaskUseCase(
	tx port.TxManager,
	ws port.WorkspaceRepository,
	comps port.CompetencyRepository,
	members port.MemberRepository,
	projects port.ProjectRepository,
	tasks port.TaskRepository,
	decs port.DecisionRepository,
	authRepo port.AuthRepository,
	notifs port.NotificationRepository,
	hr port.HRRepository,
	ai port.TaskDNAnalyzer,
	bus port.EventBus,
	clock port.Clock,
) *TaskUseCase {
	return &TaskUseCase{
		tx:       tx,
		ws:       ws,
		comps:    comps,
		members:  members,
		projects: projects,
		tasks:    tasks,
		decs:     decs,
		auth:     authRepo,
		notifs:   notifs,
		hr:       hr,
		ai:       ai,
		bus:      bus,
		clock:    clock,
	}
}

func (uc *TaskUseCase) publish(ctx context.Context, orgID, evtType, taskID string) {
	if uc.bus != nil {
		uc.bus.Publish(ctx, port.Event{OrganizationID: orgID, Type: evtType, TaskID: taskID})
	}
}

var workStageLabels = map[task.WorkStage]string{
	task.WorkStageTodo:    "Akan dikerjakan",
	task.WorkStageDoing:   "Sedang dikerjakan",
	task.WorkStageBlocked: "Terhambat",
	task.WorkStageReview:  "Menunggu tinjauan Manager",
	task.WorkStageDone:    "Selesai",
}

func (uc *TaskUseCase) todayString() string {
	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		loc = time.FixedZone("WIB", 7*3600)
	}
	return uc.clock.Now().In(loc).Format("2006-01-02")
}

func (uc *TaskUseCase) ListTasks(ctx context.Context, orgID, periodID string) ([]task.Task, error) {
	if periodID == "" {
		p, err := uc.ws.GetActivePeriod(ctx, orgID)
		if err != nil {
			return nil, err
		}
		periodID = p.ID
	}
	return uc.tasks.List(ctx, orgID, periodID, false)
}

// GetTask enforces that anggota can read only tasks assigned to, supporting, or @mentioning them.
func (uc *TaskUseCase) GetTask(ctx context.Context, claims auth.Claims, taskID string) (task.Task, []decision.Decision, error) {
	t, err := uc.tasks.Get(ctx, claims.OrganizationID, taskID)
	if err != nil {
		return task.Task{}, nil, err
	}
	if claims.Role == auth.RoleMember && !t.CanMemberRead(claims.MemberID) {
		return task.Task{}, nil, errs.Forbidden("Kamu tidak memiliki akses ke tugas ini.")
	}
	if div, enforced, err := resolveManagerDivisionScope(ctx, uc.hr, claims); err != nil {
		return task.Task{}, nil, err
	} else if enforced {
		period, pErr := uc.ws.GetActivePeriod(ctx, claims.OrganizationID)
		mByID := map[string]member.Member{}
		if pErr == nil {
			if ms, mErr := uc.members.List(ctx, claims.OrganizationID, period.ID, true); mErr == nil {
				for _, m := range ms {
					mByID[m.ID] = m
				}
			}
		}
		if !taskInManagerDivision(t, div, mByID, claims.Email) {
			return task.Task{}, nil, errs.Forbidden("Tugas berada di luar divisi Anda.")
		}
	}
	decs, err := uc.decs.ListByTask(ctx, claims.OrganizationID, t.ID)
	if err != nil {
		return task.Task{}, nil, err
	}
	return t, decs, nil
}

var dueTimeRe = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)
var ymdDateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

func normalizeDueTime(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "17:00", nil
	}
	if !dueTimeRe.MatchString(trimmed) {
		return "", errs.Validation("Jam tenggat harus berformat HH:MM (contoh 17:00).")
	}
	return trimmed, nil
}

func validateOptionalStartDate(startDate, dueDate string) (string, error) {
	s := strings.TrimSpace(startDate)
	if s == "" {
		return "", nil
	}
	if !ymdDateRe.MatchString(s) {
		return "", errs.Validation("Format tanggal mulai harus YYYY-MM-DD.")
	}
	if dueDate != "" && s > dueDate {
		return "", errs.Validation("Tanggal mulai tidak boleh melewati tenggat.")
	}
	return s, nil
}

func inferDivisionFromDept(deptID, projDiv, callerDiv string) string {
	if strings.TrimSpace(callerDiv) != "" {
		return strings.TrimSpace(callerDiv)
	}
	if strings.HasPrefix(deptID, "div-") {
		if unesc, err := url.PathUnescape(strings.TrimPrefix(deptID, "div-")); err == nil && strings.TrimSpace(unesc) != "" {
			return strings.TrimSpace(unesc)
		}
	}
	return strings.TrimSpace(projDiv)
}

func deptIDForDivision(div string) string {
	trimmed := strings.TrimSpace(div)
	if trimmed == "" {
		return ""
	}
	return "div-" + strings.ReplaceAll(url.PathEscape(trimmed), "+", "%2B")
}

// CreateTaskInput contains manager inputs when creating a task (P11).
type CreateTaskInput struct {
	ProjectID      string               `json:"projectId"`
	DepartmentID   string               `json:"departmentId"`
	Division       string               `json:"division"`
	Title          string               `json:"title"`
	Description    string               `json:"description"`
	StartDate      string               `json:"startDate"`
	DueDate        string               `json:"dueDate"`
	DueTime        string               `json:"dueTime"`
	Priority       task.Priority        `json:"priority"`
	Draft          bool                 `json:"draft"`
	RequiresReview bool                 `json:"requiresReview"`
	Checklist      []task.ChecklistItem `json:"checklist"`
}

func normalizeChecklistInput(items []task.ChecklistItem, prefix string) ([]task.ChecklistItem, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if len(items) > 40 {
		return nil, errs.Validation("Checklist maksimal 40 langkah.")
	}
	out := make([]task.ChecklistItem, 0, len(items))
	for idx, item := range items {
		text := strings.TrimSpace(item.Text)
		if text == "" {
			continue
		}
		if len([]rune(text)) > 500 {
			return nil, errs.Validation("Teks langkah checklist maksimal 500 karakter.")
		}
		id := strings.TrimSpace(item.ID)
		if id == "" {
			id = fmt.Sprintf("%s-step-%d", prefix, idx+1)
		}
		out = append(out, task.ChecklistItem{ID: id, Text: text, Done: item.Done})
	}
	return out, nil
}

func (uc *TaskUseCase) requireManagerTaskScope(ctx context.Context, claims auth.Claims, t task.Task) (string, bool, error) {
	div, enforced, err := resolveManagerDivisionScope(ctx, uc.hr, claims)
	if err != nil || !enforced {
		return div, enforced, err
	}
	if div == "" {
		return "", true, errs.Forbidden("HR belum menetapkan divisi Anda.")
	}
	period, err := uc.ws.GetActivePeriod(ctx, claims.OrganizationID)
	if err != nil {
		return "", true, err
	}
	members, err := uc.members.List(ctx, claims.OrganizationID, period.ID, true)
	if err != nil {
		return "", true, err
	}
	memberByID := make(map[string]member.Member, len(members))
	for _, m := range members {
		memberByID[m.ID] = m
	}
	if !taskInManagerDivision(t, div, memberByID, claims.Email) {
		return "", true, errs.Forbidden("Tugas berada di luar divisi Anda.")
	}
	return div, true, nil
}

func (uc *TaskUseCase) CreateTask(ctx context.Context, claims auth.Claims, in CreateTaskInput) (task.Task, error) {
	title := strings.TrimSpace(in.Title)
	desc := strings.TrimSpace(in.Description)
	if title == "" {
		return task.Task{}, errs.Validation("Tulis judul tugas.")
	}
	if !in.Draft && len([]rune(desc)) < 20 {
		return task.Task{}, errs.Validation("Deskripsi minimal 20 karakter supaya kebutuhan bisa diurai.")
	}
	if !ymdDateRe.MatchString(strings.TrimSpace(in.DueDate)) {
		return task.Task{}, errs.Validation("Pilih tenggat.")
	}
	if in.DueDate < uc.todayString() {
		return task.Task{}, errs.Validation("Tenggat sudah lewat. Pilih hari ini atau sesudahnya.")
	}
	startDate, err := validateOptionalStartDate(in.StartDate, in.DueDate)
	if err != nil {
		return task.Task{}, err
	}
	dueTime, err := normalizeDueTime(in.DueTime)
	if err != nil {
		return task.Task{}, err
	}
	if !in.Priority.IsValid() {
		in.Priority = task.PriorityNormal
	}
	proj, err := uc.projects.Get(ctx, claims.OrganizationID, in.ProjectID)
	if err != nil {
		return task.Task{}, errs.Validation("Proyek tidak ditemukan.")
	}

	callerDiv, enforced, err := resolveManagerDivisionScope(ctx, uc.hr, claims)
	if err != nil {
		return task.Task{}, err
	}
	taskDiv := strings.TrimSpace(in.Division)
	deptID := strings.TrimSpace(in.DepartmentID)
	if enforced {
		if callerDiv == "" {
			return task.Task{}, errs.Forbidden("HR belum menetapkan divisi Anda.")
		}
		if proj.Division != "" && !strings.EqualFold(proj.Division, callerDiv) {
			return task.Task{}, errs.Forbidden("Proyek berada di luar divisi Anda.")
		}
		if taskDiv != "" && !strings.EqualFold(taskDiv, callerDiv) {
			return task.Task{}, errs.Forbidden("Tugas berada di luar divisi Anda.")
		}
		derivedDeptDiv := inferDivisionFromDept(deptID, "", "")
		if derivedDeptDiv != "" && !strings.EqualFold(derivedDeptDiv, callerDiv) {
			return task.Task{}, errs.Forbidden("Divisi tugas berada di luar divisi Anda.")
		}
		taskDiv = callerDiv
	} else {
		if taskDiv == "" {
			taskDiv = inferDivisionFromDept(deptID, proj.Division, "")
		}
	}
	if deptID == "" && taskDiv != "" {
		deptID = deptIDForDivision(taskDiv)
	}

	period, err := uc.ws.GetActivePeriod(ctx, claims.OrganizationID)
	if err != nil {
		return task.Task{}, err
	}

	status := task.StatusOpen
	if in.Draft {
		status = task.StatusDraft
	}

	var dna *task.TaskDNA
	var remHours float64
	dnaVer := 0
	dnaStatus := ""
	dnaSource := ""
	catalog, _ := uc.comps.List(ctx, claims.OrganizationID, false)
	if !in.Draft {
		existingTasks, _ := uc.tasks.List(ctx, claims.OrganizationID, period.ID, false)
		analyzed, aErr := uc.ai.Analyze(ctx, title, desc, in.Priority, catalog, existingTasks)
		if aErr == nil {
			normalizeDNASlices(&analyzed)
			dna = &analyzed
			remHours = analyzed.EffortHours
			dnaVer = 1
			dnaStatus = "proposal"
			dnaSource = buildDNASourceSnapshot(title, desc, in.ProjectID, catalog)
		}
	}

	now := uc.clock.Now().UTC()
	var created task.Task
	err = uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		code, codeErr := uc.tasks.NextTaskCode(txCtx, claims.OrganizationID)
		if codeErr != nil {
			return codeErr
		}
		checklist, clErr := normalizeChecklistInput(in.Checklist, code)
		if clErr != nil {
			return clErr
		}
		created = task.Task{
			ID:                code,
			OrganizationID:    claims.OrganizationID,
			Division:          taskDiv,
			ManagerEmail:      claims.Email,
			ProjectID:         in.ProjectID,
			PeriodID:          period.ID,
			DepartmentID:      deptID,
			Title:             title,
			Description:       desc,
			StartDate:         startDate,
			DueDate:           in.DueDate,
			DueTime:           dueTime,
			Priority:          in.Priority,
			Status:            status,
			RequiresReview:    in.RequiresReview,
			Checklist:         checklist,
			Assignments:       []task.Assignment{},
			RemainingHours:    remHours,
			CreatedAt:         now.Format(time.RFC3339),
			DNA:               dna,
			DNAVersion:        dnaVer,
			DNAStatus:         dnaStatus,
			DNASourceSnapshot: dnaSource,
			CompetencyIDs:     []string{},
			FlowStartedAt:     &now,
			CreatedBy:         claims.UserID,
			UpdatedAt:         now,
		}
		return uc.tasks.Create(txCtx, created)
	})
	if err == nil {
		uc.publish(ctx, claims.OrganizationID, "task_updated", created.ID)
	}
	return created, err
}

func (uc *TaskUseCase) UpdateTaskMetadata(
	ctx context.Context,
	claims auth.Claims,
	taskID string,
	projectID, departmentID, title, description, startDate, dueDate, dueTime *string,
	priority *task.Priority,
	status *task.Status,
	requiresReview *bool,
	checklist *[]task.ChecklistItem,
) (task.Task, error) {
	t, err := uc.tasks.Get(ctx, claims.OrganizationID, taskID)
	if err != nil {
		return task.Task{}, err
	}
	callerDiv, enforced, err := uc.requireManagerTaskScope(ctx, claims, t)
	if err != nil {
		return task.Task{}, err
	}
	if projectID != nil && *projectID != "" {
		proj, pErr := uc.projects.Get(ctx, claims.OrganizationID, *projectID)
		if pErr != nil {
			return task.Task{}, errs.Validation("Proyek tidak ditemukan.")
		}
		if enforced && proj.Division != "" && !strings.EqualFold(proj.Division, callerDiv) {
			return task.Task{}, errs.Forbidden("Proyek berada di luar divisi Anda.")
		}
		t.ProjectID = *projectID
	}
	if departmentID != nil {
		nextDept := strings.TrimSpace(*departmentID)
		if enforced {
			if dDiv := inferDivisionFromDept(nextDept, "", ""); dDiv != "" && !strings.EqualFold(dDiv, callerDiv) {
				return task.Task{}, errs.Forbidden("Divisi tugas berada di luar divisi Anda.")
			}
		}
		t.DepartmentID = nextDept
		if !enforced {
			if dDiv := inferDivisionFromDept(nextDept, "", ""); dDiv != "" {
				t.Division = dDiv
			}
		}
	}
	if title != nil {
		trimmed := strings.TrimSpace(*title)
		if trimmed == "" {
			return task.Task{}, errs.Validation("Judul tugas tidak boleh kosong.")
		}
		t.Title = trimmed
	}
	if description != nil {
		t.Description = strings.TrimSpace(*description)
	}
	if dueDate != nil && *dueDate != "" {
		if !ymdDateRe.MatchString(strings.TrimSpace(*dueDate)) {
			return task.Task{}, errs.Validation("Format tenggat harus YYYY-MM-DD.")
		}
		t.DueDate = strings.TrimSpace(*dueDate)
	}
	if startDate != nil {
		nextStart, sErr := validateOptionalStartDate(*startDate, t.DueDate)
		if sErr != nil {
			return task.Task{}, sErr
		}
		t.StartDate = nextStart
	} else if t.StartDate != "" && t.DueDate != "" && t.StartDate > t.DueDate {
		return task.Task{}, errs.Validation("Tanggal mulai tidak boleh melewati tenggat.")
	}
	if dueTime != nil {
		dt, dtErr := normalizeDueTime(*dueTime)
		if dtErr != nil {
			return task.Task{}, dtErr
		}
		t.DueTime = dt
	}
	if priority != nil && priority.IsValid() {
		t.Priority = *priority
	}
	if status != nil && *status == task.StatusDraft && t.Status == task.StatusOpen {
		t.Status = task.StatusDraft
	}
	if requiresReview != nil {
		t.RequiresReview = *requiresReview
	}
	if checklist != nil {
		cl, clErr := normalizeChecklistInput(*checklist, t.ID)
		if clErr != nil {
			return task.Task{}, clErr
		}
		t.Checklist = cl
	}
	t.UpdatedAt = uc.clock.Now().UTC()
	if err := uc.tasks.Update(ctx, t); err != nil {
		return task.Task{}, err
	}
	uc.publish(ctx, claims.OrganizationID, "task_updated", t.ID)
	return t, nil
}

func (uc *TaskUseCase) DeleteOrArchiveTask(ctx context.Context, claims auth.Claims, taskID string) error {
	t, err := uc.tasks.Get(ctx, claims.OrganizationID, taskID)
	if err != nil {
		return err
	}
	if _, _, err := uc.requireManagerTaskScope(ctx, claims, t); err != nil {
		return err
	}
	if t.Status == task.StatusWaiting || t.Status == task.StatusRunning {
		return errs.Conflict("Batalkan penugasan aktif terlebih dahulu sebelum mengarsipkan atau menghapus tugas.")
	}
	return uc.tasks.DeleteOrArchive(ctx, claims.OrganizationID, taskID)
}

func (uc *TaskUseCase) MarkFlowStart(ctx context.Context, orgID, taskID string) error {
	return uc.tasks.SetFlowStartedIfEmpty(ctx, orgID, taskID, uc.clock.Now().UTC())
}

func normalizeDNASlices(dna *task.TaskDNA) {
	if dna == nil {
		return
	}
	if dna.Requirements == nil {
		dna.Requirements = []task.Requirement{}
	}
	if dna.Dependencies == nil {
		dna.Dependencies = []task.Dependency{}
	}
	if dna.Prompt == "" {
		dna.Prompt = "task-dna-v1"
	}
	if dna.EffortP <= 0 || dna.EffortP > 1 {
		dna.EffortP = 1
	}
}

func buildDNASourceSnapshot(title, desc, projectID string, catalog []member.Competency) string {
	type catEntry struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	cats := make([]catEntry, len(catalog))
	for i, c := range catalog {
		cats[i] = catEntry{ID: c.ID, Name: c.Name}
	}
	sort.Slice(cats, func(i, j int) bool { return cats[i].ID < cats[j].ID })
	b, _ := json.Marshal(struct {
		Title       string     `json:"title"`
		Description string     `json:"description"`
		ProjectID   string     `json:"projectId"`
		Catalog     []catEntry `json:"catalog"`
	}{
		Title:       title,
		Description: desc,
		ProjectID:   projectID,
		Catalog:     cats,
	})
	return string(b)
}

func toApiTaskDNA(t task.Task) task.ApiTaskDNA {
	ver := t.DNAVersion
	if ver < 1 {
		ver = 1
	}
	if t.DNA == nil {
		return task.ApiTaskDNA{
			Version:        ver,
			Status:         "manual_required",
			Model:          nil,
			Prompt:         "task-dna-v1",
			Requirements:   []task.ApiDNARequirement{},
			Complexity:     nil,
			EffortSize:     nil,
			EffortHours:    nil,
			Dependencies:   []task.ApiDNADependency{},
			ReviewRequired: true,
			Confirmed:      false,
		}
	}
	dna := *t.DNA
	normalizeDNASlices(&dna)
	confirmed := dna.Confirmed || t.DNAStatus == "confirmed"
	status := t.DNAStatus
	if confirmed {
		status = "confirmed"
	} else if status != "manual_required" {
		status = "proposal"
	}
	var modelPtr *string
	if strings.TrimSpace(dna.Model) != "" {
		m := strings.TrimSpace(dna.Model)
		modelPtr = &m
	}
	reqs := make([]task.ApiDNARequirement, 0, len(dna.Requirements))
	anyReqReview := false
	for _, r := range dna.Requirements {
		lvl := int(r.Level)
		if lvl < 1 || lvl > 3 {
			lvl = 1
		}
		if confirmed {
			reqs = append(reqs, task.ApiDNARequirement{
				CompetencyID:   r.CompetencyID,
				Level:          lvl,
				P:              nil,
				ReviewRequired: false,
			})
		} else {
			p := math.Max(0, math.Min(1, r.P))
			rev := p < 0.8
			if rev {
				anyReqReview = true
			}
			reqs = append(reqs, task.ApiDNARequirement{
				CompetencyID:   r.CompetencyID,
				Level:          lvl,
				P:              &p,
				ReviewRequired: rev,
			})
		}
	}
	deps := make([]task.ApiDNADependency, 0, len(dna.Dependencies))
	for _, d := range dna.Dependencies {
		if confirmed {
			deps = append(deps, task.ApiDNADependency{TaskID: d.TaskID, P: nil, Status: "required"})
		} else {
			p := math.Max(0, math.Min(1, d.P))
			st := "required"
			if p < 0.8 {
				st = "review"
			}
			deps = append(deps, task.ApiDNADependency{TaskID: d.TaskID, P: &p, Status: st})
		}
	}
	var compPtr *int
	if dna.Complexity >= 1 && dna.Complexity <= 3 {
		c := int(dna.Complexity)
		compPtr = &c
	}
	var sizePtr *string
	var hrsPtr *float64
	if dna.EffortSize.IsValid() {
		sz := string(dna.EffortSize)
		sizePtr = &sz
		hrs := task.EffortHoursForSize(dna.EffortSize)
		if hrs <= 0 {
			hrs = dna.EffortHours
		}
		if hrs > 0 {
			hrsPtr = &hrs
		}
	}
	reviewReq := !confirmed && (anyReqReview || dna.EffortP < 0.6 || status == "manual_required")
	return task.ApiTaskDNA{
		Version:        ver,
		Status:         status,
		Model:          modelPtr,
		Prompt:         dna.Prompt,
		Requirements:   reqs,
		Complexity:     compPtr,
		EffortSize:     sizePtr,
		EffortHours:    hrsPtr,
		Dependencies:   deps,
		ReviewRequired: reviewReq,
		Confirmed:      confirmed,
	}
}

// ConfirmDNARequirementInput parses confirmed skill rows from FE ConfirmTaskDnaPayload.
type ConfirmDNARequirementInput struct {
	CompetencyID string `json:"competencyId"`
	Level        int    `json:"level"`
}

// ConfirmDNADependencyInput parses confirmed prerequisite IDs from FE ConfirmTaskDnaPayload or legacy IDs.
type ConfirmDNADependencyInput struct {
	TaskID string `json:"taskId"`
}

// ConfirmDNAInput matches FE ConfirmTaskDnaPayload strictly.
type ConfirmDNAInput struct {
	Version      int                          `json:"version"`
	Requirements []ConfirmDNARequirementInput `json:"requirements"`
	Complexity   int                          `json:"complexity"`
	EffortSize   task.EffortSize              `json:"effortSize"`
	EffortHours  *float64                     `json:"effortHours,omitempty"`
	Dependencies []ConfirmDNADependencyInput  `json:"dependencies"`
}

func (uc *TaskUseCase) AnalyzeDNA(ctx context.Context, claims auth.Claims, taskID string) (task.ApiTaskDNA, error) {
	t, err := uc.tasks.Get(ctx, claims.OrganizationID, taskID)
	if err != nil {
		return task.ApiTaskDNA{}, err
	}
	if _, _, err := uc.requireManagerTaskScope(ctx, claims, t); err != nil {
		return task.ApiTaskDNA{}, err
	}
	if t.DNAStatus == "confirmed" && t.Status != task.StatusOpen && t.Status != task.StatusDraft {
		return task.ApiTaskDNA{}, errs.Conflict("Task DNA sudah dikonfirmasi dan tugas sedang berjalan.")
	}
	catalog, _ := uc.comps.List(ctx, claims.OrganizationID, false)
	existing, _ := uc.tasks.List(ctx, claims.OrganizationID, t.PeriodID, false)
	openProjectTasks := make([]task.Task, 0, len(existing))
	for _, pt := range existing {
		if pt.ProjectID == t.ProjectID && pt.ID != t.ID && !pt.IsContainer && pt.Status != task.StatusDone {
			openProjectTasks = append(openProjectTasks, pt)
		}
	}
	snapshot := buildDNASourceSnapshot(t.Title, t.Description, t.ProjectID, catalog)

	dna, err := uc.ai.Analyze(ctx, t.Title, t.Description, t.Priority, catalog, openProjectTasks)
	if err != nil {
		return task.ApiTaskDNA{}, err
	}
	normalizeDNASlices(&dna)
	dna.Confirmed = false

	var result task.ApiTaskDNA
	err = uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		locked, lErr := uc.tasks.GetForUpdate(txCtx, claims.OrganizationID, taskID)
		if lErr != nil {
			return lErr
		}
		nextVer := locked.DNAVersion + 1
		if nextVer < 1 {
			nextVer = 1
		}
		locked.DNA = &dna
		locked.DNAVersion = nextVer
		if len(dna.Requirements) == 0 && strings.TrimSpace(dna.Model) == "" {
			locked.DNAStatus = "manual_required"
		} else {
			locked.DNAStatus = "proposal"
		}
		locked.DNASourceSnapshot = snapshot
		if hrs := task.EffortHoursForSize(dna.EffortSize); hrs > 0 {
			locked.RemainingHours = hrs
		} else if dna.EffortHours > 0 {
			locked.RemainingHours = dna.EffortHours
		}
		locked.UpdatedAt = uc.clock.Now().UTC()
		if uErr := uc.tasks.Update(txCtx, locked); uErr != nil {
			return uErr
		}
		result = toApiTaskDNA(locked)
		return nil
	})
	return result, err
}

func taskCreatesDependencyCycle(projectTasks []task.Task, targetID string, nextDeps []string) bool {
	adj := make(map[string][]string, len(projectTasks))
	for _, pt := range projectTasks {
		if pt.DNA != nil {
			for _, d := range pt.DNA.Dependencies {
				adj[pt.ID] = append(adj[pt.ID], d.TaskID)
			}
		}
	}
	adj[targetID] = nextDeps

	var reaches func(cur string, seen map[string]bool) bool
	reaches = func(cur string, seen map[string]bool) bool {
		if cur == targetID {
			return true
		}
		if seen[cur] {
			return false
		}
		seen[cur] = true
		for _, nxt := range adj[cur] {
			if reaches(nxt, seen) {
				return true
			}
		}
		return false
	}
	for _, depID := range nextDeps {
		if reaches(depID, make(map[string]bool)) {
			return true
		}
	}
	return false
}

func (uc *TaskUseCase) ConfirmDNA(ctx context.Context, claims auth.Claims, taskID string, in ConfirmDNAInput) (task.ApiTaskDNA, error) {
	if in.Complexity < 1 || in.Complexity > 3 {
		return task.ApiTaskDNA{}, errs.Validation("Kompleksitas harus bernilai 1, 2, atau 3.")
	}
	if !in.EffortSize.IsValid() {
		return task.ApiTaskDNA{}, errs.Validation("Ukuran upaya harus S, M, L, atau XL.")
	}
	effortHours := task.EffortHoursForSize(in.EffortSize)
	if in.Version == 0 && in.EffortHours != nil && *in.EffortHours > 0 && *in.EffortHours <= 60 {
		effortHours = *in.EffortHours
	}
	if len(in.Requirements) > 30 {
		return task.ApiTaskDNA{}, errs.Validation("Maksimal 30 kebutuhan kompetensi per tugas.")
	}
	if len(in.Dependencies) > 10 {
		return task.ApiTaskDNA{}, errs.Validation("Maksimal 10 dependensi per tugas.")
	}

	seenComps := make(map[string]bool, len(in.Requirements))
	for _, req := range in.Requirements {
		cid := strings.TrimSpace(req.CompetencyID)
		if cid == "" || req.Level < 1 || req.Level > 3 {
			return task.ApiTaskDNA{}, errs.Validation("Kebutuhan Task DNA tidak valid.")
		}
		if seenComps[cid] {
			return task.ApiTaskDNA{}, errs.Validation("Kebutuhan atau dependensi tidak boleh duplikat.")
		}
		seenComps[cid] = true
	}

	seenDeps := make(map[string]bool, len(in.Dependencies))
	depIDs := make([]string, 0, len(in.Dependencies))
	for _, dep := range in.Dependencies {
		did := strings.TrimSpace(dep.TaskID)
		if did == "" || did == taskID {
			return task.ApiTaskDNA{}, errs.Validation("Dependensi Task DNA tidak valid.")
		}
		if seenDeps[did] {
			return task.ApiTaskDNA{}, errs.Validation("Kebutuhan atau dependensi tidak boleh duplikat.")
		}
		seenDeps[did] = true
		depIDs = append(depIDs, did)
	}

	var result task.ApiTaskDNA
	now := uc.clock.Now().UTC()
	err := uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		t, err := uc.tasks.GetForUpdate(txCtx, claims.OrganizationID, taskID)
		if err != nil {
			return err
		}
		if _, _, err := uc.requireManagerTaskScope(txCtx, claims, t); err != nil {
			return err
		}
		if in.Version > 0 && t.DNAVersion > 0 && in.Version != t.DNAVersion {
			return errs.Conflict("Versi Task DNA sudah kedaluwarsa.")
		}
		if in.Version > 0 && t.DNAStatus == "confirmed" {
			return errs.Conflict("Task DNA sudah dikonfirmasi.")
		}

		catalog, _ := uc.comps.List(txCtx, claims.OrganizationID, false)
		compValid := make(map[string]bool, len(catalog))
		for _, c := range catalog {
			compValid[c.ID] = true
		}
		for cid := range seenComps {
			if !compValid[cid] {
				return errs.Validation("Katalog kompetensi atau dependensi tidak valid.")
			}
		}

		if in.Version > 0 && t.DNASourceSnapshot != "" {
			if buildDNASourceSnapshot(t.Title, t.Description, t.ProjectID, catalog) != t.DNASourceSnapshot {
				return errs.Conflict("Sumber tugas berubah. Jalankan analisis ulang.")
			}
		}

		allTasks, _ := uc.tasks.List(txCtx, claims.OrganizationID, "", false)
		projectTasks := make([]task.Task, 0)
		projTaskByID := make(map[string]task.Task)
		for _, pt := range allTasks {
			if pt.ProjectID == t.ProjectID {
				projectTasks = append(projectTasks, pt)
				projTaskByID[pt.ID] = pt
			}
		}
		for _, did := range depIDs {
			if _, ok := projTaskByID[did]; !ok {
				return errs.Validation("Katalog kompetensi atau dependensi tidak valid.")
			}
		}
		if taskCreatesDependencyCycle(projectTasks, t.ID, depIDs) {
			return errs.Validation("Dependensi tugas membentuk siklus.")
		}

		prevQuote := map[string]string{}
		prevModel := "manager-confirmed"
		if t.DNA != nil {
			for _, r := range t.DNA.Requirements {
				prevQuote[r.CompetencyID] = r.Quote
			}
			if strings.TrimSpace(t.DNA.Model) != "" {
				prevModel = t.DNA.Model
			}
		}

		reqs := make([]task.Requirement, 0, len(in.Requirements))
		compIDs := make([]string, 0, len(in.Requirements))
		for _, r := range in.Requirements {
			cid := strings.TrimSpace(r.CompetencyID)
			reqs = append(reqs, task.Requirement{
				CompetencyID: cid,
				Level:        member.Level(r.Level),
				P:            1,
				Quote:        prevQuote[cid],
			})
			compIDs = append(compIDs, cid)
		}
		deps := make([]task.Dependency, 0, len(depIDs))
		for _, did := range depIDs {
			deps = append(deps, task.Dependency{TaskID: did, P: 1})
		}
		confirmedDNA := task.TaskDNA{
			Requirements:     reqs,
			EffortSize:       in.EffortSize,
			EffortP:          1,
			EffortHours:      effortHours,
			Complexity:       member.Level(in.Complexity),
			ComplexitySpread: 0,
			Dependencies:     deps,
			Model:            prevModel,
			Prompt:           "task-dna-v1",
			Confirmed:        true,
			ConfirmedAt:      &now,
		}
		if t.DNAVersion < 1 {
			t.DNAVersion = 1
		}
		t.DNAStatus = "confirmed"
		t.DNA = &confirmedDNA
		t.RemainingHours = effortHours
		t.CompetencyIDs = compIDs
		if t.Status == task.StatusDraft {
			t.Status = task.StatusOpen
		}
		t.UpdatedAt = now
		if err := uc.tasks.Update(txCtx, t); err != nil {
			return err
		}
		result = toApiTaskDNA(t)
		return nil
	})
	if err == nil {
		uc.publish(ctx, claims.OrganizationID, "task_updated", taskID)
	}
	return result, err
}

func (uc *TaskUseCase) loadEngineContext(ctx context.Context, orgID, periodID string) (
	members []member.Member,
	tasks []task.Task,
	settings workspace.EngineSettings,
	names map[string]string,
	err error,
) {
	if periodID == "" {
		p, pErr := uc.ws.GetActivePeriod(ctx, orgID)
		if pErr != nil {
			return nil, nil, settings, nil, pErr
		}
		periodID = p.ID
	}
	members, err = uc.members.List(ctx, orgID, periodID, false)
	if err != nil {
		return
	}
	tasks, err = uc.tasks.List(ctx, orgID, periodID, false)
	if err != nil {
		return
	}
	settings, err = uc.ws.GetEngineSettings(ctx, orgID)
	if err != nil {
		return
	}
	comps, err := uc.comps.List(ctx, orgID, false)
	if err != nil {
		return
	}
	names = make(map[string]string, len(comps))
	for _, c := range comps {
		names[c.ID] = c.Name
	}
	return
}

func (uc *TaskUseCase) RankCandidates(ctx context.Context, claims auth.Claims, taskID string, presetOverride workspace.PresetID) (task.Task, engine.RankResult, engine.Weights, engine.OverrunSummary, workspace.PresetID, error) {
	t, err := uc.tasks.Get(ctx, claims.OrganizationID, taskID)
	if err != nil {
		return task.Task{}, engine.RankResult{}, engine.Weights{}, engine.OverrunSummary{}, "", err
	}
	div, enforced, err := uc.requireManagerTaskScope(ctx, claims, t)
	if err != nil {
		return task.Task{}, engine.RankResult{}, engine.Weights{}, engine.OverrunSummary{}, "", err
	}
	if t.DNA == nil || !t.DNA.Confirmed {
		return task.Task{}, engine.RankResult{}, engine.Weights{}, engine.OverrunSummary{}, "", errs.Validation("Kebutuhan tugas belum dikonfirmasi.")
	}
	normalizeDNASlices(t.DNA)
	if !t.DNA.EffortSize.IsValid() {
		t.DNA.EffortSize = task.EffortM
	}
	if t.DNA.EffortHours <= 0 {
		t.DNA.EffortHours = task.EffortHoursForSize(t.DNA.EffortSize)
	}
	if t.DNA.Complexity > member.LevelExpert {
		t.DNA.Complexity = member.LevelExpert
	}
	members, tasks, settings, names, err := uc.loadEngineContext(ctx, claims.OrganizationID, t.PeriodID)
	if err != nil {
		return task.Task{}, engine.RankResult{}, engine.Weights{}, engine.OverrunSummary{}, "", err
	}
	if enforced {
		scoped := make([]member.Member, 0, len(members))
		for _, m := range members {
			if m.Access == auth.RoleMember && memberInDivision(m, div) {
				scoped = append(scoped, m)
			}
		}
		members = scoped
	}
	if presetOverride.IsValid() {
		settings.Preset = presetOverride
	}
	res := engine.RankCandidates(t, members, tasks, settings, names, uc.todayString())
	w := engine.EffectiveWeights(settings.Preset, t.DNA.Complexity)
	overrun := engine.OverrunFactor(tasks)
	return t, res, w, overrun, settings.Preset, nil
}

func (uc *TaskUseCase) Simulate(ctx context.Context, claims auth.Claims, taskID string, scenario []task.Assignment) (engine.SimulationResult, error) {
	t, err := uc.tasks.Get(ctx, claims.OrganizationID, taskID)
	if err != nil {
		return engine.SimulationResult{}, err
	}
	if _, _, err := uc.requireManagerTaskScope(ctx, claims, t); err != nil {
		return engine.SimulationResult{}, err
	}
	if len(scenario) == 0 {
		return engine.SimulationResult{}, errs.Validation("Pilih minimal satu kandidat untuk disimulasikan.")
	}
	members, tasks, settings, _, err := uc.loadEngineContext(ctx, claims.OrganizationID, t.PeriodID)
	if err != nil {
		return engine.SimulationResult{}, err
	}
	return engine.SimulateWithReserve(t, scenario, members, tasks, settings.OverloadAt, settings.ReserveRatio), nil
}

// AssignInput carries a manager's confirmed assignment decision.
type AssignInput struct {
	Assignments []task.Assignment  `json:"assignments"`
	Preset      workspace.PresetID `json:"preset"`
	ReasonCode  string             `json:"reasonCode"`
	Note        string             `json:"note"`
}

func (uc *TaskUseCase) Assign(ctx context.Context, claims auth.Claims, taskID string, in AssignInput) (task.Task, decision.Decision, error) {
	if len(in.Assignments) == 0 {
		return task.Task{}, decision.Decision{}, errs.Validation("Pilih minimal satu penanggung jawab.")
	}
	seenAssignees := make(map[string]struct{}, len(in.Assignments))
	for _, a := range in.Assignments {
		if a.Hours <= 0 {
			return task.Task{}, decision.Decision{}, errs.Validation("Jam alokasi harus lebih dari 0.")
		}
		if _, dup := seenAssignees[a.MemberID]; dup {
			return task.Task{}, decision.Decision{}, errs.Validation("Karyawan tidak boleh dipilih lebih dari sekali pada tugas yang sama.")
		}
		seenAssignees[a.MemberID] = struct{}{}
	}

	now := uc.clock.Now().UTC()
	var updatedTask task.Task
	var dec decision.Decision
	var memberNotifs []notification.Notice

	err := uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		t, err := uc.tasks.GetForUpdate(txCtx, claims.OrganizationID, taskID)
		if err != nil {
			return err
		}
		if t.Status != task.StatusOpen {
			return errs.Conflict("Tugas ini sudah ditugaskan oleh permintaan lain.")
		}
		if t.DNA == nil || !t.DNA.Confirmed {
			return errs.Validation("Konfirmasi Analisis kebutuhan terlebih dahulu sebelum menetapkan penugasan.")
		}

		members, tasks, settings, names, err := uc.loadEngineContext(txCtx, claims.OrganizationID, t.PeriodID)
		if err != nil {
			return err
		}
		memberByID := make(map[string]member.Member, len(members))
		for _, m := range members {
			memberByID[m.ID] = m
		}
		if div, enforced, err := resolveManagerDivisionScope(txCtx, uc.hr, claims); err != nil {
			return err
		} else if enforced {
			if div == "" {
				return errs.Forbidden("HR belum menetapkan divisi Anda.")
			}
			if !taskInManagerDivision(t, div, memberByID, claims.Email) {
				return errs.Forbidden("Tugas berada di luar divisi Anda.")
			}
			for _, a := range in.Assignments {
				m, ok := memberByID[a.MemberID]
				if !ok || m.Access != auth.RoleMember || !memberInDivision(m, div) {
					return errs.Forbidden("Penerima harus berasal dari divisi Anda.")
				}
			}
			if t.Division == "" {
				t.Division = div
			}
		}
		t.ManagerEmail = claims.Email
		isFreelancerOffer := false
		for _, a := range in.Assignments {
			m, ok := memberByID[a.MemberID]
			if !ok {
				return errs.NotFound("Anggota tidak ditemukan atau tidak aktif: " + a.MemberID)
			}
			if m.EmploymentType == member.EmploymentFreelancer {
				isFreelancerOffer = true
			}
		}

		preset := settings.Preset
		if in.Preset.IsValid() {
			preset = in.Preset
		}
		settings.Preset = preset

		ranked := engine.RankCandidates(t, members, tasks, settings, names, uc.todayString())
		topLimit := 3
		if len(ranked.Candidates) < topLimit {
			topLimit = len(ranked.Candidates)
		}
		var rank *int
		isSplit := len(in.Assignments) > 1
		if !isSplit {
			for i := 0; i < topLimit; i++ {
				if ranked.Candidates[i].Member.ID == in.Assignments[0].MemberID {
					r := i + 1
					rank = &r
					break
				}
			}
		} else {
			r := 1
			rank = &r
		}

		if rank == nil && !isSplit {
			if _, valid := decision.OverrideReasonLabels[in.ReasonCode]; !valid {
				return errs.Validation("Pilih alasan memilih di luar tiga teratas.")
			}
			if in.ReasonCode == "lainnya" && strings.TrimSpace(in.Note) == "" {
				return errs.Validation("Tulis catatan alasan override.")
			}
		}

		sim := engine.SimulateWithReserve(t, in.Assignments, members, tasks, settings.OverloadAt, settings.ReserveRatio)
		decisionMs := int64(180_000)
		if t.FlowStartedAt != nil {
			ms := now.Sub(*t.FlowStartedAt).Milliseconds()
			if ms > 0 {
				decisionMs = ms
			}
		}

		kptCode, err := uc.decs.NextDecisionCode(txCtx, claims.OrganizationID)
		if err != nil {
			return err
		}

		mids := make([]string, len(in.Assignments))
		for i, a := range in.Assignments {
			mids[i] = a.MemberID
		}
		dec = decision.Decision{
			ID:             kptCode,
			OrganizationID: claims.OrganizationID,
			TaskID:         t.ID,
			DecidedBy:      claims.UserID,
			MemberIDs:      mids,
			Rank:           rank,
			Offer:          isFreelancerOffer,
			Preset:         preset,
			ReasonCode:     in.ReasonCode,
			Note:           strings.TrimSpace(in.Note),
			DecidedAt:      now.Format(time.RFC3339),
			DecisionMs:     decisionMs,
			ConflictsSeen:  len(sim.Conflicts),
		}

		t.Status = task.StatusWaiting
		t.WorkStage = task.WorkStageTodo
		t.Proposal = isFreelancerOffer
		t.Assignments = in.Assignments
		t.ResponseReason = ""
		t.RemainingHours = t.EffortOrRemaining()
		actText := "Penugasan dikirim"
		if isFreelancerOffer {
			actText = "Tawaran dikirim ke freelancer"
		}
		t.Activity = append(t.Activity, task.ActivityEntry{
			ID:    uuid.NewString(),
			Actor: claims.Name,
			Text:  actText,
			At:    now.Format(time.RFC3339),
		})
		t.UpdatedAt = now
		if err := uc.tasks.Update(txCtx, t); err != nil {
			return err
		}
		if err := uc.decs.Create(txCtx, dec); err != nil {
			return err
		}
		updatedTask = t

		for _, a := range in.Assignments {
			if u, uErr := uc.auth.GetUserByMemberID(txCtx, claims.OrganizationID, a.MemberID); uErr == nil {
				title := "Penugasan baru: " + t.Title
				sub := fmt.Sprintf("%s menugaskan %.1f jam. Terima atau buka pekerjaan.", claims.Name, a.Hours)
				if memberByID[a.MemberID].EmploymentType == member.EmploymentFreelancer {
					title = "Tawaran penugasan baru: " + t.Title
					sub = fmt.Sprintf("%s menawarkan %.1f jam. Terima atau ajukan alasan penolakan.", claims.Name, a.Hours)
				}
				memberNotifs = append(memberNotifs, notification.Notice{
					ID:             fmt.Sprintf("assign-%s-%s", t.ID, a.MemberID),
					OrganizationID: claims.OrganizationID,
					UserID:         u.ID,
					Title:          title,
					Subtitle:       sub,
					Href:           "/saya/tugas/" + t.ID,
					Kind:           notification.KindTaskAssigned,
					CreatedAt:      now,
				})
			}
		}
		return nil
	})
	if err != nil {
		return task.Task{}, decision.Decision{}, err
	}
	for _, n := range memberNotifs {
		_ = uc.notifs.Upsert(ctx, n)
	}
	uc.publish(ctx, claims.OrganizationID, "task_updated", updatedTask.ID)
	if len(memberNotifs) > 0 {
		uc.publish(ctx, claims.OrganizationID, "notification", updatedTask.ID)
	}
	return updatedTask, dec, nil
}

func (uc *TaskUseCase) RejectRecommendation(ctx context.Context, claims auth.Claims, taskID string, preset workspace.PresetID, reasonCode, note string) (task.Task, decision.Decision, error) {
	if _, valid := decision.RejectReasonLabels[reasonCode]; !valid {
		return task.Task{}, decision.Decision{}, errs.Validation("Pilih alasan menolak rekomendasi.")
	}
	if reasonCode == "lainnya" && strings.TrimSpace(note) == "" {
		return task.Task{}, decision.Decision{}, errs.Validation("Tulis alasannya.")
	}
	now := uc.clock.Now().UTC()
	var updated task.Task
	var dec decision.Decision

	err := uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		t, err := uc.tasks.GetForUpdate(txCtx, claims.OrganizationID, taskID)
		if err != nil {
			return err
		}
		if _, _, err := uc.requireManagerTaskScope(txCtx, claims, t); err != nil {
			return err
		}
		settings, err := uc.ws.GetEngineSettings(txCtx, claims.OrganizationID)
		if err != nil {
			return err
		}
		if !preset.IsValid() {
			preset = settings.Preset
		}
		decisionMs := int64(180_000)
		if t.FlowStartedAt != nil {
			ms := now.Sub(*t.FlowStartedAt).Milliseconds()
			if ms > 0 {
				decisionMs = ms
			}
		}
		code, err := uc.decs.NextDecisionCode(txCtx, claims.OrganizationID)
		if err != nil {
			return err
		}
		dec = decision.Decision{
			ID:             code,
			OrganizationID: claims.OrganizationID,
			TaskID:         t.ID,
			DecidedBy:      claims.UserID,
			MemberIDs:      []string{},
			Rank:           nil,
			Rejected:       true,
			Preset:         preset,
			ReasonCode:     reasonCode,
			Note:           strings.TrimSpace(note),
			DecidedAt:      now.Format(time.RFC3339),
			DecisionMs:     decisionMs,
			ConflictsSeen:  0,
		}
		if err := uc.decs.Create(txCtx, dec); err != nil {
			return err
		}
		if reasonCode == "tunda" {
			t.Status = task.StatusDraft
			t.UpdatedAt = now
			if err := uc.tasks.Update(txCtx, t); err != nil {
				return err
			}
		}
		updated = t
		return nil
	})
	return updated, dec, err
}

func (uc *TaskUseCase) Unassign(ctx context.Context, claims auth.Claims, taskID string) (task.Task, error) {
	now := uc.clock.Now().UTC()
	var updated task.Task
	err := uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		t, err := uc.tasks.GetForUpdate(txCtx, claims.OrganizationID, taskID)
		if err != nil {
			return err
		}
		if _, _, err := uc.requireManagerTaskScope(txCtx, claims, t); err != nil {
			return err
		}
		if t.Status != task.StatusWaiting && t.Status != task.StatusRunning {
			return errs.Validation("Hanya tugas menunggu atau berjalan yang bisa dibatalkan penugasannya.")
		}
		t.Status = task.StatusOpen
		t.Proposal = false
		t.WorkStage = ""
		t.Assignments = []task.Assignment{}
		t.RemainingHours = t.EffortOrRemaining()
		t.Activity = append(t.Activity, task.ActivityEntry{
			ID:    uuid.NewString(),
			Actor: claims.Name,
			Text:  "Penugasan dibatalkan",
			At:    now.Format(time.RFC3339),
		})
		t.UpdatedAt = now
		if err := uc.tasks.Update(txCtx, t); err != nil {
			return err
		}
		updated = t
		return nil
	})
	if err == nil {
		uc.publish(ctx, claims.OrganizationID, "task_updated", updated.ID)
	}
	return updated, err
}

func (uc *TaskUseCase) UpdateStatus(ctx context.Context, claims auth.Claims, taskID string, status task.Status, actualHours, qualityScore *float64) (task.Task, error) {
	if !status.IsValid() {
		return task.Task{}, errs.Validation("Status tidak dikenal.")
	}
	if qualityScore != nil && (*qualityScore < 0 || *qualityScore > 100) {
		return task.Task{}, errs.Validation("Nilai kualitas hasil harus antara 0 dan 100.")
	}
	now := uc.clock.Now().UTC()
	var updated task.Task
	err := uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		t, err := uc.tasks.GetForUpdate(txCtx, claims.OrganizationID, taskID)
		if err != nil {
			return err
		}
		if _, _, err := uc.requireManagerTaskScope(txCtx, claims, t); err != nil {
			return err
		}
		if status == task.StatusDone {
			if actualHours == nil || *actualHours <= 0 {
				return errs.Validation("Isi perkiraan jam aktual lebih dari 0.")
			}
			t.ActualHours = actualHours
			t.QualityScore = qualityScore
			t.CompletedAt = uc.todayString()
			t.RemainingHours = 0
			t.Proposal = false
			t.WorkStage = task.WorkStageDone
			t.Activity = append(t.Activity, task.ActivityEntry{
				ID:    uuid.NewString(),
				Actor: claims.Name,
				Text:  workStageLabels[task.WorkStageDone],
				At:    now.Format(time.RFC3339),
			})
		} else if status == task.StatusOpen {
			t.Assignments = []task.Assignment{}
			t.Proposal = false
			t.WorkStage = ""
			t.ActualHours = nil
			t.CompletedAt = ""
			t.QualityScore = nil
			t.RemainingHours = t.EffortOrRemaining()
		} else if status == task.StatusRunning {
			t.Proposal = false
			if !t.WorkStage.IsValid() || t.WorkStage == task.WorkStageDone {
				t.WorkStage = task.WorkStageDoing
			}
			t.Activity = append(t.Activity, task.ActivityEntry{
				ID:    uuid.NewString(),
				Actor: claims.Name,
				Text:  "Tugas dijalankan",
				At:    now.Format(time.RFC3339),
			})
		}
		t.Status = status
		t.UpdatedAt = now
		if err := uc.tasks.Update(txCtx, t); err != nil {
			return err
		}
		if t.Status == task.StatusDone && t.ParentTaskID != "" {
			if err := aggregateParentContainer(txCtx, uc.tasks, claims.OrganizationID, t.ParentTaskID, uc.todayString(), now); err != nil {
				return err
			}
		}
		updated = t
		return nil
	})
	if err == nil {
		uc.publish(ctx, claims.OrganizationID, "task_updated", updated.ID)
	}
	return updated, err
}

// TransitionWorkflow moves a running, non-proposal assigned task between todo/doing/blocked/done stages.
func (uc *TaskUseCase) TransitionWorkflow(ctx context.Context, claims auth.Claims, taskID string, stage task.WorkStage, reason string, actualHours *float64) (task.Task, error) {
	if !stage.IsValid() {
		return task.Task{}, errs.Validation("Tahap progres tidak valid.")
	}
	reason = strings.TrimSpace(reason)
	if stage == task.WorkStageBlocked && len([]rune(reason)) < 10 {
		return task.Task{}, errs.Validation("Alasan hambatan minimal 10 karakter.")
	}
	if stage == task.WorkStageDone && (actualHours == nil || *actualHours <= 0) {
		return task.Task{}, errs.Validation("Isi jam aktual lebih dari 0 saat menandai selesai.")
	}

	now := uc.clock.Now().UTC()
	var updated task.Task
	err := uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		t, err := uc.tasks.GetForUpdate(txCtx, claims.OrganizationID, taskID)
		if err != nil {
			return err
		}
		if !claims.Role.CanManage() {
			if claims.Role.IsHR() || claims.MemberID == "" {
				return errs.Forbidden("Kamu tidak memiliki izin memperbarui papan kerja ini.")
			}
			assigned := false
			for _, a := range t.Assignments {
				if a.MemberID == claims.MemberID {
					assigned = true
					break
				}
			}
			if !assigned {
				return errs.Forbidden("Tugas ini tidak ditugaskan kepadamu.")
			}
		} else if claims.Role == auth.RoleManager {
			if _, _, err := uc.requireManagerTaskScope(txCtx, claims, t); err != nil {
				return err
			}
		}
		if t.Status != task.StatusRunning || t.Proposal || len(t.Assignments) == 0 || t.IsContainer {
			return errs.Conflict("Progres papan kerja hanya tersedia untuk tugas berjalan yang sudah diterima.")
		}
		if t.WorkStage == task.WorkStageReview {
			return errs.Conflict("Hasil sedang menunggu tinjauan Manager.")
		}
		effectiveTarget := stage
		if stage == task.WorkStageDone && t.RequiresReview {
			effectiveTarget = task.WorkStageReview
		}
		if t.EffectiveWorkStage() == effectiveTarget {
			updated = t
			return nil
		}

		if effectiveTarget == task.WorkStageDone || effectiveTarget == task.WorkStageReview {
			for _, item := range t.Checklist {
				if !item.Done {
					return errs.Validation("Selesaikan semua langkah sebelum mengajukan hasil.")
				}
			}
			if actualHours == nil || *actualHours <= 0 {
				return errs.Validation("Isi jam aktual lebih dari 0 saat menandai selesai.")
			}
			t.ActualHours = actualHours
		}

		t.WorkStage = effectiveTarget
		if effectiveTarget == task.WorkStageDone {
			t.Status = task.StatusDone
			t.CompletedAt = uc.todayString()
			t.RemainingHours = 0
		} else {
			t.Status = task.StatusRunning
		}
		if effectiveTarget == task.WorkStageBlocked {
			t.BlockedReason = reason
		} else if effectiveTarget != task.WorkStageDone {
			t.BlockedReason = ""
		}
		text := workStageLabels[effectiveTarget]
		if reason != "" {
			text += " · " + reason
		}
		t.Activity = append(t.Activity, task.ActivityEntry{
			ID:    uuid.NewString(),
			Actor: claims.Name,
			Text:  text,
			At:    now.Format(time.RFC3339),
		})
		t.UpdatedAt = now
		if err := uc.tasks.Update(txCtx, t); err != nil {
			return err
		}
		if effectiveTarget == task.WorkStageDone && t.ParentTaskID != "" {
			if err := aggregateParentContainer(txCtx, uc.tasks, claims.OrganizationID, t.ParentTaskID, uc.todayString(), now); err != nil {
				return err
			}
		}
		updated = t
		return nil
	})
	if err != nil {
		return task.Task{}, err
	}
	uc.publish(ctx, claims.OrganizationID, "task_updated", updated.ID)
	if stage == task.WorkStageBlocked {
		uc.publish(ctx, claims.OrganizationID, "notification", updated.ID)
	}
	return updated, nil
}

// AddComment appends a task comment with validated @mentions and notifies mentioned members.
func (uc *TaskUseCase) AddComment(ctx context.Context, claims auth.Claims, taskID, text string, mentions []string) (task.Task, task.Comment, error) {
	text = strings.TrimSpace(text)
	if len([]rune(text)) == 0 || len([]rune(text)) > 4000 {
		return task.Task{}, task.Comment{}, errs.Validation("Isi komentar wajib diisi (maksimal 4000 karakter).")
	}

	now := uc.clock.Now().UTC()
	var updated task.Task
	var created task.Comment
	var notices []notification.Notice

	err := uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		t, err := uc.tasks.GetForUpdate(txCtx, claims.OrganizationID, taskID)
		if err != nil {
			return err
		}
		if !claims.Role.CanManage() && !t.CanMemberRead(claims.MemberID) {
			return errs.Forbidden("Kamu tidak memiliki akses untuk berkomentar pada tugas ini.")
		}
		if claims.Role == auth.RoleManager {
			if _, _, err := uc.requireManagerTaskScope(txCtx, claims, t); err != nil {
				return err
			}
		}

		activePeriod, pErr := uc.ws.GetActivePeriod(txCtx, claims.OrganizationID)
		validMentions := make([]string, 0, len(mentions))
		seen := make(map[string]struct{}, len(mentions))
		if pErr == nil && len(mentions) > 0 {
			members, _ := uc.members.List(txCtx, claims.OrganizationID, activePeriod.ID, false)
			memberExists := make(map[string]bool, len(members))
			for _, m := range members {
				memberExists[m.ID] = true
			}
			for _, mid := range mentions {
				mid = strings.TrimSpace(mid)
				if !memberExists[mid] {
					continue
				}
				if _, dup := seen[mid]; dup {
					continue
				}
				seen[mid] = struct{}{}
				validMentions = append(validMentions, mid)
			}
		}

		created = task.Comment{
			ID:       uuid.NewString(),
			Author:   claims.Name,
			Text:     text,
			Mentions: validMentions,
			At:       now.Format(time.RFC3339),
		}
		t.Comments = append(t.Comments, created)
		t.UpdatedAt = now
		if err := uc.tasks.Update(txCtx, t); err != nil {
			return err
		}
		updated = t

		for _, mid := range validMentions {
			if mid == claims.MemberID {
				continue
			}
			if u, uErr := uc.auth.GetUserByMemberID(txCtx, claims.OrganizationID, mid); uErr == nil {
				notices = append(notices, notification.Notice{
					ID:             fmt.Sprintf("mention-%s-%s", created.ID, mid),
					OrganizationID: claims.OrganizationID,
					UserID:         u.ID,
					Title:          claims.Name + " menandaimu",
					Subtitle:       t.Title + " · " + text,
					Href:           "/saya/tugas/" + t.ID,
					Kind:           notification.KindReminder,
					CreatedAt:      now,
				})
			}
		}
		return nil
	})
	if err != nil {
		return task.Task{}, task.Comment{}, err
	}
	for _, n := range notices {
		_ = uc.notifs.Upsert(ctx, n)
	}
	uc.publish(ctx, claims.OrganizationID, "task_updated", updated.ID)
	if len(notices) > 0 {
		uc.publish(ctx, claims.OrganizationID, "notification", updated.ID)
	}
	return updated, created, nil
}

// DecideExtraTime approves or rejects a pending extra-time request without changing dueDate/dueTime.
func (uc *TaskUseCase) DecideExtraTime(ctx context.Context, claims auth.Claims, taskID string, approve bool) (task.Task, error) {
	now := uc.clock.Now().UTC()
	var updated task.Task
	var memberNotice *notification.Notice

	err := uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		t, err := uc.tasks.GetForUpdate(txCtx, claims.OrganizationID, taskID)
		if err != nil {
			return err
		}
		if _, _, err := uc.requireManagerTaskScope(txCtx, claims, t); err != nil {
			return err
		}
		next, ok := engine.DecideExtraTime(t, approve)
		if !ok {
			return errs.WithCode(errs.KindConflict, "no_pending_request", "Tidak ada permintaan tambahan waktu yang menunggu.")
		}
		next.UpdatedAt = now
		if err := uc.tasks.Update(txCtx, next); err != nil {
			return err
		}
		updated = next

		if u, uErr := uc.auth.GetUserByMemberID(txCtx, claims.OrganizationID, next.ExtraTime.MemberID); uErr == nil {
			statusWord := "tidak disetujui"
			if approve {
				statusWord = fmt.Sprintf("disetujui (+%.1f jam)", next.ExtraTime.Hours)
			}
			memberNotice = &notification.Notice{
				ID:             fmt.Sprintf("waktu-dec-%s-%d", t.ID, now.UnixNano()),
				OrganizationID: claims.OrganizationID,
				UserID:         u.ID,
				Title:          fmt.Sprintf("Tambahan waktu %s: %s", statusWord, t.Title),
				Subtitle:       claims.Name + " telah meninjau permintaan tambahan waktumu.",
				Href:           "/saya",
				Kind:           notification.KindTaskResponse,
				CreatedAt:      now,
			}
		}
		return nil
	})
	if err != nil {
		return task.Task{}, err
	}
	if memberNotice != nil {
		_ = uc.notifs.Upsert(ctx, *memberNotice)
	}
	return updated, nil
}

// UpdateResultNote sets or clears the manager's plain-text result note on a completed task.
func (uc *TaskUseCase) UpdateResultNote(ctx context.Context, claims auth.Claims, taskID, note string) (task.Task, error) {
	var updated task.Task
	err := uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		t, err := uc.tasks.GetForUpdate(txCtx, claims.OrganizationID, taskID)
		if err != nil {
			return err
		}
		if _, _, err := uc.requireManagerTaskScope(txCtx, claims, t); err != nil {
			return err
		}
		if t.Status != task.StatusDone {
			return errs.Validation("Catatan hasil hanya dapat dicatat untuk tugas yang sudah selesai.")
		}
		t.ResultNote = strings.TrimSpace(note)
		t.UpdatedAt = uc.clock.Now().UTC()
		if err := uc.tasks.Update(txCtx, t); err != nil {
			return err
		}
		updated = t
		return nil
	})
	return updated, err
}

// ReviewChangeRequest marks a freelancer's change request on a task as reviewed.
func (uc *TaskUseCase) ReviewChangeRequest(ctx context.Context, claims auth.Claims, taskID string) (task.Task, error) {
	var updated task.Task
	err := uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		t, err := uc.tasks.GetForUpdate(txCtx, claims.OrganizationID, taskID)
		if err != nil {
			return err
		}
		if _, _, err := uc.requireManagerTaskScope(txCtx, claims, t); err != nil {
			return err
		}
		if t.ChangeRequest == nil || t.ChangeRequest.Status != "pending" {
			return errs.Conflict("Tidak ada permintaan perubahan yang menunggu tinjauan.")
		}
		cr := *t.ChangeRequest
		cr.Status = "reviewed"
		t.ChangeRequest = &cr
		t.UpdatedAt = uc.clock.Now().UTC()
		if err := uc.tasks.Update(txCtx, t); err != nil {
			return err
		}
		updated = t
		return nil
	})
	return updated, err
}

// ImportTaskRow represents the validation/import outcome for one CSV line.
type ImportTaskRow struct {
	Line  int        `json:"line"`
	Task  *task.Task `json:"task,omitempty"`
	Error string     `json:"error,omitempty"`
}

// ImportTasksCSV validates (dryRun=true) or persists (dryRun=false) bulk CSV tasks including external tasks.
func (uc *TaskUseCase) ImportTasksCSV(ctx context.Context, claims auth.Claims, csvText string, dryRun bool) ([]ImportTaskRow, error) {
	raw := strings.TrimSpace(csvText)
	if raw == "" {
		return nil, errs.Validation("Data CSV tidak boleh kosong.")
	}
	rawLines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	if len(rawLines) == 0 || !strings.HasPrefix(strings.ToLower(strings.TrimSpace(rawLines[0])), "judul,") {
		return nil, errs.Validation("Baris pertama harus header: judul,proyek,tenggat,jam_tenggat,prioritas,dikelola_di,penanggung_jawab,jam,deskripsi.")
	}

	period, err := uc.ws.GetActivePeriod(ctx, claims.OrganizationID)
	if err != nil {
		return nil, err
	}
	projects, err := uc.projects.List(ctx, claims.OrganizationID, false)
	if err != nil {
		return nil, err
	}
	members, err := uc.members.List(ctx, claims.OrganizationID, period.ID, false)
	if err != nil {
		return nil, err
	}
	existingTasks, err := uc.tasks.List(ctx, claims.OrganizationID, period.ID, false)
	if err != nil {
		return nil, err
	}
	catalog, _ := uc.comps.List(ctx, claims.OrganizationID, false)

	projectExists := make(map[string]bool, len(projects))
	for _, p := range projects {
		projectExists[p.ID] = true
	}
	memberByEmail := make(map[string]member.Member, len(members))
	for _, m := range members {
		memberByEmail[strings.ToLower(m.Email)] = m
	}
	seen := make(map[string]bool, len(existingTasks))
	maxNum := 140
	for _, t := range existingTasks {
		seen[t.ProjectID+"|"+strings.ToLower(t.Title)] = true
		if strings.HasPrefix(t.ID, "TGS-") {
			if n, convErr := strconv.Atoi(strings.TrimPrefix(t.ID, "TGS-")); convErr == nil && n > maxNum {
				maxNum = n
			}
		}
	}

	today := uc.todayString()
	now := uc.clock.Now().UTC()
	nowStr := now.Format(time.RFC3339)
	previewSeq := maxNum + 1

	rows := make([]ImportTaskRow, 0)
	var validTasks []task.Task
	var validIndices []int

	for idx, rawLine := range rawLines[1:] {
		if strings.TrimSpace(rawLine) == "" {
			continue
		}
		lineNum := idx + 2
		cells := strings.Split(rawLine, ",")
		getCell := func(i int) string {
			if i < len(cells) {
				return strings.TrimSpace(cells[i])
			}
			return ""
		}
		title := getCell(0)
		projectID := getCell(1)
		dueDate := getCell(2)
		dueTime := getCell(3)
		prioStr := getCell(4)
		source := getCell(5)
		ownerEmail := getCell(6)
		hrsStr := getCell(7)
		desc := ""
		if len(cells) > 8 {
			desc = strings.TrimSpace(strings.Join(cells[8:], ","))
		}

		if title == "" {
			rows = append(rows, ImportTaskRow{Line: lineNum, Error: "Judul kosong"})
			continue
		}
		if !projectExists[projectID] {
			rows = append(rows, ImportTaskRow{Line: lineNum, Error: fmt.Sprintf("Proyek %q tidak ada", projectID)})
			continue
		}
		if _, pErr := time.Parse("2006-01-02", dueDate); pErr != nil || len(dueDate) != 10 {
			rows = append(rows, ImportTaskRow{Line: lineNum, Error: fmt.Sprintf("Tenggat %q bukan tanggal YYYY-MM-DD", dueDate)})
			continue
		}
		if dueDate < today {
			rows = append(rows, ImportTaskRow{Line: lineNum, Error: "Tenggat sudah lewat"})
			continue
		}
		if dueTime != "" && !dueTimeRe.MatchString(dueTime) {
			rows = append(rows, ImportTaskRow{Line: lineNum, Error: fmt.Sprintf("Jam tenggat %q bukan HH:MM", dueTime)})
			continue
		}
		if prioStr == "" {
			prioStr = string(task.PriorityNormal)
		}
		prio := task.Priority(prioStr)
		if !prio.IsValid() {
			rows = append(rows, ImportTaskRow{Line: lineNum, Error: fmt.Sprintf("Prioritas %q bukan rendah/normal/tinggi", prioStr)})
			continue
		}
		dupKey := projectID + "|" + strings.ToLower(title)
		if seen[dupKey] {
			rows = append(rows, ImportTaskRow{Line: lineNum, Error: "Duplikat: judul yang sama sudah ada di proyek ini"})
			continue
		}

		dt := dueTime
		if dt == "" {
			dt = "17:00"
		}
		createdDiv := ""
		if callerDiv, enforced, _ := resolveManagerDivisionScope(ctx, uc.hr, claims); enforced {
			createdDiv = callerDiv
		}
		built := task.Task{
			OrganizationID: claims.OrganizationID,
			Division:       createdDiv,
			ManagerEmail:   claims.Email,
			DepartmentID:   deptIDForDivision(createdDiv),
			ProjectID:      projectID,
			PeriodID:       period.ID,
			Title:          title,
			Description:    desc,
			DueDate:        dueDate,
			DueTime:        dt,
			Priority:       prio,
			CompetencyIDs:  []string{},
			CreatedAt:      nowStr,
			CreatedBy:      claims.UserID,
			UpdatedAt:      now,
		}

		if source != "" {
			m, ok := memberByEmail[strings.ToLower(ownerEmail)]
			if !ok {
				rows = append(rows, ImportTaskRow{Line: lineNum, Error: fmt.Sprintf("Penanggung jawab %q tidak terdaftar", ownerEmail)})
				continue
			}
			hrsVal, hErr := strconv.ParseFloat(strings.ReplaceAll(hrsStr, ",", "."), 64)
			if hErr != nil || hrsVal <= 0 {
				rows = append(rows, ImportTaskRow{Line: lineNum, Error: "Pekerjaan eksternal perlu jam lebih dari 0"})
				continue
			}
			built.Status = task.StatusRunning
			built.Assignments = []task.Assignment{{MemberID: m.ID, Hours: hrsVal}}
			built.RemainingHours = hrsVal
			built.ExternalSource = source
		} else {
			if len([]rune(desc)) < 20 {
				rows = append(rows, ImportTaskRow{Line: lineNum, Error: "Deskripsi minimal 20 karakter supaya kebutuhan bisa diurai"})
				continue
			}
			built.Status = task.StatusOpen
			built.Assignments = []task.Assignment{}
			built.RemainingHours = 0
			if !dryRun && uc.ai != nil {
				if dna, aErr := uc.ai.Analyze(ctx, title, desc, prio, catalog, existingTasks); aErr == nil {
					built.DNA = &dna
					built.RemainingHours = dna.EffortHours
				}
			}
		}

		seen[dupKey] = true
		built.ID = fmt.Sprintf("TGS-%04d", previewSeq)
		previewSeq++
		cp := built
		rows = append(rows, ImportTaskRow{Line: lineNum, Task: &cp})
		validTasks = append(validTasks, built)
		validIndices = append(validIndices, len(rows)-1)
	}

	if dryRun || len(validTasks) == 0 {
		return rows, nil
	}

	err = uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		for i, t := range validTasks {
			code, codeErr := uc.tasks.NextTaskCode(txCtx, claims.OrganizationID)
			if codeErr != nil {
				return codeErr
			}
			t.ID = code
			if err := uc.tasks.Create(txCtx, t); err != nil {
				return err
			}
			cp := t
			rows[validIndices[i]].Task = &cp
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (uc *TaskUseCase) BatchPreview(ctx context.Context, claims auth.Claims, preset workspace.PresetID) ([]engine.BatchPair, error) {
	members, tasks, settings, names, err := uc.loadEngineContext(ctx, claims.OrganizationID, "")
	if err != nil {
		return nil, err
	}
	if preset.IsValid() {
		settings.Preset = preset
	}
	div, enforced, err := resolveManagerDivisionScope(ctx, uc.hr, claims)
	if err != nil {
		return nil, err
	}
	if enforced && div == "" {
		return []engine.BatchPair{}, nil
	}
	memberByID := make(map[string]member.Member, len(members))
	for _, m := range members {
		memberByID[m.ID] = m
	}
	if enforced {
		scoped := make([]member.Member, 0, len(members))
		for _, m := range members {
			if m.Access == auth.RoleMember && memberInDivision(m, div) {
				scoped = append(scoped, m)
			}
		}
		members = scoped
	}
	var open []task.Task
	for _, t := range tasks {
		if t.Status == task.StatusOpen && !t.IsContainer && t.DNA != nil && t.DNA.Confirmed {
			if enforced && !taskInManagerDivision(t, div, memberByID, claims.Email) {
				continue
			}
			open = append(open, t)
		}
	}
	return engine.AllocateBatch(open, members, tasks, settings, names, uc.todayString()), nil
}

// BatchCommitItem specifies one task-member allocation chosen by manager from batch preview.
type BatchCommitItem struct {
	TaskID   string  `json:"taskId"`
	MemberID string  `json:"memberId"`
	Hours    float64 `json:"hours"`
}

func (uc *TaskUseCase) BatchCommit(ctx context.Context, claims auth.Claims, preset workspace.PresetID, items []BatchCommitItem) ([]task.Task, error) {
	if len(items) == 0 {
		return nil, errs.Validation("Pilih minimal satu tugas untuk ditetapkan.")
	}
	now := uc.clock.Now().UTC()
	var results []task.Task
	var notifs []notification.Notice

	err := uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		settings, err := uc.ws.GetEngineSettings(txCtx, claims.OrganizationID)
		if err != nil {
			return err
		}
		if preset.IsValid() {
			settings.Preset = preset
		}
		activePeriod, pErr := uc.ws.GetActivePeriod(txCtx, claims.OrganizationID)
		memberTypeByID := make(map[string]member.EmploymentType)
		memberByID := make(map[string]member.Member)
		if pErr == nil {
			if mList, mErr := uc.members.List(txCtx, claims.OrganizationID, activePeriod.ID, false); mErr == nil {
				for _, m := range mList {
					memberTypeByID[m.ID] = m.EmploymentType
					memberByID[m.ID] = m
				}
			}
		}
		div, enforced, err := resolveManagerDivisionScope(txCtx, uc.hr, claims)
		if err != nil {
			return err
		}
		if enforced && div == "" {
			return errs.Forbidden("HR belum menetapkan divisi Anda.")
		}

		for _, item := range items {
			empType, ok := memberTypeByID[item.MemberID]
			if !ok && len(memberTypeByID) > 0 {
				return errs.NotFound("Anggota tidak ditemukan atau tidak aktif: " + item.MemberID)
			}
			t, err := uc.tasks.GetForUpdate(txCtx, claims.OrganizationID, item.TaskID)
			if err != nil {
				return err
			}
			if enforced {
				m := memberByID[item.MemberID]
				if !taskInManagerDivision(t, div, memberByID, claims.Email) || m.Access != auth.RoleMember || !memberInDivision(m, div) {
					return errs.Forbidden("Penugasan dan penerima harus berada dalam divisi Anda.")
				}
				if t.Division == "" {
					t.Division = div
				}
			}
			t.ManagerEmail = claims.Email
			if t.Status != task.StatusOpen {
				return errs.Conflict(fmt.Sprintf("Tugas %s sudah tidak berstatus belum ditugaskan.", t.ID))
			}
			hrs := item.Hours
			if hrs <= 0 {
				hrs = t.EffortOrRemaining()
			}
			if hrs <= 0 {
				hrs = 4
			}
			code, err := uc.decs.NextDecisionCode(txCtx, claims.OrganizationID)
			if err != nil {
				return err
			}
			isOffer := empType == member.EmploymentFreelancer
			r1 := 1
			dec := decision.Decision{
				ID:             code,
				OrganizationID: claims.OrganizationID,
				TaskID:         t.ID,
				DecidedBy:      claims.UserID,
				MemberIDs:      []string{item.MemberID},
				Rank:           &r1,
				Offer:          isOffer,
				Preset:         settings.Preset,
				Note:           "Penugasan massal",
				DecidedAt:      now.Format(time.RFC3339),
				DecisionMs:     3 * 60_000,
				ConflictsSeen:  0,
			}
			t.Status = task.StatusWaiting
			t.WorkStage = task.WorkStageTodo
			t.Proposal = isOffer
			t.Assignments = []task.Assignment{{MemberID: item.MemberID, Hours: hrs}}
			t.RemainingHours = hrs
			t.ResponseReason = ""
			t.Activity = append(t.Activity, task.ActivityEntry{
				ID:    uuid.NewString(),
				Actor: claims.Name,
				Text:  "Penugasan massal dikirim",
				At:    now.Format(time.RFC3339),
			})
			t.UpdatedAt = now
			if err := uc.tasks.Update(txCtx, t); err != nil {
				return err
			}
			if err := uc.decs.Create(txCtx, dec); err != nil {
				return err
			}
			results = append(results, t)
			if u, uErr := uc.auth.GetUserByMemberID(txCtx, claims.OrganizationID, item.MemberID); uErr == nil {
				notifs = append(notifs, notification.Notice{
					ID:             fmt.Sprintf("assign-%s-%s", t.ID, item.MemberID),
					OrganizationID: claims.OrganizationID,
					UserID:         u.ID,
					Title:          "Penugasan baru: " + t.Title,
					Subtitle:       fmt.Sprintf("%s menetapkanmu lewat penugasan massal.", claims.Name),
					Href:           "/saya/tugas/" + t.ID,
					Kind:           notification.KindTaskAssigned,
					CreatedAt:      now,
				})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, n := range notifs {
		_ = uc.notifs.Upsert(ctx, n)
	}
	uc.publish(ctx, claims.OrganizationID, "task_updated", "")
	if len(notifs) > 0 {
		uc.publish(ctx, claims.OrganizationID, "notification", "")
	}
	return results, nil
}

// ExecutionDataPatch holds partial execution updates submitted by an active primary assignee.
type ExecutionDataPatch struct {
	RemainingHours    *float64
	HasRemainingHours bool
	ResultNote        *string
	HasResultNote     bool
	DeliverableURL    *string
	HasDeliverableURL bool
	Checklist         *[]task.ChecklistItem
	HasChecklist      bool
}

// UpdateExecutionData updates remainingHours, resultNote, deliverableUrl, or checklist toggles on an active task.
func (uc *TaskUseCase) UpdateExecutionData(ctx context.Context, claims auth.Claims, taskID string, in ExecutionDataPatch) (task.Task, error) {
	if claims.Role.IsHR() || claims.MemberID == "" {
		return task.Task{}, errs.Forbidden("Pengerjaan hanya diperbarui penanggung jawab aktif.")
	}
	now := uc.clock.Now().UTC()
	var updated task.Task

	err := uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		t, err := uc.tasks.GetForUpdate(txCtx, claims.OrganizationID, taskID)
		if err != nil {
			return err
		}
		assigned := false
		for _, a := range t.Assignments {
			if a.MemberID == claims.MemberID {
				assigned = true
				break
			}
		}
		if !assigned || t.IsContainer || t.Status == task.StatusDone || t.Proposal || t.Status != task.StatusRunning {
			return errs.Forbidden("Pengerjaan hanya diperbarui penanggung jawab aktif.")
		}
		if t.WorkStage == task.WorkStageReview {
			return errs.Conflict("Hasil sedang menunggu tinjauan Manager.")
		}
		if in.HasRemainingHours {
			if in.RemainingHours == nil || math.IsNaN(*in.RemainingHours) || math.IsInf(*in.RemainingHours, 0) || *in.RemainingHours < 0 || *in.RemainingHours > 10000 {
				return errs.Validation("Sisa estimasi tidak valid.")
			}
			t.RemainingHours = *in.RemainingHours
		}
		if in.HasResultNote && in.ResultNote != nil {
			if len([]rune(*in.ResultNote)) > 4000 {
				return errs.Validation("Ringkasan hasil maksimal 4000 karakter.")
			}
			t.ResultNote = strings.TrimSpace(*in.ResultNote)
		}
		if in.HasDeliverableURL && in.DeliverableURL != nil {
			u := strings.TrimSpace(*in.DeliverableURL)
			if len([]rune(u)) > 2000 {
				return errs.Validation("Tautan hasil maksimal 2000 karakter.")
			}
			if u != "" && !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
				return errs.Validation("Gunakan tautan HTTP atau HTTPS.")
			}
			t.DeliverableURL = u
		}
		if in.HasChecklist {
			if in.Checklist == nil || len(*in.Checklist) != len(t.Checklist) {
				return errs.Validation("Definisi langkah hanya ditentukan Manager.")
			}
			nextCL := make([]task.ChecklistItem, len(*in.Checklist))
			for i, item := range *in.Checklist {
				orig := t.Checklist[i]
				if item.ID != orig.ID || item.Text != orig.Text {
					return errs.Validation("Definisi langkah hanya ditentukan Manager.")
				}
				nextCL[i] = task.ChecklistItem{ID: orig.ID, Text: orig.Text, Done: item.Done}
			}
			t.Checklist = nextCL
		}
		t.Activity = append(t.Activity, task.ActivityEntry{
			ID:    uuid.NewString(),
			Actor: claims.Name,
			Text:  "Pengerjaan diperbarui",
			At:    now.Format(time.RFC3339),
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

// ReviewWork approves or requests revision on a task submitted for Manager review.
func (uc *TaskUseCase) ReviewWork(ctx context.Context, claims auth.Claims, taskID string, approve bool, note string) (task.Task, error) {
	if !claims.Role.CanManage() {
		return task.Task{}, errs.Forbidden("Hanya Manager meninjau hasil yang diajukan.")
	}
	note = strings.TrimSpace(note)
	if !approve && len([]rune(note)) < 10 {
		return task.Task{}, errs.Validation("Jelaskan bagian hasil yang perlu direvisi minimal 10 karakter.")
	}
	if len([]rune(note)) > 4000 {
		return task.Task{}, errs.Validation("Catatan tinjauan maksimal 4000 karakter.")
	}

	now := uc.clock.Now().UTC()
	var updated task.Task
	var notifs []notification.Notice

	err := uc.tx.WithinTx(ctx, func(txCtx context.Context) error {
		t, err := uc.tasks.GetForUpdate(txCtx, claims.OrganizationID, taskID)
		if err != nil {
			return err
		}
		if _, _, err := uc.requireManagerTaskScope(txCtx, claims, t); err != nil {
			return err
		}
		if t.WorkStage != task.WorkStageReview {
			return errs.Conflict("Hanya tugas yang menunggu tinjauan yang dapat diputuskan.")
		}
		if t.IsContainer && !approve {
			return errs.Validation("Tinjau bagian yang perlu direvisi sebelum menyelesaikan induk.")
		}
		t.ReviewNote = note
		t.ReviewedBy = claims.Name
		if approve {
			t.Status = task.StatusDone
			t.WorkStage = task.WorkStageDone
			t.RemainingHours = 0
			if t.CompletedAt == "" {
				t.CompletedAt = uc.todayString()
			}
		} else {
			t.Status = task.StatusRunning
			t.WorkStage = task.WorkStageDoing
			if t.RemainingHours < 1 {
				t.RemainingHours = 1
			}
		}
		t.Activity = append(t.Activity, task.ActivityEntry{
			ID:    uuid.NewString(),
			Actor: claims.Name,
			Text:  "Hasil ditinjau Manager",
			At:    now.Format(time.RFC3339),
		})
		t.UpdatedAt = now
		if err := uc.tasks.Update(txCtx, t); err != nil {
			return err
		}
		if approve && t.ParentTaskID != "" {
			if err := aggregateParentContainer(txCtx, uc.tasks, claims.OrganizationID, t.ParentTaskID, uc.todayString(), now); err != nil {
				return err
			}
		}
		updated = t
		for _, a := range t.Assignments {
			if u, uErr := uc.auth.GetUserByMemberID(txCtx, claims.OrganizationID, a.MemberID); uErr == nil {
				title := "Hasil disetujui: " + t.Title
				if !approve {
					title = "Hasil perlu revisi: " + t.Title
				}
				notifs = append(notifs, notification.Notice{
					ID:             fmt.Sprintf("review-%s-%s-%d", t.ID, a.MemberID, now.UnixNano()),
					OrganizationID: claims.OrganizationID,
					UserID:         u.ID,
					Title:          title,
					Subtitle:       note,
					Href:           "/saya",
					Kind:           notification.KindTaskResponse,
					CreatedAt:      now,
				})
			}
		}
		return nil
	})
	if err != nil {
		return task.Task{}, err
	}
	for _, n := range notifs {
		_ = uc.notifs.Upsert(ctx, n)
	}
	uc.publish(ctx, claims.OrganizationID, "task_updated", updated.ID)
	if len(notifs) > 0 {
		uc.publish(ctx, claims.OrganizationID, "notification", updated.ID)
	}
	return updated, nil
}

// aggregateParentContainer updates a parent split-container task once all child tasks reach StatusDone.
func aggregateParentContainer(ctx context.Context, repo port.TaskRepository, orgID, parentID, todayStr string, now time.Time) error {
	if parentID == "" {
		return nil
	}
	parent, err := repo.GetForUpdate(ctx, orgID, parentID)
	if err != nil || !parent.IsContainer {
		return err
	}
	if parent.Status == task.StatusDone || parent.WorkStage == task.WorkStageReview {
		return nil
	}
	all, err := repo.List(ctx, orgID, "", false)
	if err != nil {
		return err
	}
	var children []task.Task
	var totalActual float64
	for _, item := range all {
		if item.ParentTaskID == parent.ID {
			children = append(children, item)
			if item.Status != task.StatusDone {
				return nil
			}
			if item.ActualHours != nil {
				totalActual += *item.ActualHours
			}
		}
	}
	if len(children) == 0 {
		return nil
	}
	if totalActual > 0 {
		prev := 0.0
		if parent.ActualHours != nil {
			prev = *parent.ActualHours
		}
		sum := prev + totalActual
		parent.ActualHours = &sum
	}
	parent.RemainingHours = 0
	if parent.RequiresReview {
		parent.Status = task.StatusRunning
		parent.WorkStage = task.WorkStageReview
	} else {
		parent.Status = task.StatusDone
		parent.WorkStage = task.WorkStageDone
		parent.CompletedAt = todayStr
	}
	parent.UpdatedAt = now
	return repo.Update(ctx, parent)
}
