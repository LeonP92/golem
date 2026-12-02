package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/leonp92/golem/internal/orchestrator/db"
)

// The dashboard summary reads only what the orchestrator already stores: ticket
// phases, log entries, human inputs, shem heartbeats and epic state.

// stepperRoles are the roles golem runs per ticket, in order. "qa" is
// inserted after "reviewer" only for a ticket whose log has QA entries.
var stepperRoles = []string{"developer", "convention-enforcer", "spec-adherence", "gate", "reviewer", "tester", "ready"}

// quietAfter is how long an implementing ticket may log nothing before the
// page calls it quiet.
const quietAfter = 6 * time.Hour

// recentActivity is how many log entries the activity stream shows.
const recentActivity = 12

// logEntryScan bounds the log entries read for the whole page.
const logEntryScan = 600

// scanMessageChars is how much of each scanned message the page reads.
const scanMessageChars = 400

// hoverMessageChars is how much of an activity message the hover text shows.
const hoverMessageChars = 2000

type stepperStep struct {
	Role    string
	Current bool
	Done    bool
}

type liveAgent struct {
	Ticket   db.Ticket
	Shem     string
	Backend  string
	Steps    []stepperStep
	LastLine string
	Quiet    string // "" or e.g. "9h"
	// StepLabel and StepFor say how long the ticket has been in its current
	// step ("in step 12m") or, once it waits on a person, how long it has
	// waited ("waiting 3h 5m"). RunningFor counts from the oldest scanned log
	// entry. All three come from the log: golem stores no phase timestamp.
	StepLabel, StepFor, RunningFor string
}

type attentionCard struct {
	Kind   string // blocker | question | approval | review
	Ticket db.Ticket
	Text   string
	When   string
}

type activityRow struct {
	When     string
	Type     string
	Role     string
	TicketID string
	Ticket   db.Ticket
	Message  string
	Full     string
}

type epicRow struct {
	Epic     db.Epic
	Children int64
	Closed   int64
}

type commandCenter struct {
	Cards       []attentionCard
	Agents      []liveAgent
	Activity    []activityRow
	Columns     []pipelineColumn
	Shems       []ShemRow
	ShemsOnline int
	Epics       []epicRow
	Recovering  int
	Quiet       []string
}

type pipelineColumn struct {
	Phase   string
	Tickets []db.Ticket
}

// pipelinePhases are the real ticket phases, in lifecycle order. Needs
// attention and recovering are separate columns because only one of them
// waits on a person.
var pipelinePhases = []string{"pending-approval", "implement", "review", "ready-for-review", "needs-attention", "recovering"}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func clock(t time.Time) string { return t.Local().Format("15:04") }

// currentStep maps a ticket to its stepper position: the role that last
// logged, or the phase when no role has logged yet. -1 means no step applies.
func currentStep(phase, lastRole string, steps []string) int {
	if phase == "ready-for-review" {
		return len(steps) - 1
	}
	for i, r := range steps {
		if r == lastRole {
			return i
		}
	}
	if phase == "review" {
		return indexOf(steps, "reviewer")
	}
	return 0
}

func indexOf(xs []string, s string) int {
	for i, x := range xs {
		if x == s {
			return i
		}
	}
	return 0
}

func stepperFor(phase, lastRole string, hasQA bool) []stepperStep {
	roles := append([]string(nil), stepperRoles...)
	if hasQA {
		roles = append(roles[:5], append([]string{"qa"}, roles[5:]...)...)
	}
	cur := currentStep(phase, lastRole, roles)
	steps := make([]stepperStep, len(roles))
	for i, r := range roles {
		steps[i] = stepperStep{Role: r, Current: i == cur, Done: i < cur}
	}
	return steps
}

