package db

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/leonp92/golem/internal/models"
	"gorm.io/gorm"
)

type User struct {
	ID           uint   `gorm:"primaryKey"`
	Username     string `gorm:"uniqueIndex;not null"`
	PasswordHash string `gorm:"not null"`
	Role         string `gorm:"not null;default:'developer'"`
}

type Session struct {
	ID        uint      `gorm:"primaryKey"`
	UserID    uint      `gorm:"not null;index"`
	TokenHash string    `gorm:"not null"`
	ExpiresAt time.Time `gorm:"not null"`
}

type Shem struct {
	ID            uint   `gorm:"primaryKey"`
	Name          string `gorm:"uniqueIndex;not null"`
	SupportsEpics bool   `gorm:"not null;default:false" json:"supports_epics"`
	APIKeyHash    string `gorm:"not null" json:"-"`
	Repos         string `gorm:"not null"`
	LastHeartbeat *time.Time
	Status        string `gorm:"not null;default:'offline'"`
	CurrentTicket *string
	Backend       string     `gorm:"not null;default:''" json:"backend"`
	Catalog       string     `gorm:"not null;default:'{}'" json:"catalog"`
	LimitedUntil  *time.Time `json:"limited_until,omitempty"`
	Limit         *ShemLimit `gorm:"-" json:"limit,omitempty"`
}

type ShemLimit struct {
	Kind    string    `json:"kind"`
	Backend string    `json:"backend"`
	Until   time.Time `json:"until"`
}

func (s Shem) UsageLimit() *time.Time {
	if s.LimitedUntil != nil && s.LimitedUntil.After(time.Now()) {
		return s.LimitedUntil
	}
	return nil
}

