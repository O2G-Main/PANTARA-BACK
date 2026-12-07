package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Orang2-BU/pantara-back/internal/domain/decision"
	"github.com/Orang2-BU/pantara-back/internal/domain/errs"
	"github.com/Orang2-BU/pantara-back/internal/domain/notification"
	"github.com/Orang2-BU/pantara-back/internal/domain/task"
	"github.com/Orang2-BU/pantara-back/internal/domain/workspace"
)

func scanTask(row interface{ Scan(...any) error }) (task.Task, error) {
	var t task.Task
	var prioStr, statusStr, workStageStr, legacyRaw, asgnsRaw, commentsRaw, activityRaw string
	var checklistRaw, origChecklistRaw, supportRaw, deadlineReqsRaw, resHistoryRaw string
	var actual, quality sql.NullFloat64
	var dnaRaw, dnaSourceRaw, extraRaw, changeRaw sql.NullString
	var flowAt sql.NullTime

	err := row.Scan(
		&t.OrganizationID, &t.ID, &t.Division, &t.ManagerEmail, &t.ProjectID, &t.PeriodID, &t.DepartmentID,
		&t.Title, &t.Description, &t.StartDate, &t.DueDate, &t.DueTime,
		&prioStr, &statusStr, &workStageStr, &t.Proposal,
		&t.IsContainer, &t.ParentTaskID, &t.ParentTaskTitle,
		&t.RequiresReview, &checklistRaw, &origChecklistRaw, &t.DeliverableURL, &t.ReviewNote, &t.ReviewedBy, &t.BlockedReason,
		&t.RemainingHours, &actual, &t.CompletedAt, &quality, &t.ExternalSource,
		&extraRaw, &t.ResultNote, &changeRaw, &t.ResponseReason, &legacyRaw,
		&dnaRaw, &t.DNAVersion, &t.DNAStatus, &dnaSourceRaw,
		&asgnsRaw, &supportRaw, &deadlineReqsRaw, &resHistoryRaw,
		&commentsRaw, &activityRaw, &flowAt, &t.IsArchived, &t.CreatedBy, &t.CreatedAt, &t.UpdatedAt,
	)
	if err != nil {
		if isNoRows(err) {
			return task.Task{}, errs.NotFound("Tugas tidak ditemukan.")
		}
		return task.Task{}, errs.Internal("gagal membaca tugas", err)
	}
	if t.DueTime == "" {
		t.DueTime = "17:00"
	}
	t.Priority = task.Priority(prioStr)
	t.Status = task.Status(statusStr)
	if ws := task.WorkStage(workStageStr); ws.IsValid() {
		t.WorkStage = ws
	}
	if actual.Valid {
		v := actual.Float64
		t.ActualHours = &v
	}
	if quality.Valid {
		v := quality.Float64
		t.QualityScore = &v
	}
	if flowAt.Valid {
		v := flowAt.Time
		t.FlowStartedAt = &v
	}
	_ = json.Unmarshal([]byte(legacyRaw), &t.CompetencyIDs)
	if t.CompetencyIDs == nil {
		t.CompetencyIDs = []string{}
	}
	_ = json.Unmarshal([]byte(asgnsRaw), &t.Assignments)
	if t.Assignments == nil {
		t.Assignments = []task.Assignment{}
	}
	if checklistRaw != "" && checklistRaw != "[]" {
		_ = json.Unmarshal([]byte(checklistRaw), &t.Checklist)
	}
	if origChecklistRaw != "" && origChecklistRaw != "[]" {
		_ = json.Unmarshal([]byte(origChecklistRaw), &t.OriginalChecklist)
	}
	if supportRaw != "" && supportRaw != "[]" {
		_ = json.Unmarshal([]byte(supportRaw), &t.SupportAssignments)
	}
	if deadlineReqsRaw != "" && deadlineReqsRaw != "[]" {
		_ = json.Unmarshal([]byte(deadlineReqsRaw), &t.DeadlineRequests)
	}
	if resHistoryRaw != "" && resHistoryRaw != "[]" {
		_ = json.Unmarshal([]byte(resHistoryRaw), &t.ResolutionHistory)
	}
	if commentsRaw != "" && commentsRaw != "[]" {
		_ = json.Unmarshal([]byte(commentsRaw), &t.Comments)
	}
	if activityRaw != "" && activityRaw != "[]" {
		_ = json.Unmarshal([]byte(activityRaw), &t.Activity)
	}
	if dnaRaw.Valid && dnaRaw.String != "" {
		var dna task.TaskDNA
		if jErr := json.Unmarshal([]byte(dnaRaw.String), &dna); jErr == nil {
			if dna.Requirements == nil {
				dna.Requirements = []task.Requirement{}
			}
			if dna.Dependencies == nil {
				dna.Dependencies = []task.Dependency{}
			}
			t.DNA = &dna
		}
	}
	if dnaSourceRaw.Valid {
		t.DNASourceSnapshot = dnaSourceRaw.String
	}
	if extraRaw.Valid && extraRaw.String != "" {
		var extra task.ExtraTimeRequest
		if jErr := json.Unmarshal([]byte(extraRaw.String), &extra); jErr == nil {
			t.ExtraTime = &extra
		}
	}
	if changeRaw.Valid && changeRaw.String != "" {
		var cr task.ChangeRequest
		if jErr := json.Unmarshal([]byte(changeRaw.String), &cr); jErr == nil {
			t.ChangeRequest = &cr
		}
	}
	return t, nil
}

