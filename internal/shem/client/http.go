package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/leonp92/golem/internal/evidence"
	"github.com/leonp92/golem/internal/models"
	"github.com/leonp92/golem/internal/orchestrator/db"
)

var ErrNotAvailable = errors.New("ticket not available")

var ErrNotOwner = errors.New("ticket not owned by this shem")

type EpicVerdictPayload struct {
	EpicNodeKey string `json:"epic_node_key"`
	HeadSHA     string `json:"head_sha"`
	BaseSHA     string `json:"base_sha"`
	Verdict     string `json:"verdict"`
	Scenarios   string `json:"scenarios"`
	Evidence    string `json:"evidence"`
	Backend     string `json:"backend"`
}

type LogPayload struct {
	EntryType string `json:"entry_type"`
	FromRole  string `json:"from_role"`
	ToRole    string `json:"to_role"`
	Message   string `json:"message"`
	Model     string `json:"model"`
	Backend   string `json:"backend"`
}

// Decision: there is deliberately no Title field: the title is already
// composed into Description, which the approval hash covers and every prompt
// builder interpolates; decoding it separately would read like a second path
// from issue text to an agent prompt that the approval hash does not cover.
type ClaimResponse struct {
	TicketID        string            `json:"ticket_id"`
	Branch          string            `json:"branch"`
	BaseBranch      string            `json:"base_branch"`
	RepoRemote      string            `json:"repo_remote"`
	Description     string            `json:"description"`
	CheckpointPhase *string           `json:"checkpoint_phase"`
	CheckpointSHA   *string           `json:"checkpoint_sha"`
	RetryPhase      string            `json:"retry_phase,omitempty"`
	LogEntries      []db.LogEntry     `json:"log_entries"`
	Backend         string            `json:"backend"`
	Models          map[string]string `json:"models"`
	ManualApproval  bool              `json:"manual_approval"`
	TesterRequired  bool              `json:"tester_required"`
	VerifyDisabled  bool              `json:"verify_disabled"`
	// Decision: AskDecisions and DecisionGuidance: how agents treat open questions;
	// AskDecisions false (also from an orchestrator that predates it) is
	// autonomous.
	AskDecisions     bool       `json:"ask_decisions"`
	DecisionGuidance string     `json:"decision_guidance"`
	Epic             *EpicClaim `json:"epic,omitempty"`
}

type EpicClaim struct {
	EpicID             string   `json:"epic_id"`
	NodeKey            string   `json:"node_key"`
	BaseFallback       string   `json:"base_fallback"`
	TesterRequired     bool     `json:"tester_required"`
	AcceptanceCommands []string `json:"acceptance_commands,omitempty"`
}

type PendingInput struct {
	ID         uint       `json:"id"`
	TicketID   string     `json:"ticket_id"`
	Kind       string     `json:"kind"`
	Prompt     string     `json:"prompt"`
	CreatedAt  time.Time  `json:"created_at"`
	Response   *string    `json:"response"`
	ResolvedAt *time.Time `json:"resolved_at"`
}

type Client struct {
	baseURL       string
	apiKey        string
	name          string
	http          *http.Client
	RetryInitial  time.Duration
	RetryFactor   float64
	RetryMax      time.Duration
	RetryAttempts int
}

func New(baseURL, apiKey, name string) *Client {
	return &Client{
		baseURL:       baseURL,
		apiKey:        apiKey,
		name:          name,
		http:          &http.Client{Timeout: 30 * time.Second},
		RetryInitial:  time.Second,
		RetryFactor:   2.0,
		RetryMax:      60 * time.Second,
		RetryAttempts: 10,
	}
}

