package api

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/leonp92/golem/internal/models"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"gorm.io/gorm"
)

// Decision: hands a ticket whose backend is limited for a long time to a shem
// of the operator-named backend instead of waiting; its model choices become
// tier references so the new backend picks its own model of the same tier,
// and it resumes from the same checkpoint on the shared checkout. Moves a
// ticket only when a target backend is configured, the ticket has not moved
// before, the wait would last at least FailoverAfter, a shem of the target
// backend serving the repo is online and not limited, and the repo is
// local:// (both shems share the checkout on one host).
func (h *Handlers) failover(tx *gorm.DB, t *db.Ticket, reason string, resetAt *time.Time) (bool, error) {
	p := h.Wait.withDefaults()
	if t.AssignedShem == nil || len(p.Failover) == 0 || t.Migrations >= 1 || !strings.HasPrefix(t.RepoRemote, "local://") {
		return false, nil
	}
	if attentionFingerprint(reason) != t.AttentionFingerprint {
		return false, nil
	}
	now := time.Now()
	secondCheck := t.AttentionWaitKind == waitUsageLimit && t.AttentionWaitFingerprint == t.AttentionFingerprint && t.AttentionWaitChecks >= 1
	if long := (resetAt != nil && resetAt.Sub(now) >= p.FailoverAfter) || secondCheck; !long {
		return false, nil
	}
	var src db.Shem
	if err := tx.First(&src, "id = ?", *t.AssignedShem).Error; err != nil {
		return false, err
	}
	target := p.Failover[src.Backend]
	if target == "" || target == src.Backend {
		return false, nil
	}
	var candidates []db.Shem
	if err := tx.Where("backend = ? AND status = 'online' AND (limited_until IS NULL OR limited_until < ?)", target, now).Find(&candidates).Error; err != nil {
		return false, err
	}
	sel := tierSelections(src.ModelCatalog(), t.ModelSelections())
	var dst *db.Shem
	for i := range candidates {
		var repos []string
		if json.Unmarshal([]byte(candidates[i].Repos), &repos) == nil && slices.Contains(repos, t.RepoRemote) {
			dst = &candidates[i]
			break
		}
	}
	if dst == nil {
		return false, nil
	}
	phase := ""
	if t.CheckpointSHA != nil && strings.TrimSpace(*t.CheckpointSHA) != "" {
		phase = retryPhaseForTicket(*t)
	}
	selJSON, _ := json.Marshal(sel)
	updates := map[string]any{"phase": "unassigned", "assigned_shem": nil, "retry_phase": phase,
		"model_backend": target, "models": string(selJSON), "attention_token": "", "attention_lease_until": nil,
		"attention_eligible": false}
	for k, v := range resetAttention() {
		updates[k] = v
	}
	updates["migrations"] = 1 // Decision: a ticket moves once, so two backends cannot pass it back and forth
	if err := tx.Model(&db.Ticket{}).Where("id = ? AND assigned_shem = ? AND phase = 'needs-attention'", t.ID, *t.AssignedShem).Updates(updates).Error; err != nil {
		return false, err
	}
	// Decision: Hold the source shem now; its own report of the limit may arrive later.
	until := now.Add(p.LimitBackoff[0])
	if resetAt != nil {
		until = resetAt.Add(time.Minute)
	}
	if limit := now.Add(p.UsageLimitMax); until.After(limit) {
		until = limit
	}
	if err := tx.Model(&db.Shem{}).Where("id = ? AND (limited_until IS NULL OR limited_until < ?)", src.ID, until).Update("limited_until", until).Error; err != nil {
		return false, err
	}
	msg := fmt.Sprintf("Usage limit on %s shem %s: the ticket moves to a %s shem instead of waiting. It keeps its checkpoint; model choices carry over by tier. No attempt is spent.",
		src.Backend, src.Name, target)
	if err := appendLogTx(tx, t.ID, "STATUS", "supervisor", "", msg); err != nil {
		return false, err
	}
	var fresh db.Ticket
	if err := tx.First(&fresh, "id = ?", t.ID).Error; err != nil {
		return false, err
	}
	return true, enqueueGitHubPhase(tx, fresh, "unassigned", h.BaseURL)
}

// Decision: an id the source catalog does not know cannot be carried over, so
// it is dropped and the new backend uses its stage default; keeping it would
// make every shem refuse the ticket.
func tierSelections(src models.Catalog, sel models.Selections) models.Selections {
	out := models.Selections{}
	for stage, v := range sel {
		if _, isTier := models.TierRef(v); isTier {
			out[stage] = v
			continue
		}
		for _, m := range src.Models {
			if m.ID == v && m.Tier != "" {
				out[stage] = models.TierValue(m.Tier)
				break
			}
		}
	}
	return out
}
