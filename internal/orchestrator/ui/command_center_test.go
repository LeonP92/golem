package ui

import (
	"github.com/leonp92/golem/internal/orchestrator/auth"
	"github.com/leonp92/golem/internal/orchestrator/rbac"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/leonp92/golem/internal/orchestrator/db"
)

func TestStepperFor(t *testing.T) {
	cur := func(steps []stepperStep) string {
		for _, s := range steps {
			if s.Current {
				return s.Role
			}
		}
		return ""
	}
	tests := []struct {
		name, phase, role string
		qa                bool
		want              string
		steps             int
	}{
		{"last role wins", "implement", "gate", false, "gate", 7},
		{"review phase with no role yet", "review", "", false, "reviewer", 7},
		{"qa step only when qa logged", "review", "qa", true, "qa", 8},
		{"unknown role falls back to developer", "implement", "shem", false, "developer", 7},
		{"ready for review is the last step", "ready-for-review", "tester", false, "ready", 7},
	}
	for _, tt := range tests {
		got := stepProgressFor(tt.phase, tt.role, tt.qa, nil).Steps
		if len(got) != tt.steps || cur(got) != tt.want {
			t.Errorf("%s: %d steps current %q, want %d steps current %q", tt.name, len(got), cur(got), tt.steps, tt.want)
		}
	}
}

func TestStepProgressNeverShrinks(t *testing.T) {
	flags := func(steps []stepperStep) string {
		var b strings.Builder
		for _, s := range steps {
			switch {
			case s.Current:
				b.WriteByte('C')
			case s.Done:
				b.WriteByte('D')
			case s.Earlier:
				b.WriteByte('E')
			default:
				b.WriteByte('.')
			}
		}
		return b.String()
	}
	tests := []struct {
		name, phase, last string
		qa                bool
		history           []string
		flags             string
		round             int
		sentBackBy        string
		furthest          int
	}{
		{"no loop-back", "review", "reviewer", false,
			[]string{"developer", "convention-enforcer", "spec-adherence", "gate", "reviewer"}, "DDDDC..", 1, "", 5},
		{"one loop-back", "implement", "convention-enforcer", false,
			[]string{"developer", "convention-enforcer", "spec-adherence", "gate", "reviewer", "developer", "convention-enforcer"}, "DCEEE..", 2, "reviewer", 5},
		{"two loop-backs with qa", "implement", "developer", true,
			[]string{"developer", "gate", "reviewer", "qa", "developer", "gate", "reviewer", "developer"}, "CEEEEE..", 3, "reviewer", 6},
		{"returned to the furthest step", "review", "reviewer", false,
			[]string{"developer", "reviewer", "developer", "reviewer"}, "DDDDC..", 2, "reviewer", 5},
		{"ready for review", "ready-for-review", "tester", false,
			[]string{"developer", "reviewer", "developer", "tester"}, "DDDDDDC", 2, "reviewer", 7},
		{"non-step roles are ignored", "implement", "developer", false,
			[]string{"developer", "shem", "developer"}, "C......", 1, "", 1},
	}
	for _, tt := range tests {
		got := stepProgressFor(tt.phase, tt.last, tt.qa, tt.history)
		if flags(got.Steps) != tt.flags || got.Round != tt.round || got.SentBackBy != tt.sentBackBy || got.Furthest != tt.furthest {
			t.Errorf("%s: flags %s round %d by %q furthest %d, want %s %d %q %d", tt.name,
				flags(got.Steps), got.Round, got.SentBackBy, got.Furthest, tt.flags, tt.round, tt.sentBackBy, tt.furthest)
		}
	}
}

func TestLiveAgentLabels(t *testing.T) {
	back := liveAgent{Steps: stepProgressFor("implement", "convention-enforcer", false,
		[]string{"developer", "reviewer", "convention-enforcer"}).Steps, Round: 2, Furthest: 5}
	if back.StepNum() != 2 || !back.ReachedLater() || !back.WentBack() || back.CurrentRole() != "convention-enforcer" {
		t.Errorf("looped-back agent mislabelled: step %d reached later %v", back.StepNum(), back.ReachedLater())
	}
	straight := liveAgent{Steps: stepProgressFor("review", "reviewer", false, []string{"developer", "reviewer"}).Steps, Round: 1, Furthest: 5}
	if straight.ReachedLater() || straight.WentBack() {
		t.Error("a ticket that never went back must show no extra label")
	}
}

func TestQAStatusIsLatestQALine(t *testing.T) {
	entries := []db.LogEntry{
		{FromRole: "worker", EntryType: "STATUS", Message: "QA: not mine"},
		{FromRole: "qa", EntryType: "FINDING", Message: "QA: evidence body"},
		{FromRole: "qa", EntryType: "STATUS", Message: "QA: ran 2 scenarios at abc"},
		{FromRole: "qa", EntryType: "STATUS", Message: "QA: off (disabled in .golem/config.yaml)"},
	}
	if got := qaStatus(entries); got != "QA: ran 2 scenarios at abc" {
		t.Errorf("qaStatus = %q", got)
	}
	if qaStatus(nil) != "" {
		t.Error("a ticket with no QA entries must show nothing")
	}
}