const taskCols = `organization_id, id, division, manager_email, project_id, period_id, department_id, title, description, start_date, due_date, due_time, priority, status, work_stage, proposal, is_container, parent_task_id, parent_task_title, requires_review, checklist_json, original_checklist_json, deliverable_url, review_note, reviewed_by, blocked_reason, remaining_hours, actual_hours, completed_at, quality_score, external_source, extra_time_json, result_note, change_request_json, response_reason, legacy_competency_ids_json, dna_json, dna_version, dna_status, dna_source_json, assignments_json, support_assignments_json, deadline_requests_json, resolution_history_json, comments_json, activity_json, flow_started_at, is_archived, created_by, created_at, updated_at`

func (r TaskRepo) List(ctx context.Context, orgID, periodID string, includeArchived bool) ([]task.Task, error) {
	q := `SELECT ` + taskCols + ` FROM tasks WHERE organization_id = $1`
	args := []any{orgID}
	if periodID != "" {
		q += ` AND (period_id = $2 OR status = 'selesai')`
		args = append(args, periodID)
	}
	if !includeArchived {
		q += ` AND is_archived = FALSE`
	}
	q += ` ORDER BY created_at DESC, id DESC`
	rows, err := r.exec(ctx).QueryContext(ctx, r.q(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]task.Task, 0)
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (r TaskRepo) Get(ctx context.Context, orgID, id string) (task.Task, error) {
	row := r.exec(ctx).QueryRowContext(ctx, r.q(`SELECT `+taskCols+` FROM tasks WHERE organization_id = $1 AND id = $2 AND is_archived = FALSE`), orgID, id)
	return scanTask(row)
}

func (r TaskRepo) GetForUpdate(ctx context.Context, orgID, id string) (task.Task, error) {
	row := r.exec(ctx).QueryRowContext(ctx, r.q(`SELECT `+taskCols+` FROM tasks WHERE organization_id = $1 AND id = $2 AND is_archived = FALSE`+r.forUpdate()), orgID, id)
	return scanTask(row)
}

func (r TaskRepo) NextTaskCode(ctx context.Context, orgID string) (string, error) {
	ex := r.exec(ctx)
	if _, err := ex.ExecContext(ctx, r.q(`UPDATE organizations SET next_task_seq = next_task_seq + 1 WHERE id = $1`), orgID); err != nil {
		return "", err
	}
	var seq int
	if err := ex.QueryRowContext(ctx, r.q(`SELECT next_task_seq - 1 FROM organizations WHERE id = $1`), orgID).Scan(&seq); err != nil {
		return "", err
	}
	return fmt.Sprintf("TGS-%04d", seq), nil
}

func marshalJSONArray(v any) string {
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return "[]"
	}
	return string(b)
}