func (h *Handlers) commandCenter(active []db.Ticket, shemNames map[uint]string) commandCenter {
	var cc commandCenter
	ids := make([]string, len(active))
	for i, t := range active {
		ids[i] = t.ID
	}

	// One bounded scan serves the activity stream, the last line of each
	// ticket and the stepper position.
	var entries []db.LogEntry
	if len(ids) > 0 {
		// The page refreshes every 10s and shows at most a few hundred
		// characters of any message; whole agent outputs and QA evidence
		// stay in the database.
		h.DB.Select("id, ticket_id, entry_type, from_role, created_at, substr(message, 1, ?) AS message", scanMessageChars).
			Where("ticket_id IN ?", ids).Order("id desc").Limit(logEntryScan).Find(&entries)
	}
	byTicket := map[string][]db.LogEntry{}
	for _, e := range entries {
		byTicket[e.TicketID] = append(byTicket[e.TicketID], e)
	}
	ticketByID := make(map[string]db.Ticket, len(active))
	for _, t := range active {
		ticketByID[t.ID] = t
	}
	var shownIDs []uint
	for i, e := range entries {
		if i == recentActivity {
			break
		}
		shownIDs = append(shownIDs, e.ID)
		cc.Activity = append(cc.Activity, activityRow{When: clock(e.CreatedAt), Type: e.EntryType, Role: e.FromRole,
			TicketID: e.TicketID, Ticket: ticketByID[e.TicketID], Message: e.Message, Full: e.Message})
	}
	if len(shownIDs) > 0 {
		var longer []db.LogEntry
		h.DB.Select("id, substr(message, 1, ?) AS message", hoverMessageChars).Where("id IN ?", shownIDs).Find(&longer)
		fullByID := make(map[uint]string, len(longer))
		for _, e := range longer {
			fullByID[e.ID] = e.Message
		}
		for i := range cc.Activity {
			if full, ok := fullByID[shownIDs[i]]; ok {
				cc.Activity[i].Full = full
			}
		}
	}

	var inputs []db.HumanInput
	h.DB.Where("resolved_at IS NULL AND kind != 'feedback'").Order("created_at asc").Find(&inputs)
	inputByTicket := map[string]db.HumanInput{}
	for _, in := range inputs {
		if _, ok := inputByTicket[in.TicketID]; !ok {
			inputByTicket[in.TicketID] = in
		}
	}

	cols := map[string][]db.Ticket{}
	for _, t := range active {
		phase := t.DisplayPhase()
		if phase == "diagnosing" {
			phase = "recovering"
		}
		cols[phase] = append(cols[phase], t)
		if phase == "recovering" {
			cc.Recovering++
		}
		own := byTicket[t.ID]
		var last *db.LogEntry
		if len(own) > 0 {
			last = &own[0]
		}

		if in, ok := inputByTicket[t.ID]; ok {
			kind := "question"
			if in.Kind == "approval" {
				kind = "approval"
			}
			cc.Cards = append(cc.Cards, attentionCard{Kind: kind, Ticket: t, Text: in.Prompt,
				When: clock(in.CreatedAt)})
		} else if phase == "needs-attention" {
			text := "Needs a person to act."
			when := clock(t.UpdatedAt)
			for _, e := range own {
				if e.EntryType == "BLOCKER" {
					text, when = e.Message, clock(e.CreatedAt)
					break
				}
			}
			cc.Cards = append(cc.Cards, attentionCard{Kind: "blocker", Ticket: t, Text: text, When: when})
		} else if phase == "ready-for-review" {
			cc.Cards = append(cc.Cards, attentionCard{Kind: "review", Ticket: t,
				Text: "Ready for review. Merging happens outside golem.", When: clock(t.UpdatedAt)})
		}

		switch phase {
		case "brainstorm", "plan", "implement", "review", "revising", "claimed", "pending-approval", "ready-for-review", "needs-attention":
			if t.AssignedShem == nil && phase != "ready-for-review" && phase != "needs-attention" {
				continue
			}
			a := liveAgent{Ticket: t}
			if t.AssignedShem != nil {
				a.Shem = shemNames[*t.AssignedShem]
			}
			lastRole, hasQA := "", false
			for _, e := range own {
				if e.FromRole == "qa" {
					hasQA = true
				}
				if lastRole == "" && indexOfRole(e.FromRole) {
					lastRole = e.FromRole
				}
			}
			a.Steps = stepperFor(phase, lastRole, hasQA)
			a.StepLabel, a.StepFor, a.RunningFor = stepTiming(own, lastRole, phase, time.Now())
			if last != nil {
				a.LastLine = fmt.Sprintf("%s %s: %s %s", clock(last.CreatedAt), last.FromRole, last.EntryType, firstLine(last.Message))
				if phase == "implement" && time.Since(last.CreatedAt) > quietAfter {
					a.Quiet = fmt.Sprintf("%dh", int(time.Since(last.CreatedAt).Hours()))
					cc.Quiet = append(cc.Quiet, shortID(t.ID))
				}
			}
			cc.Agents = append(cc.Agents, a)
		}
	}
	for _, p := range pipelinePhases {
		cc.Columns = append(cc.Columns, pipelineColumn{Phase: p, Tickets: cols[p]})
	}
	cc.Shems, cc.ShemsOnline = h.shemRows(active)
	cc.Epics = h.liveEpics()
	return cc
}

