package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	gh "github.com/google/go-github/v69/github"
)

// Decision: wraps a 422 from the create endpoint, most often "a pull request
// already exists", which a redelivered outbox row provokes. A status-code
// sentinel on purpose: a 422 for another reason must not be mistaken for the
// pull request existing; the caller confirms with FindPullRequest and
// otherwise retries.
var ErrPullRequestUnprocessable = errors.New("github: pull request request was unprocessable")

func (c *client) CreatePullRequest(ctx context.Context, owner, repo, head, base, title, body string, draft bool) (PullRequest, error) {
	pr, _, err := c.api.PullRequests.Create(ctx, owner, repo, &gh.NewPullRequest{
		Title: gh.Ptr(title),
		Head:  gh.Ptr(head),
		Base:  gh.Ptr(base),
		Body:  gh.Ptr(body),
		Draft: gh.Ptr(draft),
	})
	if err != nil {
		var resp *gh.ErrorResponse
		if errors.As(err, &resp) && resp.Response != nil &&
			resp.Response.StatusCode == http.StatusUnprocessableEntity {
			return PullRequest{}, fmt.Errorf("create pull request %s/%s %s->%s: %w: %w",
				owner, repo, head, base, ErrPullRequestUnprocessable, err)
		}
		return PullRequest{}, fmt.Errorf("create pull request %s/%s %s->%s: %w", owner, repo, head, base, err)
	}
	return PullRequest{Number: pr.GetNumber(), HTMLURL: pr.GetHTMLURL()}, nil
}

// Decision: State is deliberately all: a redelivery must converge on the
// existing pull request even if a human closed it, because recording the
// wrong number, or none, is worse than recording a closed one.
func (c *client) FindPullRequest(ctx context.Context, owner, repo, head string) (PullRequest, bool, error) {
	prs, _, err := c.api.PullRequests.List(ctx, owner, repo, &gh.PullRequestListOptions{
		Head:        owner + ":" + head,
		State:       "all",
		Sort:        "created",
		Direction:   "desc",
		ListOptions: gh.ListOptions{PerPage: 1},
	})
	if err != nil {
		return PullRequest{}, false, fmt.Errorf("list pull requests %s/%s head=%s: %w", owner, repo, head, err)
	}
	if len(prs) == 0 {
		return PullRequest{}, false, nil
	}
	return PullRequest{Number: prs[0].GetNumber(), HTMLURL: prs[0].GetHTMLURL()}, true, nil
}

type PullRequestStatus struct {
	Number int
	// Decision: Merged distinguishes the two ways a pull request closes: a
	// merge is the work landing, a close is it being abandoned.
	State  string
	Merged bool
	// Decision: Mergeable is nil while GitHub is still computing; the pointer
	// keeps not-yet-known from being read as no conflict.
	Mergeable      *bool
	MergeableState string
	HeadSHA        string
	BaseRef        string
	MergeCommitSHA string
}

// Decision: both signals must agree: mergeable_state alone reads unknown
// while GitHub computes and briefly after a push, and acting on it would send
// a ticket back to revising for a conflict that does not exist.
func (s PullRequestStatus) Conflicted() bool {
	return s.Mergeable != nil && !*s.Mergeable && s.MergeableState == "dirty"
}

type CheckFailure struct {
	Name       string
	Conclusion string
	DetailsURL string
	// Decision: carried even though often empty: it is the only part of a
	// failure the agent can act on without fetching logs.
	Summary string
	// Decision: a failure no commit can clear, where attempting a fix only
	// spends an agent run and a push.
	NeedsHuman bool
}

func (c *client) GetPullRequest(ctx context.Context, owner, repo string, number int) (PullRequestStatus, error) {
	pr, _, err := c.api.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return PullRequestStatus{}, fmt.Errorf("get pull request %s/%s#%d: %w", owner, repo, number, err)
	}
	st := PullRequestStatus{
		Number:         pr.GetNumber(),
		State:          pr.GetState(),
		Merged:         pr.GetMerged(),
		MergeableState: pr.GetMergeableState(),
		HeadSHA:        pr.GetHead().GetSHA(),
		BaseRef:        pr.GetBase().GetRef(),
		MergeCommitSHA: pr.GetMergeCommitSHA(),
	}
	if pr.Mergeable != nil {
		st.Mergeable = gh.Ptr(pr.GetMergeable())
	}
	return st, nil
}

