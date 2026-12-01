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
	// Decision: least privilege by default; an unrecognised value has no
	// permissions.
	Role string `gorm:"not null;default:'developer'"`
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
	// Decision: json:"-" — GET /api/shems serializes this struct straight to the
	// dashboard, and there is no reason to ship credential material to a
	// browser. It is a bcrypt hash of 32 random bytes, so exposure was not
	// exploitable, but it is still the secret's only stored form.
	APIKeyHash    string `gorm:"not null" json:"-"`
	Repos         string `gorm:"not null"`
	LastHeartbeat *time.Time
	Status        string `gorm:"not null;default:'offline'"`
	CurrentTicket *string
	Backend       string `gorm:"not null;default:''" json:"backend"`
	Catalog       string `gorm:"not null;default:'{}'" json:"catalog"`
	// Decision: the shem's own, not its backend's: nothing identifies which
	// account a shem signs in with, so a sibling on the same backend is not
	// assumed to share the limit.
	LimitedUntil *time.Time `json:"limited_until,omitempty"`
	// Decision: Limit is LimitedUntil as a typed status, computed per request so an
	// expired limit disappears with the clock. Not stored.
	Limit *ShemLimit `gorm:"-" json:"limit,omitempty"`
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
	ID              string  `gorm:"primaryKey" json:"id"`
	RepoRemote      string  `gorm:"not null;index;uniqueIndex:idx_repo_issue" json:"repo_remote"`
	Title           string  `gorm:"not null;default:''" json:"title"`
	BaseBranch      string  `gorm:"not null;default:'main'" json:"base_branch"`
	Branch          string  `gorm:"not null" json:"branch"`
	Description     string  `gorm:"not null" json:"description"`
	Phase           string  `gorm:"not null;default:'unassigned'" json:"phase"`
	AssignedShem    *uint   `gorm:"index" json:"assigned_shem"`
	CreatedByUserID *uint   `gorm:"index" json:"created_by_user_id"`
	CheckpointPhase *string `json:"checkpoint_phase"`
	CheckpointSHA   *string `json:"checkpoint_sha"`
	RetryPhase      string  `gorm:"not null;default:''" json:"-"`
	// Decision: Recovery is opt-in by the failure source, not by the badge. Old rows,
	// human parks and exhausted PR/epic retries remain human-owned.
	AttentionEligible    bool       `gorm:"not null;default:false" json:"attention_eligible"`
	AttentionReason      string     `gorm:"not null;default:''" json:"attention_reason"`
	AttentionAttempts    int        `gorm:"not null;default:0" json:"attention_attempts"`
	AttentionFingerprint string     `gorm:"not null;default:''" json:"-"`
	AttentionRepeats     int        `gorm:"not null;default:0" json:"-"`
	AttentionToken       string     `gorm:"not null;default:''" json:"-"`
	AttentionLeaseUntil  *time.Time `json:"-"`
	// Decision: a transient fault parks the ticket in a wait instead of the
	// human queue: WaitUntil hides it until the next check, WaitFingerprint
	// binds the incident to one normalized failure, WaitChecks and
	// WaitDeadline bound it (transient: 5 checks within 30 minutes; usage
	// limit: until the reset). Waits do not spend AttentionAttempts.
	AttentionWaitUntil  *time.Time `json:"-"`
	AttentionWaitChecks int        `gorm:"not null;default:0" json:"-"`
	// Decision: AttentionWaitIncidents counts the transient wait incidents of the ticket, so a failure whose
	// text never repeats exactly (a request id in the message) cannot restart the wait forever.
	AttentionWaitIncidents   int        `gorm:"not null;default:0" json:"-"`
	AttentionWaitDeadline    *time.Time `json:"-"`
	AttentionWaitFingerprint string     `gorm:"not null;default:''" json:"-"`
	// Decision: AttentionWaitKind is "transient" or "usage_limit"; a usage_limit wait's
	// end is also when its backend is usable again.
	AttentionWaitKind string `gorm:"not null;default:''" json:"-"`
	// Decision: MigratedBackend is the backend of the shem that moved this ticket off
	// itself during a usage limit; only a shem of that backend may claim it,
	// so a migration never changes provider. Migrations bounds automatic
	// moves to one until a human retry or requeue.
	MigratedBackend string `gorm:"not null;default:''" json:"-"`
	Migrations      int    `gorm:"not null;default:0" json:"-"`
	IssueNumber     *int   `gorm:"uniqueIndex:idx_repo_issue" json:"issue_number"`
	IssueURL        string `json:"issue_url"`
	// Decision: provenance, not phase: no sequence of phase transitions can
	// flip it, so claimability is enforced at the claim predicate however
	// many phase writers exist; web-form tickets (nil IssueNumber) are
	// unaffected by construction. actionStart is the ONLY writer.
	IntakeApproved bool `gorm:"not null;default:false" json:"intake_approved"`
	ManualApproval bool `gorm:"not null;default:false" json:"manual_approval"`
	// Decision: the ticket-level primitive: any ticket can ask for it and an
	// epic run composes it by setting the flag on every child at
	// materialization; default false keeps pre-existing tickets on their old
	// path.
	TesterRequired bool `gorm:"not null;default:false" json:"tester_required"`
	// Decision: VerifyDisabled opts the ticket out of the worker's self-verification
	// (`golem ticket verify` before the review gate). Verification is the
	// default for every ticket; a pre-existing ticket migrates forward
	// with it on.
	VerifyDisabled bool `gorm:"not null;default:false" json:"verify_disabled"`
	// Decision: AskDecisions sends open product and design questions to a human. Off
	// (the default, so every pre-existing ticket too), agents decide them
	// from DecisionGuidance, record each as a DECISION entry and carry on.
	// Empty DecisionGuidance means the built-in default.
	AskDecisions     bool   `gorm:"not null;default:false" json:"ask_decisions"`
	DecisionGuidance string `gorm:"not null;default:''" json:"decision_guidance"`
	// Decision: hash of Description at the moment actionStart set
	// IntakeApproved, binding approval to the exact text a human reviewed:
	// ghsync overwrites Description from the live issue on every poll, so
	// otherwise an edit after approval would reach a shem under an approval
	// never given for it. ghsync.applyIssue re-gates when it no longer
	// matches an unclaimed ticket's incoming text.
	ApprovedBodyHash string `gorm:"not null;default:''" json:"approved_body_hash"`
	// Decision: hash of the CURRENT Description (title and body composed,
	// github.Issue.TicketDescription), written everywhere Description is
	// written; see ghsync.HashDescription. The claim predicates require a
	// non-empty ApprovedBodyHash equal to BodyHash: a ticket claimed while
	// approved keeps IntakeApproved and a stale ApprovedBodyHash when the
	// issue is edited, while BodyHash keeps tracking the live issue, so it is
	// unclaimable again whichever path returns it to the pool, without
	// guarding each path. The non-empty half exists because a pre-body_hash
	// database migrates to two empty strings, which compare equal.
	BodyHash string `gorm:"not null;default:''" json:"body_hash"`
	// Decision: the last golem:<phase> label write queued, the only writers
	// of the transition ordinal in ghsync.LabelKey: LabelSeq advances when a
	// transition queues a label for a different phase, while re-sending the
	// same transition recomputes the same key and is de-duplicated. Without
	// the ordinal the key was per (ticket, phase), suppressing the second lap
	// of a cycle such as implement -> ready-for-review -> implement. Written
	// only by enqueueGitHubPhase, in the same transaction.
	LabelPhase string `gorm:"not null;default:''" json:"label_phase"`
	LabelSeq   uint   `gorm:"not null;default:0" json:"label_seq"`
	// Decision: PRBody is the pull request description the shem generated from the
	// branch's own diff, sent with the branch-pushed report. Empty when
	// generation failed or was not attempted, in which case
	// enqueuePRIfReady falls back to the minimal body — a missing
	// description is an inconvenience, a missing pull request is lost work.
	PRBody   string `gorm:"not null;default:''" json:"-"`
	PRNumber *int   `json:"pr_number"`
	PRURL    string `json:"pr_url"`

	EpicID           *string `gorm:"index;uniqueIndex:idx_ticket_epic_node" json:"epic_id,omitempty"`
	EpicNodeKey      string  `gorm:"not null;default:'';uniqueIndex:idx_ticket_epic_node" json:"epic_node_key,omitempty"`
	EpicPlanRevision int     `gorm:"not null;default:0" json:"epic_plan_revision,omitempty"`
	EpicReady        bool    `gorm:"not null;default:false" json:"epic_ready,omitempty"`
	// Decision: EpicIntegratedSHA is the integration receipt: the merge commit that
	// landed this node on the run's target ref. It, not Phase, unblocks
	// successors.
	EpicIntegratedSHA string `gorm:"not null;default:''" json:"epic_integrated_sha,omitempty"`
	// Decision: compared against github.MaxPRFixAttempts; stops an unfixable
	// failure from looping forever. Not reset when the pull request goes
	// green: the budget is per ticket, since a ticket that needed three
	// attempts and broke again is not converging. A requeue clears it: a
	// human restarting the work.
	PRFixAttempts int `gorm:"not null;default:0" json:"pr_fix_attempts"`
	// Decision: a fingerprint so the monitor writes to the activity log only
	// when something CHANGES: it runs every couple of minutes while the pull
	// request is open, so per-pass writes would bury the entries that matter.
	PRLastState string `gorm:"not null;default:''" json:"pr_last_state"`
	// Decision: PRDispatchedSHA is the head commit the last automatic fix was
	// dispatched for. A failure reported against a commit already acted on
	// is the SAME failure — CI has not re-run yet — and dispatching again
	// spends an attempt on work already in flight.
	PRDispatchedSHA string `gorm:"not null;default:''" json:"pr_dispatched_sha"`
	// Decision: StoppedFromPhase is the phase a human interrupted, remembered so that
	// starting the ticket again puts it back where it was rather than
	// somewhere a rule had to guess.
	StoppedFromPhase string `gorm:"not null;default:''" json:"stopped_from_phase"`
	Models           string `gorm:"not null;default:'{}'" json:"models"`
	// Decision: ModelBackend is the backend its model ids were validated against;
	// empty means any backend.
	ModelBackend string `gorm:"not null;default:'';index" json:"model_backend"`
	// Decision: a missed heartbeat does not mean the shem is dead (a stalled
	// database delays heartbeats too); a shem still running the ticket uses
	// these to take it back (api reclaim) instead of finishing into ticket
	// not owned and redoing the phase. Cleared by any other phase change (see
	// BeforeUpdate).
	ReapedFromShem  *uint     `gorm:"index" json:"-"`
	ReapedFromPhase string    `gorm:"not null;default:''" json:"-"`
	BranchPushed    bool      `gorm:"not null;default:false" json:"branch_pushed"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// Decision: PhaseUpdates builds the common fields for an orchestrator phase transition.
// A needs-attention transition remembers the previous active phase atomically;
// every other transition clears the retry hint so stale phases cannot leak
// into a later run.
func PhaseUpdates(phase string) map[string]any {
	updates := map[string]any{"phase": phase, "attention_eligible": false, "attention_token": "", "attention_lease_until": nil}
	if phase == "needs-attention" {
		updates["retry_phase"] = gorm.Expr("CASE WHEN phase = ? THEN retry_phase ELSE phase END", phase)
	} else {
		updates["retry_phase"] = ""
	}
	return updates
}

// Decision: queuedRetryWindow bounds how long an unclaimed eligible retry reads as
// recovering: it covers the 10 s poll, the 10 min lease and the 15 min max
// wait backoff. A retry nobody picks up (offline shem, auto_retry off, held
// backend) reverts to needs-attention after it.
const queuedRetryWindow = 15 * time.Minute

// Decision: DisplayPhase is the phase shown to people and scripts. The stored phase
// stays needs-attention for the whole recovery (every claim, resume and epic
// guard keys on it); this only labels what the badge means:
//
//	diagnosing  a shem holds the recovery lease: the diagnoser is running
//	recovering  an automatic retry is queued (eligible) or a supervisor wait
//	            has not elapsed yet
//	needs-attention  only a human (or the lead) can act: exhausted, repeated
//	            failure, manual approval, legacy or human-parked rows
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

// Decision: ends a ticket's reaped record on any phase change that does not
// set it: the record says released-from-shem-N and untouched in the pool,
// which is what makes reclaiming safe; once the phase moves (issue re-gate,
// human stop, close) a later re-approval or resume must not hand it back to a
// run working from old text. It lives here, on every phase write, because
// per-call-site clearing missed two.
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

	// Decision: graph build state is recorded, not streamed: a build over a
	// large repository takes minutes and there is no ticket to stream into.
	// No state column: building is started-and-not-finished, built is
	// finished with no error, failed is finished with one, all derived so no
	// enum can disagree with the timestamps.
	GraphBuildStartedAt  *time.Time `json:"graph_build_started_at"`
	GraphBuildFinishedAt *time.Time `json:"graph_build_finished_at"`
	GraphBuildError      string     `json:"graph_build_error"`
}

// Decision: without a staleness bound a crashed build leaves the row building
// forever and the button disabled; the UI offers the button again past this
// point.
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

// Decision: uses >=, not >, so a build finishing in the same clock tick it
// started counts as finished, matching the SQL claim predicate.
func (r GitHubRepo) graphBuildFinished() bool {
	return r.GraphBuildFinishedAt != nil && !r.GraphBuildFinishedAt.Before(*r.GraphBuildStartedAt)
}

// Decision: generous: a first build over a thousand modules involves an agent
// call per batch, and calling a slow build dead is worse than waiting.
const GraphBuildTimeout = 45 * time.Minute

// Decision: rows are inserted in the ticket change's own transaction and
// drained by the ghsync worker. IdempotencyKey is deterministic from the
// event; its unique index makes re-enqueuing after a crash safe: the
// duplicate insert fails and the caller treats that specific failure as
// success.
type GitHubOutbox struct {
	ID uint `gorm:"primaryKey" json:"id"`
	// Decision: TicketID scopes a ticket write; EpicID scopes a run-level write (the
	// final pull request). Exactly one of the two is set.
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
	ID             string `gorm:"primaryKey" json:"id"`
	RepoRemote     string `gorm:"not null;index" json:"repo_remote"`
	Title          string `gorm:"not null" json:"title"`
	SpecMarkdown   string `gorm:"not null" json:"spec_markdown"`
	SpecHash       string `gorm:"not null" json:"spec_hash"`
	BaseBranch     string `gorm:"not null;default:'main'" json:"base_branch"`
	BaseSHA        string `gorm:"not null;default:''" json:"base_sha"`
	BranchStrategy string `gorm:"not null;default:'epic-branch'" json:"branch_strategy"`
	IntegrationRef string `gorm:"not null;default:''" json:"integration_ref"`
	// Decision: DeliveryTarget records the requested output. Epic-branch runs require
	// a manual final merge; trunk-flags already integrates into base.
	DeliveryTarget string `gorm:"not null;default:'feature-branch'" json:"delivery_target"`
	// Decision: Auto-merging children forces TesterRequired on (set at create).
	AutoMergeChildren bool   `gorm:"not null;default:false" json:"auto_merge_children"`
	TesterRequired    bool   `gorm:"not null;default:false" json:"tester_required"`
	FinalSHA          string `gorm:"not null;default:''" json:"final_sha"`
	FinalPRNumber     *int   `json:"final_pr_number"`
	FinalPRURL        string `gorm:"not null;default:''" json:"final_pr_url"`
	AutoApprovePhases bool   `gorm:"not null;default:false" json:"auto_approve_phases"`
	AskDecisions      bool   `gorm:"not null;default:false" json:"ask_decisions"`
	DecisionGuidance  string `gorm:"not null;default:''" json:"decision_guidance"`
	// Decision: AutoStartGeneratedPlan is opt-in: a successfully generated and
	// validated plan draft is saved as a revision, approved and started
	// without human clicks. Approval is recorded under the automation's
	// name, not a human's. Off by default: the plan approval gate otherwise
	// stays manual and hash-bound.
	AutoStartGeneratedPlan bool   `gorm:"not null;default:false" json:"auto_start_generated_plan"`
	State                  string `gorm:"not null;default:'draft'" json:"state"`
	// Decision: ApprovedRevision/ApprovedPlanHash bind approval to exact content; a
	// new revision clears both.
	CurrentRevision  int        `gorm:"not null;default:0" json:"current_revision"`
	ApprovedRevision int        `gorm:"not null;default:0" json:"approved_revision"`
	ApprovedPlanHash string     `gorm:"not null;default:''" json:"approved_plan_hash"`
	CancelReason     string     `gorm:"not null;default:''" json:"cancel_reason,omitempty"`
	CancelledBy      string     `gorm:"not null;default:''" json:"cancelled_by,omitempty"`
	CancelledAt      *time.Time `json:"cancelled_at,omitempty"`
	CreatedByUserID  *uint      `gorm:"index" json:"created_by_user_id"`
	CreatedAt        time.Time
	UpdatedAt        time.Time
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

// Decision: EpicIntegrationSlot is the per-run integration lease: at most one child
// merges into the run's target ref at a time, so two children finishing
// together cannot interleave their merges. The row is the slot — its
// primary key IS the epic — and a holder that crashes stops blocking the
// lane when ExpiresAt passes; the next gate check takes the slot over.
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

// Decision: TesterVerdict is the tester's append-only verdict for one merge
// candidate head. Only a pass for the candidate's current head authorizes
// an auto-merge. EpicNodeKey is empty for the final PR.
type TesterVerdict struct {
	ID uint `gorm:"primaryKey" json:"id"`
	// Decision: EpicID and EpicNodeKey name the merge candidate for an epic child.
	// TicketID names it for a standalone ticket: the verdict table serves
	// both, because the tester is a ticket-level stage that epics compose,
	// not an epic-only mechanism. Exactly one of the two is set; a row with
	// neither is rejected at the write endpoints.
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

// Decision: the draft is not a plan revision: it becomes one only when a
// human saves it through the ordinary revision flow (unless
// AutoStartGeneratedPlan), so approval binds to content a human saw.
type EpicPlanJob struct {
	ID     string `gorm:"primaryKey" json:"id"`
	EpicID string `gorm:"not null;index" json:"epic_id"`
	// Decision: Status: queued -> running -> done | failed. An active job (queued or
	// running) blocks a new one for the same epic — enforced by a partial
	// unique index created in Open.
	Status    string     `gorm:"not null;default:'queued'" json:"status"`
	ShemID    *uint      `json:"shem_id"`
	ClaimedAt *time.Time `json:"claimed_at"`
	DraftJSON string     `gorm:"not null;default:''" json:"draft_json"`
	Err       string     `gorm:"column:error;not null;default:''" json:"error"`
	LogTail   string     `gorm:"not null;default:''" json:"log_tail"`
	// Decision: Attempt counts agent sessions run for this job (first try plus at
	// most one repair), so a reclaimed job does not restart the repair
	// loop forever.
	Attempt   int `gorm:"not null;default:0" json:"attempt"`
	CreatedAt time.Time
	UpdatedAt time.Time
}
