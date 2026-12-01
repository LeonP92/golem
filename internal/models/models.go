package models

import (
	"regexp"
	"strings"
)

type Stage string

type Tier string

const (
	StageBrainstorm    Stage = "brainstorm"
	StagePlan          Stage = "plan"
	StageImplement     Stage = "implement"
	StageRevise        Stage = "revise"
	StageValidate      Stage = "validate"
	StageObserve       Stage = "observe"
	StageReview        Stage = "review"
	StagePRDescription Stage = "pr-description"
	StageGraph         Stage = "graph"
	StageTest          Stage = "test"
	// Decision: no default tier: a catalog or selection naming no model skips
	// it, and an orchestrator that predates the stage would reject a catalog
	// that gave it one.
	StageQA Stage = "qa"
	// Decision: planning shapes every ticket downstream, so it defaults to
	// the large tier.
	StageEpicPlan Stage = "epic-plan"
	StageDiagnose Stage = "diagnose"
)

var Stages = []Stage{
	StageBrainstorm, StagePlan, StageImplement, StageRevise, StageValidate,
	StageObserve, StageReview, StagePRDescription, StageGraph, StageTest, StageQA, StageEpicPlan, StageDiagnose,
}

func isStage(s string) bool {
	for _, st := range Stages {
		if string(st) == s {
			return true
		}
	}
	return false
}

const DefaultKey = "default"

type Model struct {
	ID    string `json:"id"    yaml:"id"`
	Label string `json:"label" yaml:"label"`
	Tier  Tier   `json:"tier"  yaml:"tier"`
}

type Catalog struct {
	SupportsSelection bool           `json:"supports_selection" yaml:"supports_selection"`
	Tiers             []Tier         `json:"tiers"              yaml:"tiers"`
	Models            []Model        `json:"models"             yaml:"models"`
	StageDefaults     map[Stage]Tier `json:"stage_defaults"     yaml:"stage_defaults"`
}

type Selections map[string]string

const tierPrefix = "tier:"

func TierRef(v string) (Tier, bool) {
	if !strings.HasPrefix(v, tierPrefix) {
		return "", false
	}
	t := Tier(strings.TrimPrefix(v, tierPrefix))
	return t, t != ""
}

func TierValue(t Tier) string { return tierPrefix + string(t) }

var modelIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*$`)

// Decision: "/" is allowed for provider-qualified ids; it cannot start a
// flag, escape an argv element or glob-expand because adapters never pass
// model ids through a shell.
func ValidModelID(id string) bool { return modelIDRE.MatchString(id) }
