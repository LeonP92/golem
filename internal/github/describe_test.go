package github

import "testing"

// Decision: pins the exact bytes an issue becomes: the approval gate hashes
// the result, so changing it re-hashes every linked ticket and sends
// unclaimed approved tickets back for re-approval.
func TestIssueTicketDescription(t *testing.T) {
	tests := []struct {
		name  string
		title string
		body  string
		want  string
	}{
		{
			name:  "empty body uses the title alone",
			title: "Fix the bug",
			body:  "",
			want:  "Fix the bug",
		},
		{
			name:  "title and body joined by a blank line",
			title: "Fix the bug",
			body:  "Steps to reproduce",
			want:  "Fix the bug\n\nSteps to reproduce",
		},
		{
			name:  "a body that is only whitespace is still a body",
			title: "Fix the bug",
			body:  "\n",
			want:  "Fix the bug\n\n\n",
		},
		{
			name:  "both empty yields empty, which callers must handle",
			title: "",
			body:  "",
			want:  "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Issue{Title: tc.title, Body: tc.body}.TicketDescription()
			if got != tc.want {
				t.Errorf("TicketDescription() = %q, want %q", got, tc.want)
			}
		})
	}
}