// StepNum is the 1-based position of the current step, or 0 when none is current.
func (a liveAgent) StepNum() int {
	for i, s := range a.Steps {
		if s.Current {
			return i + 1
		}
	}
	return 0
}

func (h *Handlers) shemRows(active []db.Ticket) ([]ShemRow, int) {
	var shems []db.Shem
	h.DB.Order("name asc").Find(&shems)
	byShem := map[uint][]db.Ticket{}
	for _, t := range active {
		if t.AssignedShem != nil {
			byShem[*t.AssignedShem] = append(byShem[*t.AssignedShem], t)
		}
	}
	rows, online := make([]ShemRow, len(shems)), 0
	for i, s := range shems {
		rows[i] = ShemRow{Shem: s, ActiveTickets: byShem[s.ID]}
		if s.LastHeartbeat != nil {
			rows[i].Heartbeat = humanAge(*s.LastHeartbeat)
		}
		if s.Status == "online" {
			online++
		}
	}
	return rows, online
}

// liveEpics lists the epics still in flight with how many children are closed.
func (h *Handlers) liveEpics() []epicRow {
	var epics []db.Epic
	h.DB.Where("state NOT IN ('completed','cancelled','draft')").Order("created_at desc").Find(&epics)
	rows := make([]epicRow, len(epics))
	for i, e := range epics {
		rows[i].Epic = e
		h.DB.Model(&db.Ticket{}).Where("epic_id = ?", e.ID).Count(&rows[i].Children)
		h.DB.Model(&db.Ticket{}).Where("epic_id = ? AND phase = 'closed'", e.ID).Count(&rows[i].Closed)
	}
	return rows
}

func indexOfRole(r string) bool {
	for _, x := range append([]string{"qa"}, stepperRoles...) {
		if x == r {
			return true
		}
	}
	return false
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 140 {
		s = s[:140] + "…"
	}
	return s
}

// qaStatus is the latest QA status line of a ticket, newest-first entries in.
// "" means the ticket never reached the QA stage, so the page shows nothing.
func qaStatus(newestFirst []db.LogEntry) string {
	for _, e := range newestFirst {
		if e.FromRole == "qa" && e.EntryType == "STATUS" && strings.HasPrefix(e.Message, "QA:") {
			return e.Message
		}
	}
	return ""
}

// stepTiming derives the timing chips from a ticket's log, newest entry
// first. In-step time runs from the first entry of the current role's latest
// unbroken run; a ticket waiting on a person counts from its last entry.
func stepTiming(newestFirst []db.LogEntry, lastRole, phase string, now time.Time) (label, stepFor, runningFor string) {
	if len(newestFirst) == 0 {
		return "", "", ""
	}
	runningFor = shortDur(now.Sub(newestFirst[len(newestFirst)-1].CreatedAt))
	if phase == "ready-for-review" || phase == "needs-attention" {
		return "waiting", shortDur(now.Sub(newestFirst[0].CreatedAt)), runningFor
	}
	if lastRole == "" {
		return "", "", runningFor
	}
	since := newestFirst[0].CreatedAt
	for _, e := range newestFirst {
		if !indexOfRole(e.FromRole) {
			continue
		}
		if e.FromRole != lastRole {
			break
		}
		since = e.CreatedAt
	}
	return "in step", shortDur(now.Sub(since)), runningFor
}

// shortDur renders a duration as "45s", "12m", "3h 5m" or "2d 4h".
func shortDur(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd %dh", int(d.Hours()/24), int(d.Hours())%24)
	}
}