func marshalTaskFields(t task.Task) (
	dueTime, workStage string,
	legacyRaw, asgnsRaw, checklistRaw, origChecklistRaw, supportRaw, deadlineReqsRaw, resHistoryRaw, commentsRaw, activityRaw string,
	dnaVal, dnaSourceVal, extraVal, changeVal sql.NullString,
	actualVal, qualityVal sql.NullFloat64,
	flowVal sql.NullTime,
) {
	dueTime = t.DueTime
	if dueTime == "" {
		dueTime = "17:00"
	}
	if t.WorkStage.IsValid() {
		workStage = string(t.WorkStage)
	}
	legacyRaw = marshalJSONArray(t.CompetencyIDs)
	asgnsRaw = marshalJSONArray(t.Assignments)
	checklistRaw = marshalJSONArray(t.Checklist)
	origChecklistRaw = marshalJSONArray(t.OriginalChecklist)
	supportRaw = marshalJSONArray(t.SupportAssignments)
	deadlineReqsRaw = marshalJSONArray(t.DeadlineRequests)
	resHistoryRaw = marshalJSONArray(t.ResolutionHistory)
	commentsRaw = marshalJSONArray(t.Comments)
	activityRaw = marshalJSONArray(t.Activity)
	if t.DNA != nil {
		if b, err := json.Marshal(t.DNA); err == nil {
			dnaVal = sql.NullString{String: string(b), Valid: true}
		}
	}
	if t.DNASourceSnapshot != "" {
		dnaSourceVal = sql.NullString{String: t.DNASourceSnapshot, Valid: true}
	}
	if t.ExtraTime != nil {
		if b, err := json.Marshal(t.ExtraTime); err == nil {
			extraVal = sql.NullString{String: string(b), Valid: true}
		}
	}
	if t.ChangeRequest != nil {
		if b, err := json.Marshal(t.ChangeRequest); err == nil {
			changeVal = sql.NullString{String: string(b), Valid: true}
		}
	}
	if t.ActualHours != nil {
		actualVal = sql.NullFloat64{Float64: *t.ActualHours, Valid: true}
	}
	if t.QualityScore != nil {
		qualityVal = sql.NullFloat64{Float64: *t.QualityScore, Valid: true}
	}
	if t.FlowStartedAt != nil {
		flowVal = sql.NullTime{Time: *t.FlowStartedAt, Valid: true}
	}
	return
}