func (c *Client) do(method, path string, body any) (*http.Response, error) {
	delay := c.RetryInitial
	var lastErr error

	for attempt := 0; attempt <= c.RetryAttempts; attempt++ {
		var bodyReader io.Reader
		if body != nil {
			data, err := json.Marshal(body)
			if err != nil {
				return nil, err
			}
			bodyReader = bytes.NewReader(data)
		}

		req, err := http.NewRequest(method, c.baseURL+path, bodyReader)
		if err != nil {
			return nil, err
		}

		req.Header.Set("Authorization", "Bearer "+c.apiKey)
		req.Header.Set("X-Shem-Name", c.name)
		req.Header.Set("Content-Type", "application/json")

		resp, err := c.http.Do(req)
		if err == nil && resp.StatusCode < 500 {
			return resp, nil
		}
		if resp != nil {
			_ = resp.Body.Close()
		}

		lastErr = err
		if attempt < c.RetryAttempts {
			time.Sleep(delay)
			delay = time.Duration(float64(delay) * c.RetryFactor)
			if delay > c.RetryMax {
				delay = c.RetryMax
			}
		}
	}

	if lastErr != nil {
		return nil, fmt.Errorf("exhausted retries for %s %s: %w", method, path, lastErr)
	}
	return nil, fmt.Errorf("exhausted retries for %s %s", method, path)
}

func (c *Client) Register(name string, repos []string, backend string, catalog models.Catalog) (uint, error) {
	body := map[string]any{
		"supports_epics": true,
		"name":           name,
		"repos":          repos,
		"backend": map[string]any{
			"name":    backend,
			"catalog": catalog,
		},
	}
	resp, err := c.do("PUT", "/api/shems/me", body)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	// Decision: An invalid catalog is refused with plain text, not JSON.
	if err := statusError(resp); err != nil {
		return 0, err
	}

	var result map[string]uint
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return 0, err
	}

	id, ok := result["shem_id"]
	if !ok {
		return 0, errors.New("missing shem_id in response")
	}
	return id, nil
}

