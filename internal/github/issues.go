package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	gh "github.com/google/go-github/v69/github"
)

func (c *client) ListIssuesSince(ctx context.Context, owner, repo, label string, since time.Time, etag string) (IssuePage, error) {
	path := fmt.Sprintf("repos/%s/%s/issues", owner, repo)

	var page IssuePage
	haveETag := false
	pageNum := 0
	for {
		q := url.Values{}
		q.Set("state", "all")
		if label != "" {
			q.Set("labels", label)
		}
		// Decision: omit since when there is no cursor: GitHub rejects a zero
		// time with a 422.
		if !since.IsZero() {
			q.Set("since", since.Format(time.RFC3339))
		}
		q.Set("per_page", "100")
		if pageNum != 0 {
			q.Set("page", strconv.Itoa(pageNum))
		}

		req, err := c.api.NewRequest(http.MethodGet, path+"?"+q.Encode(), nil)
		if err != nil {
			return IssuePage{}, fmt.Errorf("list issues for %s/%s: %w", owner, repo, err)
		}
		// Decision: only the first page is conditional: a 304 on a later page
		// would discard the earlier pages and stall the cursor.
		if etag != "" && pageNum == 0 {
			req.Header.Set("If-None-Match", etag)
		}

		var issues []*gh.Issue
		resp, err := c.api.Do(ctx, req, &issues)
		if err != nil {
			var errResp *gh.ErrorResponse
			if errors.As(err, &errResp) && errResp.Response != nil &&
				errResp.Response.StatusCode == http.StatusNotModified {
				return IssuePage{ETag: etag, NotModified: true}, nil
			}
			return IssuePage{}, fmt.Errorf("list issues for %s/%s: %w", owner, repo, err)
		}

		if !haveETag {
			page.ETag = resp.Header.Get("ETag")
			haveETag = true
		}

		for _, in := range issues {
			if in.IsPullRequest() {
				continue
			}
			page.Issues = append(page.Issues, toIssue(in))
		}
		if resp.NextPage == 0 {
			return page, nil
		}
		pageNum = resp.NextPage
	}
}

func (c *client) GetIssue(ctx context.Context, owner, repo string, number int) (Issue, error) {
	in, _, err := c.api.Issues.Get(ctx, owner, repo, number)
	if err != nil {
		return Issue{}, fmt.Errorf("get issue %s/%s#%d: %w", owner, repo, number, err)
	}
	return toIssue(in), nil
}

func (c *client) DefaultBranch(ctx context.Context, owner, repo string) (string, error) {
	r, _, err := c.api.Repositories.Get(ctx, owner, repo)
	if err != nil {
		return "", fmt.Errorf("get default branch for %s/%s: %w", owner, repo, err)
	}
	return r.GetDefaultBranch(), nil
}

func (c *client) CreateIssue(ctx context.Context, owner, repo, title, body string, labels []string) (Issue, error) {
	in, _, err := c.api.Issues.Create(ctx, owner, repo, &gh.IssueRequest{
		Title:  gh.Ptr(title),
		Body:   gh.Ptr(body),
		Labels: &labels,
	})
	if err != nil {
		return Issue{}, fmt.Errorf("create issue %s/%s: %w", owner, repo, err)
	}
	return toIssue(in), nil
}

func (c *client) SetIssueState(ctx context.Context, owner, repo string, number int, state string) error {
	_, _, err := c.api.Issues.Edit(ctx, owner, repo, number, &gh.IssueRequest{
		State: gh.Ptr(state),
	})
	if err != nil {
		return fmt.Errorf("set issue state %s/%s#%d: %w", owner, repo, number, err)
	}
	return nil
}
