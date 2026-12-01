package worker

import (
	"fmt"

	"github.com/leonp92/golem/internal/shem/client"
)

func PostCheckpointWithRetry(c *client.Client, ticketID string, phase, sha string, maxAttempts int) error {
	checkpointClient := *c
	checkpointClient.RetryAttempts = maxAttempts

	if err := checkpointClient.PostCheckpoint(ticketID, phase, sha); err != nil {
		return fmt.Errorf("checkpoint exhausted retries: %w", err)
	}
	return nil
}
