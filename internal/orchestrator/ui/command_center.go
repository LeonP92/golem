package ui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/leonp92/golem/internal/orchestrator/db"
)

var stepperRoles = []string{"developer", "convention-enforcer", "spec-adherence", "gate", "reviewer", "tester", "ready"}

const quietAfter = 6 * time.Hour

const recentActivity = 12

const logEntryScan = 600

const scanMessageChars = 400

const hoverMessageChars = 2000

type stepperStep struct {
	Role    string
	Current bool
	Done    bool
	Earlier bool
}

type stepProgress struct {
	Steps      []stepperStep
	Round      int
	SentBackBy string
	Furthest   int
}

type liveAgent struct {
	Ticket                         db.Ticket
	Shem                           string
	Backend                        string
	Steps                          []stepperStep
	Round                          int
	SentBackBy                     string
	Furthest                       int
	LastLine                       string
	Quiet                          string
	StepLabel, StepFor, RunningFor string
}

type attentionCard struct {
	Kind   string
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

var pipelinePhases = []string{"pending-approval", "implement", "review", "ready-for-review", "needs-attention", "recovering"}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func clock(t time.Time) string { return t.Local().Format("15:04") }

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

func stepProgressFor(phase, lastRole string, hasQA bool, oldestFirstRoles []string) stepProgress {
	roles := append([]string(nil), stepperRoles...)
	if hasQA {
		roles = append(roles[:5], append([]string{"qa"}, roles[5:]...)...)
	}
	cur := currentStep(phase, lastRole, roles)
	furthest, prev, round, sentBackBy := cur, -1, 1, ""
	for _, r := range oldestFirstRoles {
		i := slices.Index(roles, r)
		if i < 0 {
			continue
		}
		if i < prev {
			round++
			sentBackBy = roles[prev]
		}
		prev = i
		furthest = max(furthest, i)
	}
	steps := make([]stepperStep, len(roles))
	for i, r := range roles {
		steps[i] = stepperStep{Role: r, Current: i == cur, Done: i < cur, Earlier: i > cur && i <= furthest}
	}
	return stepProgress{Steps: steps, Round: round, SentBackBy: sentBackBy, Furthest: furthest + 1}
}

func (h *Handlers) commandCenter(active []db.Ticket, shemNames map[uint]string) commandCenter {
	var cc commandCenter
	ids := make([]string, len(active))
	for i, t := range active {
		ids[i] = t.ID
	}

	var entries []db.LogEntry
	if len(ids) > 0 {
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
			history := make([]string, 0, len(own))
			for j := len(own) - 1; j >= 0; j-- {
				history = append(history, own[j].FromRole)
			}
			p := stepProgressFor(phase, lastRole, hasQA, history)
			a.Steps, a.Round, a.SentBackBy, a.Furthest = p.Steps, p.Round, p.SentBackBy, p.Furthest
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

func (a liveAgent) WentBack() bool { return a.Round > 1 }

func (a liveAgent) CurrentRole() string {
	for _, s := range a.Steps {
		if s.Current {
			return s.Role
		}
	}
	return ""
}

func (a liveAgent) ReachedLater() bool { return a.Furthest > a.StepNum() }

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

func qaStatus(newestFirst []db.LogEntry) string {
	for _, e := range newestFirst {
		if e.FromRole == "qa" && e.EntryType == "STATUS" && strings.HasPrefix(e.Message, "QA:") {
			return e.Message
		}
	}
	return ""
}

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