func (r TaskRepo) Create(ctx context.Context, t task.Task) error {
	dueTime, workStage, legacyRaw, asgnsRaw, checklistRaw, origChecklistRaw, supportRaw, deadlineReqsRaw, resHistoryRaw, commentsRaw, activityRaw, dnaVal, dnaSourceVal, extraVal, changeVal, actualVal, qualityVal, flowVal := marshalTaskFields(t)
	_, err := r.exec(ctx).ExecContext(ctx, r.q(`
		INSERT INTO tasks (`+taskCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32,$33,$34,$35,$36,$37,$38,$39,$40,$41,$42,$43,$44,$45,$46,$47,$48,$49,$50,$51)
	`), t.OrganizationID, t.ID, t.Division, t.ManagerEmail, t.ProjectID, t.PeriodID, t.DepartmentID, t.Title, t.Description, t.StartDate, t.DueDate, dueTime, string(t.Priority), string(t.Status), workStage, t.Proposal, t.IsContainer, t.ParentTaskID, t.ParentTaskTitle, t.RequiresReview, checklistRaw, origChecklistRaw, t.DeliverableURL, t.ReviewNote, t.ReviewedBy, t.BlockedReason, t.RemainingHours, actualVal, t.CompletedAt, qualityVal, t.ExternalSource, extraVal, t.ResultNote, changeVal, t.ResponseReason, legacyRaw, dnaVal, t.DNAVersion, t.DNAStatus, dnaSourceVal, asgnsRaw, supportRaw, deadlineReqsRaw, resHistoryRaw, commentsRaw, activityRaw, flowVal, t.IsArchived, t.CreatedBy, t.CreatedAt, t.UpdatedAt)
	return err
}

func (r TaskRepo) Update(ctx context.Context, t task.Task) error {
	dueTime, workStage, legacyRaw, asgnsRaw, checklistRaw, origChecklistRaw, supportRaw, deadlineReqsRaw, resHistoryRaw, commentsRaw, activityRaw, dnaVal, dnaSourceVal, extraVal, changeVal, actualVal, qualityVal, flowVal := marshalTaskFields(t)
	res, err := r.exec(ctx).ExecContext(ctx, r.q(`
		UPDATE tasks SET division=$1, manager_email=$2, project_id=$3, period_id=$4, department_id=$5, title=$6, description=$7, start_date=$8, due_date=$9, due_time=$10, priority=$11, status=$12, work_stage=$13, proposal=$14, is_container=$15, parent_task_id=$16, parent_task_title=$17, requires_review=$18, checklist_json=$19, original_checklist_json=$20, deliverable_url=$21, review_note=$22, reviewed_by=$23, blocked_reason=$24, remaining_hours=$25, actual_hours=$26, completed_at=$27, quality_score=$28, external_source=$29, extra_time_json=$30, result_note=$31, change_request_json=$32, response_reason=$33, legacy_competency_ids_json=$34, dna_json=$35, dna_version=$36, dna_status=$37, dna_source_json=$38, assignments_json=$39, support_assignments_json=$40, deadline_requests_json=$41, resolution_history_json=$42, comments_json=$43, activity_json=$44, flow_started_at=COALESCE(flow_started_at, $45), is_archived=$46, updated_at=$47
		WHERE organization_id=$48 AND id=$49
	`), t.Division, t.ManagerEmail, t.ProjectID, t.PeriodID, t.DepartmentID, t.Title, t.Description, t.StartDate, t.DueDate, dueTime, string(t.Priority), string(t.Status), workStage, t.Proposal, t.IsContainer, t.ParentTaskID, t.ParentTaskTitle, t.RequiresReview, checklistRaw, origChecklistRaw, t.DeliverableURL, t.ReviewNote, t.ReviewedBy, t.BlockedReason, t.RemainingHours, actualVal, t.CompletedAt, qualityVal, t.ExternalSource, extraVal, t.ResultNote, changeVal, t.ResponseReason, legacyRaw, dnaVal, t.DNAVersion, t.DNAStatus, dnaSourceVal, asgnsRaw, supportRaw, deadlineReqsRaw, resHistoryRaw, commentsRaw, activityRaw, flowVal, t.IsArchived, t.UpdatedAt, t.OrganizationID, t.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errs.NotFound("Tugas tidak ditemukan.")
	}
	return nil
}

func (r TaskRepo) DeleteOrArchive(ctx context.Context, orgID, id string) error {
	var decCount int
	_ = r.exec(ctx).QueryRowContext(ctx, r.q(`SELECT COUNT(1) FROM decisions WHERE organization_id = $1 AND task_id = $2`), orgID, id).Scan(&decCount)
	if decCount > 0 {
		_, err := r.exec(ctx).ExecContext(ctx, r.q(`UPDATE tasks SET is_archived = TRUE, updated_at = $1 WHERE organization_id = $2 AND id = $3`), time.Now().UTC(), orgID, id)
		return err
	}
	_, err := r.exec(ctx).ExecContext(ctx, r.q(`DELETE FROM tasks WHERE organization_id = $1 AND id = $2`), orgID, id)
	return err
}

func (r TaskRepo) SetFlowStartedIfEmpty(ctx context.Context, orgID, id string, at time.Time) error {
	_, err := r.exec(ctx).ExecContext(ctx, r.q(`
		UPDATE tasks SET flow_started_at = $1 WHERE organization_id = $2 AND id = $3 AND flow_started_at IS NULL
	`), at, orgID, id)
	return err
}

// --- DecisionRepo (append-only audit) ---

func scanDecisions(rows *sql.Rows) ([]decision.Decision, error) {
	out := make([]decision.Decision, 0)
	for rows.Next() {
		var d decision.Decision
		var midsRaw, presetStr string
		var rank sql.NullInt64
		if err := rows.Scan(&d.OrganizationID, &d.ID, &d.TaskID, &d.DecidedBy, &midsRaw, &rank, &d.Offer, &d.Rejected, &presetStr, &d.ReasonCode, &d.Note, &d.DecidedAt, &d.DecisionMs, &d.ConflictsSeen); err != nil {
			return nil, err
		}
		d.Preset = workspace.PresetID(presetStr)
		if rank.Valid {
			v := int(rank.Int64)
			d.Rank = &v
		}
		_ = json.Unmarshal([]byte(midsRaw), &d.MemberIDs)
		if d.MemberIDs == nil {
			d.MemberIDs = []string{}
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (r DecisionRepo) List(ctx context.Context, orgID string) ([]decision.Decision, error) {
	rows, err := r.exec(ctx).QueryContext(ctx, r.q(`
		SELECT organization_id, id, task_id, decided_by, member_ids_json, rank, offer, rejected, preset, reason_code, note, decided_at, decision_ms, conflicts_seen
		FROM decisions WHERE organization_id = $1 ORDER BY decided_at DESC, id DESC
	`), orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanDecisions(rows)
}

func (r DecisionRepo) ListByTask(ctx context.Context, orgID, taskID string) ([]decision.Decision, error) {
	rows, err := r.exec(ctx).QueryContext(ctx, r.q(`
		SELECT organization_id, id, task_id, decided_by, member_ids_json, rank, offer, rejected, preset, reason_code, note, decided_at, decision_ms, conflicts_seen
		FROM decisions WHERE organization_id = $1 AND task_id = $2 ORDER BY decided_at DESC, id DESC
	`), orgID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanDecisions(rows)
}

func (r DecisionRepo) NextDecisionCode(ctx context.Context, orgID string) (string, error) {
	ex := r.exec(ctx)
	if _, err := ex.ExecContext(ctx, r.q(`UPDATE organizations SET next_decision_seq = next_decision_seq + 1 WHERE id = $1`), orgID); err != nil {
		return "", err
	}
	var seq int
	if err := ex.QueryRowContext(ctx, r.q(`SELECT next_decision_seq - 1 FROM organizations WHERE id = $1`), orgID).Scan(&seq); err != nil {
		return "", err
	}
	return fmt.Sprintf("KPT-%03d", seq), nil
}

func (r DecisionRepo) Create(ctx context.Context, d decision.Decision) error {
	midsRaw, _ := json.Marshal(d.MemberIDs)
	var rankVal sql.NullInt64
	if d.Rank != nil {
		rankVal = sql.NullInt64{Int64: int64(*d.Rank), Valid: true}
	}
	_, err := r.exec(ctx).ExecContext(ctx, r.q(`
		INSERT INTO decisions (organization_id, id, task_id, decided_by, member_ids_json, rank, offer, rejected, preset, reason_code, note, decided_at, decision_ms, conflicts_seen)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
	`), d.OrganizationID, d.ID, d.TaskID, d.DecidedBy, string(midsRaw), rankVal, d.Offer, d.Rejected, string(d.Preset), d.ReasonCode, d.Note, d.DecidedAt, d.DecisionMs, d.ConflictsSeen)
	return err
}

// --- NotificationRepo ---

func (r NotificationRepo) ListByUser(ctx context.Context, orgID, userID string) ([]notification.Notice, error) {
	rows, err := r.exec(ctx).QueryContext(ctx, r.q(`
		SELECT id, organization_id, user_id, title, subtitle, href, kind, is_read, read_at, created_at
		FROM notifications WHERE organization_id = $1 AND user_id = $2 ORDER BY created_at DESC
	`), orgID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]notification.Notice, 0)
	for rows.Next() {
		var n notification.Notice
		var kindStr string
		var readAt sql.NullTime
		if err := rows.Scan(&n.ID, &n.OrganizationID, &n.UserID, &n.Title, &n.Subtitle, &n.Href, &kindStr, &n.Read, &readAt, &n.CreatedAt); err != nil {
			return nil, err
		}
		n.Kind = notification.Kind(kindStr)
		if readAt.Valid {
			t := readAt.Time
			n.ReadAt = &t
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (r NotificationRepo) Upsert(ctx context.Context, n notification.Notice) error {
	var readAt sql.NullTime
	if n.ReadAt != nil {
		readAt = sql.NullTime{Time: *n.ReadAt, Valid: true}
	}
	_, err := r.exec(ctx).ExecContext(ctx, r.q(`
		INSERT INTO notifications (organization_id, user_id, id, title, subtitle, href, kind, is_read, read_at, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		ON CONFLICT (organization_id, user_id, id) DO UPDATE SET
			title = EXCLUDED.title,
			subtitle = EXCLUDED.subtitle,
			href = EXCLUDED.href,
			is_read = CASE WHEN notifications.is_read THEN TRUE ELSE EXCLUDED.is_read END,
			read_at = COALESCE(notifications.read_at, EXCLUDED.read_at)
	`), n.OrganizationID, n.UserID, n.ID, n.Title, n.Subtitle, n.Href, string(n.Kind), n.Read, readAt, n.CreatedAt)
	return err
}

func (r NotificationRepo) MarkRead(ctx context.Context, orgID, userID, id string, at time.Time) error {
	_, err := r.exec(ctx).ExecContext(ctx, r.q(`
		UPDATE notifications SET is_read = TRUE, read_at = COALESCE(read_at, $1)
		WHERE organization_id = $2 AND user_id = $3 AND id = $4
	`), at, orgID, userID, id)
	return err
}

func (r NotificationRepo) MarkAllRead(ctx context.Context, orgID, userID string, at time.Time) error {
	_, err := r.exec(ctx).ExecContext(ctx, r.q(`
		UPDATE notifications SET is_read = TRUE, read_at = COALESCE(read_at, $1)
		WHERE organization_id = $2 AND user_id = $3 AND is_read = FALSE
	`), at, orgID, userID)
	return err
}
