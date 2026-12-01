package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/ghsync"
)

// Decision: parses ticketAction's switch out of human.go so the
// exhaustiveness test is driven by the dispatcher's own cases and a new
// action must be consciously classified. The extractor must not pass
// vacuously: a switch counts only if its tag is the selector body.Action
// (name-coupled to human.go's local variable; the fatal below forces a rename
// to be noticed), a non-literal case fails loudly, and a second switch on
// body.Action fails loudly.
func dispatcherActions(t *testing.T) []string {
	t.Helper()

	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("dispatcherActions: runtime.Caller could not resolve this test file's path")
	}
	srcPath := filepath.Join(filepath.Dir(thisFile), "human.go")

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, srcPath, nil, 0)
	if err != nil {
		t.Fatalf("dispatcherActions: parse %s: %v", srcPath, err)
	}

	var actions []string
	matches := 0
	ast.Inspect(file, func(n ast.Node) bool {
		fn, isFunc := n.(*ast.FuncDecl)
		if !isFunc || fn.Name.Name != "ticketAction" {
			return true
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			sw, isSwitch := n.(*ast.SwitchStmt)
			if !isSwitch {
				return true
			}
			if !isDispatcherSwitch(sw) {
				return true
			}
			matches++
			if matches > 1 {
				t.Fatal("dispatcherActions: found more than one switch on " +
					"body.Action in ticketAction — this parser assumes exactly " +
					"one dispatcher switch; resolve the ambiguity in human.go " +
					"or teach dispatcherActions which one is the real one")
			}
			for _, stmt := range sw.Body.List {
				clause, isCase := stmt.(*ast.CaseClause)
				if !isCase || clause.List == nil {
					continue
				}
				for _, expr := range clause.List {
					lit, isLit := expr.(*ast.BasicLit)
					if !isLit || lit.Kind != token.STRING {
						t.Fatalf("dispatcherActions: a case expression in "+
							"ticketAction's switch on body.Action is %T, not a "+
							"string literal — teach this parser to resolve it "+
							"(e.g. named constants) or keep dispatcher cases as "+
							"plain string literals", expr)
					}
					action, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatalf("dispatcherActions: could not unquote case %q: %v", lit.Value, err)
					}
					actions = append(actions, action)
				}
			}
			return false
		})
		return false
	})

	if matches == 0 {
		t.Fatal("dispatcherActions: no switch on body.Action found in ticketAction " +
			"— human.go's shape changed and this parser needs updating")
	}
	if len(actions) == 0 {
		t.Fatal("dispatcherActions: found the dispatcher switch but no case " +
			"clauses in it — human.go's shape changed and this parser needs updating")
	}
	return actions
}

func isDispatcherSwitch(sw *ast.SwitchStmt) bool {
	sel, isSel := sw.Tag.(*ast.SelectorExpr)
	if !isSel || sel.Sel == nil || sel.Sel.Name != "Action" {
		return false
	}
	ident, isIdent := sel.X.(*ast.Ident)
	return isIdent && ident.Name == "body"
}

// Decision: every action the dispatcher knows (enumerated from human.go, not
// a hand-copied list) runs against a pending-approval ticket; each must leave
// the phase unchanged except the two exceptions in wantPhase, so a new action
// fails until consciously classified.
func TestEveryDispatcherActionOnPendingApprovalTicket(t *testing.T) {
	// Decision: the only exception list: add an action only after
	// deliberately deciding it may release a pending-approval ticket.
	wantPhase := map[string]string{
		"start": "unassigned",
		"close": "closed",
	}

	n := 1
	for _, action := range dispatcherActions(t) {
		t.Run(action, func(t *testing.T) {
			h, mux, cookie := setupActionTest(t)

			// Decision: IssueNumber is set because a real pending-approval
			// ticket is always GitHub-linked, and actionStart requires
			// issue_number IS NOT NULL.
			ticket := db.Ticket{RepoRemote: "r", Branch: "b", Description: "d",
				BodyHash: ghsync.HashDescription("d"),
				Phase:    "pending-approval", IssueNumber: &n}
			if err := h.DB.Create(&ticket).Error; err != nil {
				t.Fatalf("seed ticket: %v", err)
			}

			body := map[string]any{"action": action}
			switch action {
			case "answer":
				// Decision: a resolvable HumanInput so the request reaches
				// actionAnswer's own logic rather than the dispatcher's
				// validation.
				hi := db.HumanInput{TicketID: ticket.ID, Kind: "question_answer", Prompt: "q"}
				if err := h.DB.Create(&hi).Error; err != nil {
					t.Fatalf("seed human input: %v", err)
				}
				body["input_id"] = hi.ID
				body["response"] = "an answer"
			case "request-changes":
				body["feedback"] = "please fix"
			case "start":
				// Decision: the approval control submits the body_hash its
				// page was rendered from and the dispatcher requires it; the
				// matching hash keeps this case testing whether start may
				// release the ticket.
				body["reviewed_body_hash"] = ghsync.HashDescription("d")
			}

			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			url := fmt.Sprintf("/api/tickets/%s/actions", ticket.ID)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			withSession(req, cookie)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)

			want, isException := wantPhase[action]
			if !isException {
				want = "pending-approval"
			}

			var got db.Ticket
			if err := h.DB.First(&got, "id = ?", ticket.ID).Error; err != nil {
				t.Fatalf("reload ticket: %v", err)
			}
			if got.Phase != want {
				t.Errorf("action=%q moved a pending-approval ticket to %q, want %q "+
					"(response status %d: %s)", action, got.Phase, want, w.Code, w.Body.String())
			}
		})
	}
}
