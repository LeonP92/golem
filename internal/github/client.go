package github

import (
	"context"
	"net/http"
	"net/url"
	"time"

	gh "github.com/google/go-github/v69/github"
)

type Issue struct {
	Number    int
	Title     string
	Body      string
	State     string
	HTMLURL   string
	UpdatedAt time.Time
	Labels    []string
}

// Decision: the single definition of what text an issue becomes: the CLI
// (--from-issue, issue sync) and ghsync ingest both call it so they cannot
// diverge (they once did: ingest stored only the body, hiding the title from
// agents). It takes no arguments so title and body cannot be mismatched. The
// composed text is what the approval gate hashes (ghsync.HashDescription):
// every byte of untrusted issue text reaching an agent prompt must be covered
// by that hash.
func (i Issue) TicketDescription() string {
	if i.Body == "" {
		return i.Title
	}
	return i.Title + "\n\n" + i.Body
}

func (i Issue) HasLabel(name string) bool {
	for _, l := range i.Labels {
		if l == name {
			return true
		}
	}
	return false
}

// Decision: IssuePage is one response from ListIssuesSince. NotModified is true when
// GitHub answered 304 to a conditional request, in which case Issues is empty
// and the caller should keep its existing state.
type IssuePage struct {
	Issues      []Issue
	ETag        string
	NotModified bool
}

type PullRequest struct {
	Number  int
	HTMLURL string
}

type Client interface {
	ListIssuesSince(ctx context.Context, owner, repo, label string, since time.Time, etag string) (IssuePage, error)
	GetIssue(ctx context.Context, owner, repo string, number int) (Issue, error)
	CreateIssue(ctx context.Context, owner, repo, title, body string, labels []string) (Issue, error)
	SetIssueState(ctx context.Context, owner, repo string, number int, state string) error
	AddLabel(ctx context.Context, owner, repo string, number int, label string) error
	RemoveLabel(ctx context.Context, owner, repo string, number int, label string) error
	CreateComment(ctx context.Context, owner, repo string, number int, body string) error
	CreatePullRequest(ctx context.Context, owner, repo, head, base, title, body string, draft bool) (PullRequest, error)
	// Decision: FindPullRequest looks up an existing pull request by its head branch.
	// It is what makes a KindPR redelivery converge instead of parking: a
	// pull request that already exists is reported rather than re-created.
	FindPullRequest(ctx context.Context, owner, repo, head string) (PullRequest, bool, error)
	DefaultBranch(ctx context.Context, owner, repo string) (string, error)
	GetPullRequest(ctx context.Context, owner, repo string, number int) (PullRequestStatus, error)
	// Decision: MergePullRequest merges pinned to expectedHeadSHA (a moved head is
	// refused) and returns the merge commit SHA.
	MergePullRequest(ctx context.Context, owner, repo string, number int, expectedHeadSHA string) (string, error)
	ListFailedChecks(ctx context.Context, owner, repo, ref string) ([]CheckFailure, error)
}

type client struct {
	api *gh.Client
}

// Decision: apiBase is assigned to BaseURL/UploadURL directly, not via
// WithEnterpriseURLs, which appends /api/v3/ when the host has no api. prefix
// and is wrong for test servers and for operators who already include it;
// Enterprise operators must supply the full base URL with /api/v3/.
func New(token, apiBase string) (Client, error) {
	api := gh.NewClient(&http.Client{Timeout: 30 * time.Second}).WithAuthToken(token)
	if apiBase != "" {
		base, err := url.Parse(apiBase)
		if err != nil {
			return nil, err
		}
		api.BaseURL = base
		api.UploadURL = base
	}
	return &client{api: api}, nil
}

func toIssue(in *gh.Issue) Issue {
	out := Issue{
		Number:  in.GetNumber(),
		Title:   in.GetTitle(),
		Body:    in.GetBody(),
		State:   in.GetState(),
		HTMLURL: in.GetHTMLURL(),
	}
	if in.UpdatedAt != nil {
		out.UpdatedAt = in.UpdatedAt.Time
	}
	for _, l := range in.Labels {
		out.Labels = append(out.Labels, l.GetName())
	}
	return out
}