type Ticket struct {
	ID                       string     `gorm:"primaryKey" json:"id"`
	RepoRemote               string     `gorm:"not null;index;uniqueIndex:idx_repo_issue" json:"repo_remote"`
	Title                    string     `gorm:"not null;default:''" json:"title"`
	BaseBranch               string     `gorm:"not null;default:'main'" json:"base_branch"`
	Branch                   string     `gorm:"not null" json:"branch"`
	Description              string     `gorm:"not null" json:"description"`
	Phase                    string     `gorm:"not null;default:'unassigned'" json:"phase"`
	AssignedShem             *uint      `gorm:"index" json:"assigned_shem"`
	CreatedByUserID          *uint      `gorm:"index" json:"created_by_user_id"`
	CheckpointPhase          *string    `json:"checkpoint_phase"`
	CheckpointSHA            *string    `json:"checkpoint_sha"`
	RetryPhase               string     `gorm:"not null;default:''" json:"-"`
	AttentionEligible        bool       `gorm:"not null;default:false" json:"attention_eligible"`
	AttentionReason          string     `gorm:"not null;default:''" json:"attention_reason"`
	AttentionAttempts        int        `gorm:"not null;default:0" json:"attention_attempts"`
	AttentionFingerprint     string     `gorm:"not null;default:''" json:"-"`
	AttentionRepeats         int        `gorm:"not null;default:0" json:"-"`
	AttentionToken           string     `gorm:"not null;default:''" json:"-"`
	AttentionLeaseUntil      *time.Time `json:"-"`
	AttentionWaitUntil       *time.Time `json:"-"`
	AttentionWaitChecks      int        `gorm:"not null;default:0" json:"-"`
	AttentionWaitIncidents   int        `gorm:"not null;default:0" json:"-"`
	AttentionWaitDeadline    *time.Time `json:"-"`
	AttentionWaitFingerprint string     `gorm:"not null;default:''" json:"-"`
	AttentionWaitKind        string     `gorm:"not null;default:''" json:"-"`
	MigratedBackend          string     `gorm:"not null;default:''" json:"-"`
	Migrations               int        `gorm:"not null;default:0" json:"-"`
	IssueNumber              *int       `gorm:"uniqueIndex:idx_repo_issue" json:"issue_number"`
	IssueURL                 string     `json:"issue_url"`
	// Decision: provenance, not phase: no sequence of phase transitions can
	// flip it, so claimability is enforced at the claim predicate.
	IntakeApproved   bool   `gorm:"not null;default:false" json:"intake_approved"`
	ManualApproval   bool   `gorm:"not null;default:false" json:"manual_approval"`
	TesterRequired   bool   `gorm:"not null;default:false" json:"tester_required"`
	VerifyDisabled   bool   `gorm:"not null;default:false" json:"verify_disabled"`
	AskDecisions     bool   `gorm:"not null;default:false" json:"ask_decisions"`
	DecisionGuidance string `gorm:"not null;default:''" json:"decision_guidance"`
	ApprovedBodyHash string `gorm:"not null;default:''" json:"approved_body_hash"`
	// Decision: hash of the CURRENT Description (title and body composed);
	// every byte of untrusted issue text that reaches an agent prompt must be
	// covered by it.
	BodyHash   string `gorm:"not null;default:''" json:"body_hash"`
	LabelPhase string `gorm:"not null;default:''" json:"label_phase"`
	LabelSeq   uint   `gorm:"not null;default:0" json:"label_seq"`
	PRBody     string `gorm:"not null;default:''" json:"-"`
	PRNumber   *int   `json:"pr_number"`
	PRURL      string `json:"pr_url"`

	EpicID            *string   `gorm:"index;uniqueIndex:idx_ticket_epic_node" json:"epic_id,omitempty"`
	EpicNodeKey       string    `gorm:"not null;default:'';uniqueIndex:idx_ticket_epic_node" json:"epic_node_key,omitempty"`
	EpicPlanRevision  int       `gorm:"not null;default:0" json:"epic_plan_revision,omitempty"`
	EpicReady         bool      `gorm:"not null;default:false" json:"epic_ready,omitempty"`
	EpicIntegratedSHA string    `gorm:"not null;default:''" json:"epic_integrated_sha,omitempty"`
	PRFixAttempts     int       `gorm:"not null;default:0" json:"pr_fix_attempts"`
	PRLastState       string    `gorm:"not null;default:''" json:"pr_last_state"`
	PRDispatchedSHA   string    `gorm:"not null;default:''" json:"pr_dispatched_sha"`
	StoppedFromPhase  string    `gorm:"not null;default:''" json:"stopped_from_phase"`
	Models            string    `gorm:"not null;default:'{}'" json:"models"`
	ModelBackend      string    `gorm:"not null;default:'';index" json:"model_backend"`
	ReapedFromShem    *uint     `gorm:"index" json:"-"`
	ReapedFromPhase   string    `gorm:"not null;default:''" json:"-"`
	BranchPushed      bool      `gorm:"not null;default:false" json:"branch_pushed"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

func PhaseUpdates(phase string) map[string]any {
	updates := map[string]any{"phase": phase, "attention_eligible": false, "attention_token": "", "attention_lease_until": nil}
	if phase == "needs-attention" {
		updates["retry_phase"] = gorm.Expr("CASE WHEN phase = ? THEN retry_phase ELSE phase END", phase)
	} else {
		updates["retry_phase"] = ""
	}
	return updates
}

const queuedRetryWindow = 15 * time.Minute

func (t Ticket) DisplayPhase() string {
	if t.Phase != "needs-attention" {
		return t.Phase
	}
	now := time.Now()
	if t.AttentionToken != "" && t.AttentionLeaseUntil != nil && t.AttentionLeaseUntil.After(now) {
		return "diagnosing"
	}
	if t.AttentionWaitUntil != nil && t.AttentionWaitUntil.After(now) {
		return "recovering"
	}
	if t.AttentionEligible && !t.ManualApproval && (t.IssueNumber == nil || t.IntakeApproved) && time.Since(t.UpdatedAt) < queuedRetryWindow {
		return "recovering"
	}
	return t.Phase
}

func (t Ticket) WaitIncidentOpen() bool {
	return t.AttentionWaitFingerprint != "" && t.AttentionWaitDeadline != nil &&
		t.AttentionWaitDeadline.After(time.Now()) && t.AttentionWaitFingerprint == t.AttentionFingerprint
}

func (s Shem) RepoList() []string {
	var repos []string
	json.Unmarshal([]byte(s.Repos), &repos) //nolint:errcheck
	return repos
}

func (s Shem) ModelCatalog() models.Catalog {
	var c models.Catalog
	json.Unmarshal([]byte(s.Catalog), &c) //nolint:errcheck
	return c
}

func (t Ticket) ModelSelections() models.Selections {
	sel := models.Selections{}
	json.Unmarshal([]byte(t.Models), &sel) //nolint:errcheck
	if sel == nil {
		return models.Selections{}
	}
	return sel
}

func (t *Ticket) SetModelSelections(s models.Selections) {
	data, err := json.Marshal(s)
	if err != nil {
		return
	}
	t.Models = string(data)
}

func (t *Ticket) BeforeCreate(tx *gorm.DB) error {
	if t.ID == "" {
		t.ID = uuid.New().String()
	}
	return nil
}

func (t *Ticket) BeforeUpdate(tx *gorm.DB) error {
	if tx.Statement.Changed("Phase") && !tx.Statement.Changed("ReapedFromShem") {
		tx.Statement.SetColumn("ReapedFromShem", nil)
		tx.Statement.SetColumn("ReapedFromPhase", "")
	}
	return nil
}

func CreatorNames(gdb *gorm.DB, tickets []Ticket) map[uint]string {
	idSet := make(map[uint]struct{})
	for _, t := range tickets {
		if t.CreatedByUserID != nil {
			idSet[*t.CreatedByUserID] = struct{}{}
		}
	}
	if len(idSet) == 0 {
		return map[uint]string{}
	}
	ids := make([]uint, 0, len(idSet))
	for id := range idSet {
		ids = append(ids, id)
	}
	var users []User
	gdb.Where("id IN ?", ids).Find(&users)
	names := make(map[uint]string, len(users))
	for _, u := range users {
		names[u.ID] = u.Username
	}
	return names
}

type LogEntry struct {
	ID          uint      `gorm:"primaryKey" json:"id"`
	TicketID    string    `gorm:"not null;index;uniqueIndex:idx_ticket_seq" json:"ticket_id"`
	SequenceNum uint      `gorm:"not null;uniqueIndex:idx_ticket_seq" json:"sequence_num"`
	EntryType   string    `gorm:"not null" json:"entry_type"`
	FromRole    string    `json:"from_role"`
	ToRole      string    `json:"to_role"`
	Message     string    `gorm:"not null" json:"message"`
	Model       string    `json:"model"`
	Backend     string    `json:"backend"`
	CreatedAt   time.Time `json:"created_at"`
}

type HumanInput struct {
	ID         uint       `gorm:"primaryKey" json:"id"`
	TicketID   string     `gorm:"not null;index" json:"ticket_id"`
	Kind       string     `gorm:"not null" json:"kind"`
	Prompt     string     `gorm:"not null" json:"prompt"`
	Response   *string    `json:"response"`
	CreatedAt  time.Time  `json:"created_at"`
	ResolvedAt *time.Time `json:"resolved_at"`
}

type GitHubRepo struct {
	ID             uint       `gorm:"primaryKey" json:"id"`
	RepoRemote     string     `gorm:"uniqueIndex;not null" json:"repo_remote"`
	Owner          string     `gorm:"not null" json:"owner"`
	Name           string     `gorm:"not null" json:"name"`
	Enabled        bool       `gorm:"not null;default:false" json:"enabled"`
	Label          string     `gorm:"not null;default:'golem'" json:"label"`
	LastIssueSync  *time.Time `json:"last_issue_sync"`
	LastPolledAt   *time.Time `json:"last_polled_at"`
	LastManualSync *time.Time `json:"last_manual_sync"`
	ETag           string     `gorm:"column:etag" json:"-"`
	LastError      string     `json:"last_error"`

	GraphBuildStartedAt  *time.Time `json:"graph_build_started_at"`
	GraphBuildFinishedAt *time.Time `json:"graph_build_finished_at"`
	GraphBuildError      string     `json:"graph_build_error"`
}

func (r GitHubRepo) GraphBuildStale(now time.Time) bool {
	if r.GraphBuildStartedAt == nil {
		return false
	}
	if r.graphBuildFinished() {
		return false
	}
	return now.Sub(*r.GraphBuildStartedAt) > GraphBuildTimeout
}

func (r GitHubRepo) GraphBuildRunning(now time.Time) bool {
	if r.GraphBuildStartedAt == nil {
		return false
	}
	if r.graphBuildFinished() {
		return false
	}
	return !r.GraphBuildStale(now)
}

func (r GitHubRepo) graphBuildFinished() bool {
	return r.GraphBuildFinishedAt != nil && !r.GraphBuildFinishedAt.Before(*r.GraphBuildStartedAt)
}

const GraphBuildTimeout = 45 * time.Minute

type GitHubOutbox struct {
	ID             uint       `gorm:"primaryKey" json:"id"`
	TicketID       string     `gorm:"not null;index" json:"ticket_id"`
	EpicID         string     `gorm:"not null;default:'';index" json:"epic_id"`
	Kind           string     `gorm:"not null" json:"kind"`
	Payload        string     `gorm:"not null" json:"payload"`
	IdempotencyKey string     `gorm:"uniqueIndex;not null" json:"idempotency_key"`
	Attempts       int        `gorm:"not null;default:0" json:"attempts"`
	NextAttempt    time.Time  `gorm:"index" json:"next_attempt"`
	LastError      string     `json:"last_error"`
	DoneAt         *time.Time `json:"done_at"`
}

type Epic struct {
	ID                     string     `gorm:"primaryKey" json:"id"`
	RepoRemote             string     `gorm:"not null;index" json:"repo_remote"`
	Title                  string     `gorm:"not null" json:"title"`
	SpecMarkdown           string     `gorm:"not null" json:"spec_markdown"`
	SpecHash               string     `gorm:"not null" json:"spec_hash"`
	BaseBranch             string     `gorm:"not null;default:'main'" json:"base_branch"`
	BaseSHA                string     `gorm:"not null;default:''" json:"base_sha"`
	BranchStrategy         string     `gorm:"not null;default:'epic-branch'" json:"branch_strategy"`
	IntegrationRef         string     `gorm:"not null;default:''" json:"integration_ref"`
	DeliveryTarget         string     `gorm:"not null;default:'feature-branch'" json:"delivery_target"`
	AutoMergeChildren      bool       `gorm:"not null;default:false" json:"auto_merge_children"`
	TesterRequired         bool       `gorm:"not null;default:false" json:"tester_required"`
	FinalSHA               string     `gorm:"not null;default:''" json:"final_sha"`
	FinalPRNumber          *int       `json:"final_pr_number"`
	FinalPRURL             string     `gorm:"not null;default:''" json:"final_pr_url"`
	AutoApprovePhases      bool       `gorm:"not null;default:false" json:"auto_approve_phases"`
	AskDecisions           bool       `gorm:"not null;default:false" json:"ask_decisions"`
	DecisionGuidance       string     `gorm:"not null;default:''" json:"decision_guidance"`
	AutoStartGeneratedPlan bool       `gorm:"not null;default:false" json:"auto_start_generated_plan"`
	State                  string     `gorm:"not null;default:'draft'" json:"state"`
	CurrentRevision        int        `gorm:"not null;default:0" json:"current_revision"`
	ApprovedRevision       int        `gorm:"not null;default:0" json:"approved_revision"`
	ApprovedPlanHash       string     `gorm:"not null;default:''" json:"approved_plan_hash"`
	CancelReason           string     `gorm:"not null;default:''" json:"cancel_reason,omitempty"`
	CancelledBy            string     `gorm:"not null;default:''" json:"cancelled_by,omitempty"`
	CancelledAt            *time.Time `json:"cancelled_at,omitempty"`
	CreatedByUserID        *uint      `gorm:"index" json:"created_by_user_id"`
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

type EpicPlanRevision struct {
	ID         uint       `gorm:"primaryKey" json:"id"`
	EpicID     string     `gorm:"not null;index;uniqueIndex:idx_epic_revision" json:"epic_id"`
	Revision   int        `gorm:"not null;uniqueIndex:idx_epic_revision" json:"revision"`
	SpecHash   string     `gorm:"not null" json:"spec_hash"`
	RepoSHA    string     `gorm:"not null;default:''" json:"repo_sha"`
	PlanJSON   string     `gorm:"not null" json:"plan_json"`
	PlanHash   string     `gorm:"not null" json:"plan_hash"`
	ApprovedBy string     `gorm:"not null;default:''" json:"approved_by"`
	ApprovedAt *time.Time `json:"approved_at"`
	CreatedAt  time.Time
}

// Decision: per-run integration lease: at most one child merges into the
// run's target ref at a time; a crashed holder stops blocking when ExpiresAt
// passes.
type EpicIntegrationSlot struct {
	LeaseID   string    `gorm:"not null;default:''" json:"lease_id"`
	EpicID    string    `gorm:"primaryKey" json:"epic_id"`
	NodeKey   string    `gorm:"not null" json:"node_key"`
	HeadSHA   string    `gorm:"not null" json:"head_sha"`
	ShemID    uint      `gorm:"not null" json:"shem_id"`
	ExpiresAt time.Time `gorm:"not null" json:"expires_at"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

type TesterVerdict struct {
	ID          uint   `gorm:"primaryKey" json:"id"`
	EpicID      string `gorm:"not null;index" json:"epic_id"`
	EpicNodeKey string `gorm:"not null;default:'';index" json:"epic_node_key"`
	TicketID    string `gorm:"not null;default:'';index" json:"ticket_id"`
	HeadSHA     string `gorm:"not null" json:"head_sha"`
	BaseSHA     string `gorm:"not null;default:''" json:"base_sha"`
	Verdict     string `gorm:"not null" json:"verdict"`
	Scenarios   string `gorm:"not null;default:''" json:"scenarios"`
	Evidence    string `gorm:"not null;default:''" json:"evidence"`
	Backend     string `gorm:"not null;default:''" json:"backend"`
	CreatedAt   time.Time
}

type EpicPlanJob struct {
	ID        string     `gorm:"primaryKey" json:"id"`
	EpicID    string     `gorm:"not null;index" json:"epic_id"`
	Status    string     `gorm:"not null;default:'queued'" json:"status"`
	ShemID    *uint      `json:"shem_id"`
	ClaimedAt *time.Time `json:"claimed_at"`
	DraftJSON string     `gorm:"not null;default:''" json:"draft_json"`
	Err       string     `gorm:"column:error;not null;default:''" json:"error"`
	LogTail   string     `gorm:"not null;default:''" json:"log_tail"`
	Attempt   int        `gorm:"not null;default:0" json:"attempt"`
	CreatedAt time.Time
	UpdatedAt time.Time
}
