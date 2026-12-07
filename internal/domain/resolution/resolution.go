package resolution

import "github.com/Orang2-BU/pantara-back/internal/domain/task"

// Change captures an atomic edit to the target task inside a resolution plan.
type Change struct {
	TaskID                string              `json:"taskId"`
	MemberID              *string             `json:"memberId,omitempty"`
	StartDate             *string             `json:"startDate,omitempty"`
	DueDate               *string             `json:"dueDate,omitempty"`
	DueTime               *string             `json:"dueTime,omitempty"`
	RemainingHours        *float64            `json:"remainingHours,omitempty"`
	Description           *string             `json:"description,omitempty"`
	RequirementsConfirmed *bool               `json:"requirementsConfirmed,omitempty"`
	Requirements          *[]task.Requirement `json:"requirements,omitempty"`
}

// Part defines one child subtask when splitting an overloaded or multi-skill task.
type Part struct {
	ID           string             `json:"id"`
	Title        string             `json:"title"`
	Description  string             `json:"description"`
	Hours        float64            `json:"hours"`
	MemberID     string             `json:"memberId,omitempty"`
	StartDate    string             `json:"startDate,omitempty"`
	DueDate      string             `json:"dueDate"`
	DueTime      string             `json:"dueTime,omitempty"`
	Requirements []task.Requirement `json:"requirements"`
	Dependencies []string           `json:"dependencies,omitempty"`
	Checklist    []string           `json:"checklist"`
	Confirmed    bool               `json:"confirmed"`
}

// Support specifies a helper member to assist an overloaded or skill-gapped primary assignee.
type Support struct {
	MemberID string  `json:"memberId"`
	Hours    float64 `json:"hours"`
	Note     string  `json:"note"`
}

// Input matches frontend parseResolutionInput in lib/resolution/contract.ts.
type Input struct {
	TaskID    string   `json:"taskId"`
	Strategy  string   `json:"strategy"`
	Reason    string   `json:"reason"`
	Changes   []Change `json:"changes"`
	Parts     []Part   `json:"parts,omitempty"`
	Support   *Support `json:"support,omitempty"`
	HRRequest string   `json:"hrRequest,omitempty"`
}

// Approval tracks required participant (freelancer / supporter) or HR sign-off.
type Approval struct {
	Kind       string `json:"kind"`
	MemberID   string `json:"memberId,omitempty"`
	Status     string `json:"status"`
	Note       string `json:"note,omitempty"`
	AnsweredAt string `json:"answeredAt,omitempty"`
}

// Audit captures before/after task snapshots when a resolution plan is committed.
type Audit struct {
	Before   []task.Task `json:"before"`
	After    []task.Task `json:"after"`
	Warnings []string    `json:"warnings"`
	At       string      `json:"at"`
}

// Plan matches frontend parseResolutionPlan in lib/resolution/contract.ts.
type Plan struct {
	SchemaVersion int        `json:"schemaVersion"`
	ID            string     `json:"id"`
	Input         Input      `json:"input"`
	Revision      string     `json:"revision"`
	Status        string     `json:"status"`
	Approvals     []Approval `json:"approvals"`
	CreatedBy     string     `json:"createdBy"`
	CreatedAt     string     `json:"createdAt"`
	UpdatedAt     string     `json:"updatedAt"`
	CommitKey     string     `json:"commitKey,omitempty"`
	Audit         *Audit     `json:"audit,omitempty"`
}

// Impact summarizes a member's workload shift before and after applying the resolution plan.
type Impact struct {
	MemberID  string   `json:"memberId"`
	Before    float64  `json:"before"`
	After     float64  `json:"after"`
	Available *float64 `json:"available"`
}

// Preview matches frontend ResolutionPreview in lib/resolution/types.ts.
type Preview struct {
	Revision  string      `json:"revision"`
	Blockers  []string    `json:"blockers"`
	Warnings  []string    `json:"warnings"`
	Impacts   []Impact    `json:"impacts"`
	Changes   []task.Task `json:"changes"`
	Approvals []Approval  `json:"approvals"`
	Summary   string      `json:"summary"`
}

// NarrativeReason cites explicit evidence IDs for an AI/rules resolution narrative bullet.
type NarrativeReason struct {
	Text        string   `json:"text"`
	EvidenceIDs []string `json:"evidenceIds"`
}

// Narrative matches frontend parseResolutionNarrative in lib/resolution/contract.ts.
type Narrative struct {
	Status   string            `json:"status"`
	Source   string            `json:"source"`
	PlanID   string            `json:"planId"`
	Revision string            `json:"revision"`
	Summary  string            `json:"summary"`
	Reasons  []NarrativeReason `json:"reasons"`
}