// Decision: both check systems are consulted (check runs and older commit
// statuses), since a repository can use either; only terminal unsuccessful
// conclusions count: a running, skipped or neutral check is not a failure, or
// tickets would go back to revising before CI finished.
func (c *client) ListFailedChecks(ctx context.Context, owner, repo, ref string) ([]CheckFailure, error) {
	var out []CheckFailure
	var runsErr, statusErr, wfErr error

	// Decision: names already reported, so a job arriving from two sources is
	// listed once.
	seen := map[string]bool{}
	add := func(f CheckFailure) {
		if f.Name == "" || seen[f.Name] {
			return
		}
		seen[f.Name] = true
		out = append(out, f)
	}

	opt := &gh.ListCheckRunsOptions{ListOptions: gh.ListOptions{PerPage: 100}}
	for {
		runs, resp, err := c.api.Checks.ListCheckRunsForRef(ctx, owner, repo, ref, opt)
		if err != nil {
			runsErr = fmt.Errorf("check runs: %w", err)
			break
		}
		for _, r := range runs.CheckRuns {
			if r.GetStatus() != "completed" || !failedConclusion(r.GetConclusion()) {
				continue
			}
			add(CheckFailure{
				Name:       r.GetName(),
				Conclusion: r.GetConclusion(),
				DetailsURL: r.GetDetailsURL(),
				Summary:    r.GetOutput().GetSummary(),
				NeedsHuman: needsHumanConclusion(r.GetConclusion()),
			})
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		opt.Page = resp.NextPage
	}

	// Decision: a second route to the Actions results because check runs need
	// the Checks permission and workflow runs need Actions; a fine-grained
	// token with only one would otherwise see nothing.
	wopt := &gh.ListWorkflowRunsOptions{HeadSHA: ref, ListOptions: gh.ListOptions{PerPage: 100}}
	for {
		wruns, resp, err := c.api.Actions.ListRepositoryWorkflowRuns(ctx, owner, repo, wopt)
		if err != nil {
			wfErr = fmt.Errorf("workflow runs: %w", err)
			break
		}
		for _, r := range wruns.WorkflowRuns {
			if r.GetStatus() != "completed" || !failedConclusion(r.GetConclusion()) {
				continue
			}
			add(CheckFailure{
				Name:       r.GetName(),
				Conclusion: r.GetConclusion(),
				DetailsURL: r.GetHTMLURL(),
				NeedsHuman: needsHumanConclusion(r.GetConclusion()),
			})
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		wopt.Page = resp.NextPage
	}

	sopt := &gh.ListOptions{PerPage: 100}
	for {
		statuses, resp, err := c.api.Repositories.ListStatuses(ctx, owner, repo, ref, sopt)
		if err != nil {
			statusErr = fmt.Errorf("commit statuses: %w", err)
			break
		}
		// Decision: ListStatuses returns every status ever posted, newest
		// first; only the newest per context is current.
		seen := make(map[string]bool, len(statuses))
		for _, s := range statuses {
			ctxName := s.GetContext()
			if seen[ctxName] {
				continue
			}
			seen[ctxName] = true
			if s.GetState() != "failure" && s.GetState() != "error" {
				continue
			}
			add(CheckFailure{
				Name:       ctxName,
				Conclusion: s.GetState(),
				DetailsURL: s.GetTargetURL(),
				Summary:    s.GetDescription(),
			})
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		sopt.Page = resp.NextPage
	}

	// Decision: one source failing does not discard the other, but the error
	// is still returned alongside the results because a partial view must
	// never be reported as clean. Losing one of check runs and workflow runs
	// loses nothing; losing both is a real blind spot.
	var lost []error
	if runsErr != nil && wfErr != nil {
		lost = append(lost, runsErr, wfErr)
	}
	if statusErr != nil {
		lost = append(lost, statusErr)
	}
	if len(lost) > 0 {
		return out, fmt.Errorf("list checks for %s/%s@%s: %w", owner, repo, ref, errors.Join(lost...))
	}
	return out, nil
}

func failedConclusion(c string) bool {
	switch c {
	case "failure", "timed_out", "action_required", "startup_failure":
		return true
	default:
		// Decision: cancelled is deliberately not a failure: the workflow's
		// own cancel-in-progress produces it on every new push.
		return false
	}
}

// Decision: action_required is GitHub holding a workflow for maintainer
// approval (e.g. a fork's pull request); no push clears it, only a person
// clicking Approve and run, so an automatic fix attempt would only produce
// another held run.
func needsHumanConclusion(c string) bool {
	return c == "action_required"
}

var ErrMergeConflictHead = errors.New("github: pull request head moved before merge")

// Decision: 403: permissions or branch protection refused it; a 405 (not
// mergeable yet) stays a plain retryable error.
var ErrMergeForbidden = errors.New("github: merge refused by permissions or branch protection")

func (c *client) MergePullRequest(ctx context.Context, owner, repo string, number int, expectedHeadSHA string) (string, error) {
	res, _, err := c.api.PullRequests.Merge(ctx, owner, repo, number, "", &gh.PullRequestOptions{
		SHA:         expectedHeadSHA,
		MergeMethod: "merge",
	})
	if err != nil {
		var resp *gh.ErrorResponse
		if errors.As(err, &resp) && resp.Response != nil {
			switch resp.Response.StatusCode {
			case http.StatusConflict:
				return "", fmt.Errorf("merge pull request %s/%s#%d: %w: %w", owner, repo, number, ErrMergeConflictHead, err)
			case http.StatusForbidden:
				return "", fmt.Errorf("merge pull request %s/%s#%d: %w: %w", owner, repo, number, ErrMergeForbidden, err)
			}
		}
		return "", fmt.Errorf("merge pull request %s/%s#%d: %w", owner, repo, number, err)
	}
	if !res.GetMerged() {
		return "", fmt.Errorf("merge pull request %s/%s#%d: github reports not merged: %s", owner, repo, number, res.GetMessage())
	}
	return res.GetSHA(), nil
}
