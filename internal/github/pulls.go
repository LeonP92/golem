package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	gh "github.com/google/go-github/v69/github"
)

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
	Number         int
	State          string
	Merged         bool
	Mergeable      *bool
	MergeableState string
	HeadSHA        string
	BaseRef        string
	MergeCommitSHA string
}

func (s PullRequestStatus) Conflicted() bool {
	return s.Mergeable != nil && !*s.Mergeable && s.MergeableState == "dirty"
}

type CheckFailure struct {
	Name       string
	Conclusion string
	DetailsURL string
	Summary    string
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

func (c *client) ListFailedChecks(ctx context.Context, owner, repo, ref string) ([]CheckFailure, error) {
	var out []CheckFailure
	var runsErr, statusErr, wfErr error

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
	// is returned too: a partial view must never be reported as clean.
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
		return false
	}
}

// Decision: action_required is GitHub holding a workflow for maintainer
// approval; no push clears it, so an automatic fix attempt only spawns
// another held run.
func needsHumanConclusion(c string) bool {
	return c == "action_required"
}

var ErrMergeConflictHead = errors.New("github: pull request head moved before merge")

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