func TestDashboardRendersCommandCenter(t *testing.T) {
	gdb, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	user := db.User{Username: "leon", PasswordHash: "x", Role: string(rbac.RoleAdmin)}
	if err := gdb.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	for _, tk := range []db.Ticket{
		{ID: "aaaaaaaa-1111-4222-8333-444455556666", Title: "Implementing one", Phase: "implement"},
		{ID: "bbbbbbbb-1111-4222-8333-444455556666", Title: "Blocked one", Phase: "needs-attention"},
		{ID: "cccccccc-1111-4222-8333-444455556666", Title: "Done one", Phase: "ready-for-review"},
	} {
		tk.RepoRemote, tk.Branch, tk.BaseBranch, tk.Description = "https://github.com/acme/w", "b-"+tk.ID[:8], "main", "d"
		if err := gdb.Create(&tk).Error; err != nil {
			t.Fatal(err)
		}
	}
	hb := time.Now()
	if err := gdb.Create(&db.Shem{Name: "desk-shem", APIKeyHash: "x", Repos: "[]", Status: "online", LastHeartbeat: &hb}).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Create(&db.Epic{ID: "e0000000-1111-4222-8333-444455556666", RepoRemote: "https://github.com/acme/w", Title: "Rollout epic", SpecMarkdown: "s", SpecHash: "h", BaseBranch: "main", State: "running"}).Error; err != nil {
		t.Fatal(err)
	}
	for i, e := range []db.LogEntry{
		{TicketID: "aaaaaaaa-1111-4222-8333-444455556666", EntryType: "STATUS", FromRole: "qa", Message: "QA: ran 2 scenarios at abc"},
		{TicketID: "bbbbbbbb-1111-4222-8333-444455556666", EntryType: "BLOCKER", FromRole: "reviewer", Message: "diff outside scope"},
	} {
		e.SequenceNum = uint(i + 1)
		if err := gdb.Create(&e).Error; err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	if err := auth.CreateSession(gdb, rec, user.ID, false); err != nil {
		t.Fatal(err)
	}
	tmpls, err := LoadTemplates()
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	NewHandlersWithMap(gdb, tmpls, false).RegisterRoutes(mux)
	req := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	req.AddCookie(rec.Result().Cookies()[0])
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	body := w.Body.String()
	if w.Code != http.StatusOK {
		t.Fatalf("GET /dashboard = %d: %s", w.Code, body)
	}
	for _, want := range []string{"Needs your eyes", "diff outside scope", "Close (mark done)", "Live agents", "Ticket pipeline", "does not merge", "desk-shem", "Rollout epic", "waiting", "running"} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard lacks %q", want)
		}
	}
	if strings.Contains(body, "Merge to main") {
		t.Error("dashboard offers a merge golem does not have")
	}
}

func TestStepTiming(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	at := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	log := []db.LogEntry{
		{FromRole: "qa", CreatedAt: at(5)},
		{FromRole: "qa", CreatedAt: at(9)},
		{FromRole: "worker", CreatedAt: at(30)},
	}
	label, step, running := stepTiming(log, "qa", "implement", now)
	if label != "in step" || step != "9m" || running != "30m" {
		t.Errorf("in step = %q %q %q", label, step, running)
	}
	label, step, _ = stepTiming(log, "qa", "needs-attention", now)
	if label != "waiting" || step != "5m" {
		t.Errorf("waiting = %q %q", label, step)
	}
	if l, s, r := stepTiming(nil, "", "implement", now); l != "" || s != "" || r != "" {
		t.Errorf("empty log gave %q %q %q", l, s, r)
	}
	for d, want := range map[time.Duration]string{30 * time.Second: "30s", 12 * time.Minute: "12m", 185 * time.Minute: "3h 5m", 52 * time.Hour: "2d 4h", -time.Minute: "0s"} {
		if got := shortDur(d); got != want {
			t.Errorf("shortDur(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestCommandCenterReadsOnlyMessageHeads(t *testing.T) {
	gdb, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	tk := db.Ticket{ID: "aaaaaaaa-1111-4222-8333-444455556666", Title: "t", Phase: "implement",
		RepoRemote: "https://github.com/acme/w", Branch: "b", BaseBranch: "main", Description: "d"}
	if err := gdb.Create(&tk).Error; err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", 10000)
	if err := gdb.Create(&db.LogEntry{TicketID: tk.ID, SequenceNum: 1, EntryType: "FINDING", FromRole: "qa", Message: long}).Error; err != nil {
		t.Fatal(err)
	}
	cc := (&Handlers{DB: gdb}).commandCenter([]db.Ticket{tk}, nil)
	if len(cc.Activity) != 1 || len(cc.Activity[0].Message) != scanMessageChars {
		t.Fatalf("activity = %d rows, message %d chars; want 1 row of %d", len(cc.Activity), len(cc.Activity[0].Message), scanMessageChars)
	}
}

func TestActivityRowsCarryTheTicketTitleAndABoundedFullMessage(t *testing.T) {
	gdb, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	tk := db.Ticket{ID: "bbbbbbbb-1111-4222-8333-444455556666", Title: "PD-133 Tiered prefill with larger chunks", Phase: "implement",
		RepoRemote: "https://github.com/acme/w", Branch: "b", BaseBranch: "main", Description: "d"}
	if err := gdb.Create(&tk).Error; err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("y", 10000)
	if err := gdb.Create(&db.LogEntry{TicketID: tk.ID, SequenceNum: 1, EntryType: "STATUS", FromRole: "worker", Message: long}).Error; err != nil {
		t.Fatal(err)
	}
	cc := (&Handlers{DB: gdb}).commandCenter([]db.Ticket{tk}, nil)
	if len(cc.Activity) != 1 {
		t.Fatalf("activity rows = %d, want 1", len(cc.Activity))
	}
	row := cc.Activity[0]
	if row.Ticket.Title != tk.Title {
		t.Errorf("ticket title = %q, want %q", row.Ticket.Title, tk.Title)
	}
	if len(row.Full) != hoverMessageChars || len(row.Message) != scanMessageChars {
		t.Errorf("hover text %d chars, row message %d; want %d and %d", len(row.Full), len(row.Message), hoverMessageChars, scanMessageChars)
	}
}
