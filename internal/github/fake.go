package github

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Decision: methods are safe for concurrent use; reading exported fields
// directly is safe only when nothing else can call a Fake method
// concurrently. A goroutine that inspects state while a worker runs must use
// the accessors (CommentsFor, CallsSnapshot, PRsSnapshot, IssueByNumber,
// SetFailNext).
type Fake struct {
	mu sync.Mutex

	Issues   map[int]Issue
	Comments map[int][]string
	PRs      []PullRequest
	Default  string

	// Decision: PRStatuses and FailedChecks drive the pull-request monitor. Both are
	// keyed so a test can set up one unhealthy pull request without having
	// to describe every other one: an absent entry means healthy.
	PRStatuses map[int]PullRequestStatus
	// Decision: MergeErr makes MergePullRequest return this error for the number,
	// ahead of every other check.
	MergeErr     map[int]error
	FailedChecks map[string][]CheckFailure
	DraftByHead  map[string]bool

	// Decision: refuses a second pull request from the same head like GitHub
	// (422); without it the fake accepted every redelivery and created
	// duplicates.
	prByHead map[string]PullRequest

	// Decision: a deliberately simple lever to exercise a caller's
	// NotModified handling; it does not model real caching.
	ETag string

	// Decision: separate from ETag so a test can tell the offered ETag from
	// the one that provokes a 304; a page failing partway must not store a
	// fresh ETag, or the failed issue is never retried.
	PageETag string

	FailNext error

	Calls []string
}

func NewFake() *Fake {
	return &Fake{
		Issues:   map[int]Issue{},
		Comments: map[int][]string{},
		prByHead: map[string]PullRequest{},
		Default:  "main",
	}
}

func (f *Fake) AddIssue(i Issue) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Issues[i.Number] = i
}

func (f *Fake) record(name string) error {
	f.Calls = append(f.Calls, name)
	if f.FailNext != nil {
		err := f.FailNext
		f.FailNext = nil
		return err
	}
	return nil
}

func (f *Fake) ListIssuesSince(_ context.Context, _, _, label string, since time.Time, etag string) (IssuePage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record("ListIssuesSince"); err != nil {
		return IssuePage{}, err
	}
	// Decision: a zero since means everything: the real client omits the
	// parameter (a zero time on the wire draws a 422) rather than refusing
	// it, so rejecting it here would make the fake stricter than the real
	// thing. Pinned against an HTTP server by
	// TestListIssuesSinceOmitsAZeroCursor.
	if f.ETag != "" && etag == f.ETag {
		return IssuePage{ETag: f.ETag, NotModified: true}, nil
	}
	page := IssuePage{ETag: f.PageETag}
	for _, i := range f.Issues {
		if label != "" && !i.HasLabel(label) {
			continue
		}
		if i.UpdatedAt.Before(since) {
			continue
		}
		page.Issues = append(page.Issues, i)
	}
	return page, nil
}

func (f *Fake) GetIssue(_ context.Context, _, _ string, number int) (Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record("GetIssue"); err != nil {
		return Issue{}, err
	}
	i, ok := f.Issues[number]
	if !ok {
		return Issue{}, fmt.Errorf("issue %d not found", number)
	}
	// Decision: defensive copy: otherwise a caller mutating the returned
	// Labels races with concurrent calls.
	i.Labels = append([]string(nil), i.Labels...)
	return i, nil
}

func (f *Fake) CreateIssue(_ context.Context, _, _, title, body string, labels []string) (Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record("CreateIssue"); err != nil {
		return Issue{}, err
	}
	n := len(f.Issues) + 1
	i := Issue{Number: n, Title: title, Body: body, State: "open",
		Labels: labels, UpdatedAt: time.Now()}
	f.Issues[n] = i
	return i, nil
}

func (f *Fake) SetIssueState(_ context.Context, _, _ string, number int, state string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record("SetIssueState"); err != nil {
		return err
	}
	i, ok := f.Issues[number]
	if !ok {
		return fmt.Errorf("issue %d not found", number)
	}
	i.State = state
	f.Issues[number] = i
	return nil
}

func (f *Fake) AddLabel(_ context.Context, _, _ string, number int, label string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record("AddLabel"); err != nil {
		return err
	}
	i, ok := f.Issues[number]
	if !ok {
		return fmt.Errorf("issue %d not found", number)
	}
	if !i.HasLabel(label) {
		i.Labels = append(append([]string{}, i.Labels...), label)
		f.Issues[number] = i
	}
	return nil
}

func (f *Fake) RemoveLabel(_ context.Context, _, _ string, number int, label string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record("RemoveLabel"); err != nil {
		return err
	}
	i, ok := f.Issues[number]
	if !ok {
		return nil
	}
	kept := make([]string, 0, len(i.Labels))
	for _, l := range i.Labels {
		if l != label {
			kept = append(kept, l)
		}
	}
	i.Labels = kept
	f.Issues[number] = i
	return nil
}

