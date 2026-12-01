package worker

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/leonp92/golem/internal/shem/client"
)

var approvalPollInterval = 3 * time.Second

type approvalAPI interface {
	GetPendingApproval(ticketID string) (*client.PendingInput, error)
	PostApprovalRequest(ticketID, prompt string) (uint, error)
	GetApproval(ticketID string, inputID uint) (*client.PendingInput, error)
}

type approvalOutcome int

const (
	approvalGranted approvalOutcome = iota
	approvalChanges
	// Decision: approvalGone: the request vanished, which is what a requeue does to a
	// ticket's human inputs. The shem no longer owns the ticket.
	approvalGone
)

// Decision: transient orchestrator errors are retried; only a cancellation or
// an answer that is neither approved nor changes_requested ends the wait, and
// an unrecognised answer is an error, not a pass, so the gate opens only on
// an explicit approval.
func awaitApproval(ctx context.Context, c approvalAPI, ticketID string, inputID uint) (approvalOutcome, error) {
	t := time.NewTicker(approvalPollInterval)
	defer t.Stop()
	for {
		in, err := c.GetApproval(ticketID, inputID)
		switch {
		case err != nil:
			log.Printf("executor: poll approval %d for %s: %v", inputID, ticketID, err)
		case in == nil:
			return approvalGone, nil
		case in.ResolvedAt != nil:
			resp := ""
			if in.Response != nil {
				resp = *in.Response
			}
			switch resp {
			case "approved":
				return approvalGranted, nil
			case "changes_requested":
				return approvalChanges, nil
			default:
				return 0, fmt.Errorf("approval %d resolved with unexpected response %q", inputID, resp)
			}
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-t.C:
		}
	}
}

// Decision: in automatic mode run's own validation is the gate; in manual
// mode validation runs first, then a human must approve; changes_requested
// reruns the phase and consumes feedback; a restart with a request open goes
// straight back to waiting rather than re-running.
func gatedPhase(ctx context.Context, c approvalAPI, ticketID string, manual bool,
	prompt string, status func(string), run func() error) (approvalOutcome, error) {
	for {
		var id uint
		if manual {
			// Decision: A failed check must not read as "nothing open": rerunning the
			// phase would post a second request beside the open one.
			p, err := c.GetPendingApproval(ticketID)
			if err != nil {
				return 0, fmt.Errorf("check for an open approval: %w", err)
			}
			if p != nil {
				id = p.ID
			}
		}
		if id == 0 {
			if err := run(); err != nil {
				return 0, err
			}
			if !manual {
				return approvalGranted, nil
			}
			var err error
			if id, err = c.PostApprovalRequest(ticketID, prompt); err != nil {
				// Decision: Never fall through as approved: a gate that cannot be
				// raised must fail the ticket, not open it.
				return 0, fmt.Errorf("request approval: %w", err)
			}
		}
		status("Waiting for human approval…")
		out, err := awaitApproval(ctx, c, ticketID, id)
		if err != nil {
			return 0, err
		}
		if out == approvalChanges {
			status("Changes requested — running this phase again")
			continue
		}
		if out == approvalGranted {
			status("Approved by a human — continuing")
		}
		return out, nil
	}
}
