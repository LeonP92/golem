package config

import (
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

type GateConfig struct {
	Commands          []string `yaml:"commands"`
	EnvironmentChecks []string `yaml:"environment_checks"`
}

type PolicyConfig struct {
	AllowNetwork      []string `yaml:"allow_network"`
	AllowWorktreeOnly bool     `yaml:"allow_worktree_only"`
}

type GraphConfig struct {
	IgnorePatterns  []string `yaml:"ignore_patterns"`
	MaxFileSizeKB   int      `yaml:"max_file_size_kb"`
	ExtraExtensions []string `yaml:"extra_extensions"`
}

// Decision: exactly one GitHub writer per repo: orchestrator-managed repos
// have Write false, or the CLI and orchestrator post duplicate comments and
// fight over labels.
type GitHubConfig struct {
	Repo  string `yaml:"repo"`
	Label string `yaml:"label"`
	Write bool   `yaml:"write"`
}

type Config struct {
	Backend           string            `yaml:"backend"`
	Gate              GateConfig        `yaml:"gate"`
	ToolPolicy        PolicyConfig      `yaml:"tool_policy"`
	AskAndWaitTimeout map[string]string `yaml:"ask_and_wait_timeout"`
	RoleModels        map[string]string `yaml:"role_models"`
	Graph             GraphConfig       `yaml:"graph"`
	GitHub            GitHubConfig      `yaml:"github"`
	Review            ReviewConfig      `yaml:"review"`
	QA                QAConfig          `yaml:"qa"`
}

type QAConfig struct {
	Enabled     bool `yaml:"enabled"`
	AfterReview bool `yaml:"after_review"`
}

const DefaultReviewMaxDiffBytes = 400_000

type ReviewConfig struct {
	MaxDiffBytes int `yaml:"max_diff_bytes"`
}

func (c *Config) ReviewMaxDiffBytes() int {
	if c.Review.MaxDiffBytes > 0 {
		return c.Review.MaxDiffBytes
	}
	return DefaultReviewMaxDiffBytes
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg := Config{ToolPolicy: PolicyConfig{AllowWorktreeOnly: true}}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	if cfg.Backend == "" {
		return nil, fmt.Errorf("%s: backend is required", path)
	}
	if cfg.GitHub.Label == "" {
		cfg.GitHub.Label = "golem"
	}
	return &cfg, nil
}

func (c *Config) AskAndWaitTimeoutFor(backend string) (time.Duration, error) {
	raw, ok := c.AskAndWaitTimeout[backend]
	if !ok {
		return 0, fmt.Errorf("no ask_and_wait_timeout configured for backend %q", backend)
	}
	return time.ParseDuration(raw)
}