func (f *Fake) CreateComment(_ context.Context, _, _ string, number int, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record("CreateComment"); err != nil {
		return err
	}
	f.Comments[number] = append(f.Comments[number], body)
	return nil
}

// Decision: returns a copy; reading Comments directly races with the lock
// CreateComment takes when a worker delivers outbox rows in the background.
func (f *Fake) CommentsFor(number int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.Comments[number]))
	copy(out, f.Comments[number])
	return out
}

// Decision: refuses with ErrPullRequestUnprocessable like GitHub's 422 for a
// branch that already has a pull request, which is what a redelivered outbox
// row provokes.
func (f *Fake) CreatePullRequest(_ context.Context, _, _, head, _, _, _ string, draft bool) (PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.DraftByHead == nil {
		f.DraftByHead = map[string]bool{}
	}
	f.DraftByHead[head] = draft
	if err := f.record("CreatePullRequest"); err != nil {
		return PullRequest{}, err
	}
	if existing, ok := f.prByHead[head]; ok {
		return PullRequest{}, fmt.Errorf(
			"%w: A pull request already exists for %s (#%d)",
			ErrPullRequestUnprocessable, head, existing.Number)
	}
	pr := PullRequest{Number: 100 + len(f.PRs), HTMLURL: "https://example.test/pull"}
	f.PRs = append(f.PRs, pr)
	f.prByHead[head] = pr
	return pr, nil
}

func (f *Fake) FindPullRequest(_ context.Context, _, _, head string) (PullRequest, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record("FindPullRequest"); err != nil {
		return PullRequest{}, false, err
	}
	pr, ok := f.prByHead[head]
	return pr, ok, nil
}

func (f *Fake) DefaultBranch(_ context.Context, _, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record("DefaultBranch"); err != nil {
		return "", err
	}
	return f.Default, nil
}

// Decision: a number with no entry answers as an open, clean pull request.
func (f *Fake) GetPullRequest(_ context.Context, _, _ string, number int) (PullRequestStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record("GetPullRequest"); err != nil {
		return PullRequestStatus{}, err
	}
	if st, ok := f.PRStatuses[number]; ok {
		return st, nil
	}
	mergeable := true
	return PullRequestStatus{
		Number: number, State: "open", Mergeable: &mergeable,
		MergeableState: "clean", HeadSHA: "headsha", BaseRef: "main",
	}, nil
}

// Decision: same contract as the real client: the pinned head must match;
// refusal is controlled with MergeErr or a mismatched HeadSHA.
func (f *Fake) MergePullRequest(_ context.Context, _, _ string, number int, expectedHeadSHA string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record("MergePullRequest"); err != nil {
		return "", err
	}
	// Decision: MergeErr forces the refusal a test needs — branch protection on an
	// open pull request cannot be expressed through PRStatuses, because a
	// closed one is rejected before the merge call.
	if err := f.MergeErr[number]; err != nil {
		return "", err
	}
	st, ok := f.PRStatuses[number]
	if !ok {
		st = PullRequestStatus{Number: number, State: "open", HeadSHA: "headsha"}
	}
	if st.HeadSHA != expectedHeadSHA {
		return "", fmt.Errorf("%w: head is %s, merge pinned to %s", ErrMergeConflictHead, st.HeadSHA, expectedHeadSHA)
	}
	if st.State != "open" {
		return "", fmt.Errorf("%w: pull request is %s", ErrMergeForbidden, st.State)
	}
	sha := st.MergeCommitSHA
	if sha == "" {
		sha = "mergesha"
	}
	return sha, nil
}

func (f *Fake) ListFailedChecks(_ context.Context, _, _, ref string) ([]CheckFailure, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record("ListFailedChecks"); err != nil {
		return nil, err
	}
	return f.FailedChecks[ref], nil
}

// Decision: CallsSnapshot returns a copy of the method-call log recorded so far. Safe
// for concurrent use, unlike reading the Calls field directly.
func (f *Fake) CallsSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.Calls))
	copy(out, f.Calls)
	return out
}

// Decision: PRsSnapshot returns a copy of the pull requests created so far. Safe for
// concurrent use, unlike reading the PRs field directly.
func (f *Fake) PRsSnapshot() []PullRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]PullRequest, len(f.PRs))
	copy(out, f.PRs)
	return out
}

// Decision: IssueByNumber returns a copy of the issue with the given number, and
// whether it exists. Safe for concurrent use, unlike reading the Issues field
// directly.
func (f *Fake) IssueByNumber(number int) (Issue, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i, ok := f.Issues[number]
	if !ok {
		return Issue{}, false
	}
	i.Labels = append([]string(nil), i.Labels...)
	return i, true
}

func (f *Fake) SetFailNext(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.FailNext = err
}