func (c *Client) Deregister() error {
	resp, err := c.do("DELETE", "/api/shems/me", nil)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

type AssignedTicket struct {
	TicketID   string `json:"ticket_id"`
	Phase      string `json:"phase"`
	RepoRemote string `json:"repo_remote"`
	// Decision: Branch and the epic coordinates let a restarted shem re-run the
	// integration lane for a child it finished but never merged.
	Branch            string `json:"branch,omitempty"`
	EpicID            string `json:"epic_id,omitempty"`
	EpicNodeKey       string `json:"epic_node_key,omitempty"`
	EpicIntegratedSHA string `json:"epic_integrated_sha,omitempty"`
}

func (c *Client) GetAssigned() ([]AssignedTicket, error) {
	resp, err := c.do("GET", "/api/tickets/assigned", nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	var results []AssignedTicket
	if err := json.NewDecoder(resp.Body).Decode(&results); err != nil {
		return nil, err
	}
	return results, nil
}

func (c *Client) GetResumable() ([]*ClaimResponse, error) {
	resp, err := c.do("GET", "/api/tickets/resumable", nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	var results []*ClaimResponse
	if err := json.NewDecoder(resp.Body).Decode(&results); err != nil {
		return nil, err
	}
	return results, nil
}

func (c *Client) ClaimTicket(id string) (*ClaimResponse, error) {
	resp, err := c.do("POST", fmt.Sprintf("/api/tickets/%s/claim", id), nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusConflict {
		return nil, ErrNotAvailable
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	var result ClaimResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *Client) ClaimRevision(id string) (*ClaimResponse, error) {
	resp, err := c.do("POST", fmt.Sprintf("/api/tickets/%s/revise-claim", id), nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusConflict {
		return nil, ErrNotAvailable
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	var result ClaimResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return &result, nil
}

type IntegrationGate struct {
	LeaseID        string `json:"lease_id"`
	Outcome        string `json:"outcome"`
	TargetRef      string `json:"target_ref"`
	ExpiresAt      string `json:"expires_at"`
	RetryAfterSecs int    `json:"retry_after_secs"`
	Reason         string `json:"reason"`
	MergeSHA       string `json:"merge_sha"`
}

func (c *Client) CheckIntegrationGate(epicID, nodeKey, headSHA string) (*IntegrationGate, error) {
	resp, err := c.do("POST", fmt.Sprintf("/api/epics/%s/nodes/%s/integrate-check", epicID, nodeKey),
		map[string]string{"head_sha": headSHA})
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	var g IntegrationGate
	if err := json.NewDecoder(resp.Body).Decode(&g); err != nil {
		return nil, err
	}
	return &g, nil
}

type IntegrationResult struct {
	LocalOnly bool   `json:"local_only,omitempty"`
	LeaseID   string `json:"lease_id"`
	HeadSHA   string `json:"head_sha"`
	Status    string `json:"status"`
	MergeSHA  string `json:"merge_sha,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

func (c *Client) PostIntegrationResult(epicID, nodeKey string, r IntegrationResult) error {
	resp, err := c.do("POST", fmt.Sprintf("/api/epics/%s/nodes/%s/integrate-result", epicID, nodeKey), r)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return ErrNotOwner
	}
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	return nil
}

func (c *Client) PostPhase(ticketID string, phase string) error {
	body := map[string]string{"phase": phase}
	resp, err := c.do("PATCH", fmt.Sprintf("/api/tickets/%s/phase", ticketID), body)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return ErrNotOwner
	}
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	return nil
}

// Decision: prBody may be empty: the orchestrator falls back to a minimal
// body rather than withholding the pull request, because the branch is pushed
// and the work is done.
func (c *Client) PostBranchPushed(ticketID, prBody string) error {
	var payload any
	if prBody != "" {
		payload = map[string]string{"pr_body": prBody}
	}
	resp, err := c.do("POST", fmt.Sprintf("/api/tickets/%s/branch-pushed", ticketID), payload)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return ErrNotOwner
	}
	return nil
}

func (c *Client) PostCheckpoint(ticketID string, phase, sha string) error {
	body := map[string]string{
		"checkpoint_phase": phase,
		"checkpoint_sha":   sha,
	}
	resp, err := c.do("PATCH", fmt.Sprintf("/api/tickets/%s/checkpoint", ticketID), body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	// Decision: The checkpoint endpoint answers a non-owner with 404 ("not found or
	// not owner"); 409 is the convention the other ownership-scoped writes
	// use, so both mean the same here.
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusConflict {
		return ErrNotOwner
	}
	return statusError(resp)
}

func (c *Client) PostLog(ticketID string, p LogPayload) (uint, error) {
	p.Message = evidence.Clean(p.Message)
	resp, err := c.do("POST", fmt.Sprintf("/api/tickets/%s/log", ticketID), p)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	// Decision: Refusals are plain text. Decoding one as JSON reported
	// "invalid character 'i' in literal true" — the "ti" of "ticket not
	// owned" — instead of the refusal itself.
	if resp.StatusCode == http.StatusConflict {
		return 0, ErrNotOwner
	}
	if err := statusError(resp); err != nil {
		return 0, err
	}

	var result map[string]uint
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return 0, err
	}

	seqNum, ok := result["sequence_num"]
	if !ok {
		return 0, errors.New("missing sequence_num in response")
	}
	return seqNum, nil
}

func (c *Client) GetReaped() ([]string, error) {
	resp, err := c.do("GET", "/api/tickets/reaped", nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := statusError(resp); err != nil {
		return nil, err
	}
	var results []struct {
		TicketID string `json:"ticket_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&results); err != nil {
		return nil, err
	}
	ids := make([]string, len(results))
	for i, r := range results {
		ids[i] = r.TicketID
	}
	return ids, nil
}

func (c *Client) Reclaim(ticketID string) error {
	resp, err := c.do("POST", fmt.Sprintf("/api/tickets/%s/reclaim", ticketID), nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusConflict {
		return ErrNotAvailable
	}
	return statusError(resp)
}

func statusError(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("unexpected status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
}

func (c *Client) PostDocumentFile(ticketID string, entryType, fromRole, filePath string) (uint, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return 0, err
	}
	body := strings.NewReader(evidence.Clean(string(data)))

	url := fmt.Sprintf("%s/api/tickets/%s/log/document", c.baseURL, ticketID)
	req, err := http.NewRequest("POST", url, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("X-Shem-Name", c.name)
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("X-Entry-Type", entryType)
	req.Header.Set("X-From-Role", fromRole)

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("document upload failed (%d): %s", resp.StatusCode, body)
	}

	var result map[string]uint
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return 0, err
	}
	seqNum, ok := result["sequence_num"]
	if !ok {
		return 0, errors.New("missing sequence_num in response")
	}
	return seqNum, nil
}

func (c *Client) GetPendingInput(ticketID string) (*PendingInput, error) {
	return c.firstHumanInput(ticketID, "", false)
}

func (c *Client) PostApprovalRequest(ticketID string, prompt string) (uint, error) {
	body := map[string]any{"kind": "approval", "prompt": prompt}
	resp, err := c.do("POST", fmt.Sprintf("/api/tickets/%s/human-inputs", ticketID), body)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	var created PendingInput
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		return 0, err
	}
	return created.ID, nil
}

func (c *Client) GetApproval(ticketID string, inputID uint) (*PendingInput, error) {
	resp, err := c.do("GET", fmt.Sprintf("/api/tickets/%s/human-inputs?kind=approval", ticketID), nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	var inputs []PendingInput
	if err := json.NewDecoder(resp.Body).Decode(&inputs); err != nil {
		return nil, err
	}
	for i := range inputs {
		if inputs[i].ID == inputID {
			return &inputs[i], nil
		}
	}
	return nil, nil
}

func (c *Client) GetPendingApproval(ticketID string) (*PendingInput, error) {
	return c.firstHumanInput(ticketID, "approval", false)
}

func (c *Client) GetPendingFeedback(ticketID string) (*PendingInput, error) {
	return c.firstHumanInput(ticketID, "feedback", false)
}

func (c *Client) AckInput(ticketID string, inputID uint) error {
	body := map[string]string{"response": "acknowledged"}
	resp, err := c.do("PATCH", fmt.Sprintf("/api/tickets/%s/human-inputs/%d", ticketID, inputID), body)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

func (c *Client) firstHumanInput(ticketID string, kind string, includeResolved bool) (*PendingInput, error) {
	path := fmt.Sprintf("/api/tickets/%s/human-inputs", ticketID)
	sep := "?"
	if kind != "" {
		path += sep + "kind=" + kind
		sep = "&"
	}
	if !includeResolved {
		path += sep + "resolved=false"
	}

	resp, err := c.do("GET", path, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	var inputs []PendingInput
	if err := json.NewDecoder(resp.Body).Decode(&inputs); err != nil {
		return nil, err
	}
	if len(inputs) == 0 {
		return nil, nil
	}
	return &inputs[0], nil
}

func (c *Client) GetAvailable(repo string) (*string, error) {
	path := "/api/tickets/available"
	if repo != "" {
		path += "?repo=" + repo
	}

	resp, err := c.do("GET", path, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	var tickets []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&tickets); err != nil {
		return nil, err
	}

	if len(tickets) == 0 {
		return nil, nil
	}

	idVal, ok := tickets[0]["id"]
	if !ok {
		return nil, errors.New("missing id in ticket")
	}

	id, ok := idVal.(string)
	if !ok {
		return nil, fmt.Errorf("unexpected ID type: %T", idVal)
	}

	return &id, nil
}

type GraphBuildResult struct {
	RepoRemote string `json:"repo_remote"`
	Error      string `json:"error,omitempty"`
}

func (c *Client) PostGraphBuildResult(repoRemote, buildErr string) error {
	resp, err := c.do("POST", "/api/github/graph-build-result", GraphBuildResult{
		RepoRemote: repoRemote,
		Error:      buildErr,
	})
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("post graph build result: unexpected status %d", resp.StatusCode)
	}
	return nil
}

// Decision: the lane still matches the head SHA before it merges, so a
// verdict here is evidence, never an order.
func (c *Client) PostEpicVerdict(epicID string, v EpicVerdictPayload) error {
	v.Scenarios = evidence.Clean(v.Scenarios)
	v.Evidence = evidence.Clean(v.Evidence)
	resp, err := c.do("POST", fmt.Sprintf("/api/epics/%s/verdicts", epicID), v)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return statusError(resp)
}

type TicketVerdictPayload struct {
	HeadSHA   string `json:"head_sha"`
	BaseSHA   string `json:"base_sha"`
	Verdict   string `json:"verdict"`
	Scenarios string `json:"scenarios"`
	Evidence  string `json:"evidence"`
	Backend   string `json:"backend"`
}

// Decision: PostTicketVerdict records the tester stage's structured verdict for a
// standalone ticket. It is evidence on the ticket, never an order.
func (c *Client) PostTicketVerdict(ticketID string, v TicketVerdictPayload) error {
	v.Scenarios = evidence.Clean(v.Scenarios)
	v.Evidence = evidence.Clean(v.Evidence)
	resp, err := c.do("POST", fmt.Sprintf("/api/tickets/%s/tester-verdict", ticketID), v)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return statusError(resp)
}

type PlanJob struct {
	ID      string `json:"id"`
	EpicID  string `json:"epic_id"`
	Status  string `json:"status"`
	Attempt int    `json:"attempt"`
}

type PlanJobClaim struct {
	Job          PlanJob `json:"job"`
	EpicTitle    string  `json:"epic_title"`
	SpecMarkdown string  `json:"spec_markdown"`
	RepoRemote   string  `json:"repo_remote"`
	BranchTarget string  `json:"branch_target"`
}

func (c *Client) GetAvailablePlanJob(repo string) (*PlanJob, error) {
	path := "/api/epics/plan-jobs/available"
	if repo != "" {
		path += "?repo=" + repo
	}
	resp, err := c.do("GET", path, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp)
	}
	var jobs []PlanJob
	if err := json.NewDecoder(resp.Body).Decode(&jobs); err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return nil, nil
	}
	return &jobs[0], nil
}

// Decision: ErrPlanJobNotClaimable mirrors the ticket claim's ErrNotAvailable: losing
// the claim race is routine, not an error worth logging.
var ErrPlanJobNotClaimable = errors.New("plan job not claimable")

func (c *Client) ClaimPlanJob(id string) (*PlanJobClaim, error) {
	resp, err := c.do("POST", "/api/epics/plan-jobs/"+id+"/claim", nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusConflict {
		return nil, ErrPlanJobNotClaimable
	}
	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp)
	}
	var claim PlanJobClaim
	if err := json.NewDecoder(resp.Body).Decode(&claim); err != nil {
		return nil, err
	}
	return &claim, nil
}

func (c *Client) PostPlanJobProgress(id, tail string, newAttempt bool) error {
	tail = evidence.Clean(tail)
	resp, err := c.do("POST", "/api/epics/plan-jobs/"+id+"/progress",
		map[string]any{"log_tail": tail, "new_attempt": newAttempt})
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		return statusError(resp)
	}
	return nil
}

func (c *Client) PostPlanJobResult(id, draftJSON, runErr string) error {
	runErr = evidence.Clean(runErr)
	resp, err := c.do("POST", "/api/epics/plan-jobs/"+id+"/result",
		map[string]any{"draft_json": draftJSON, "error": runErr})
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		return statusError(resp)
	}
	return nil
}
