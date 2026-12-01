package config

import (
	"fmt"
	"os"
	"time"

	"github.com/leonp92/golem/internal/agentrunner"
	"github.com/leonp92/golem/internal/orchestrator/urlnorm"
	"gopkg.in/yaml.v3"
)

type RepoConfig struct {
	Path                 string        `yaml:"path"`
	WorktreeSetup        []string      `yaml:"worktree_setup"`
	SetupTimeout         time.Duration `yaml:"setup_timeout"`
	Remote               string        `yaml:"remote"`
	NormalizedRemote     string        `yaml:"-"`
	AutoRetry            *bool         `yaml:"auto_retry"`
	AttentionFixAttempts *int          `yaml:"attention_fix_attempts"`
}

type Config struct {
	Orchestrator  string                     `yaml:"orchestrator"`
	APIKey        string                     `yaml:"api_key"`
	Name          string                     `yaml:"name"`
	Repos         []RepoConfig               `yaml:"repos"`
	NoPush        bool                       `yaml:"no_push"`
	MaxConcurrent int                        `yaml:"max_concurrent"`
	Backend       *agentrunner.BackendConfig `yaml:"backend"`
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	for i := range cfg.Repos {
		if cfg.Repos[i].SetupTimeout < 0 {
			return nil, fmt.Errorf("repos[%d].setup_timeout must not be negative", i)
		}
		if n := cfg.Repos[i].AttentionFixAttempts; n != nil && *n < 1 {
			return nil, fmt.Errorf("repos[%d].attention_fix_attempts must be positive", i)
		}
		cfg.Repos[i].NormalizedRemote = urlnorm.Normalize(cfg.Repos[i].Remote)
	}
	if env := os.Getenv("GOLEM_BACKEND"); env != "" {
		if cfg.Backend == nil {
			cfg.Backend = &agentrunner.BackendConfig{Adapter: env}
		} else if cfg.Backend.Adapter == "" {
			cfg.Backend.Adapter = env
		} else if cfg.Backend.Adapter != env {
			return nil, fmt.Errorf("backend: GOLEM_BACKEND=%q conflicts with configured adapter %q: "+
				"align them, or drop the block's adapter and let the environment select", env, cfg.Backend.Adapter)
		}
	}
	b := agentrunner.ResolveBackend(cfg.Backend)
	if err := b.Validate(); err != nil {
		return nil, fmt.Errorf("backend: %w", err)
	}
	cfg.Backend = &b
	if key := os.Getenv("GOLEM_SHEM_API_KEY"); key != "" {
		cfg.APIKey = key
	}
	if name := os.Getenv("GOLEM_SHEM_NAME"); name != "" {
		cfg.Name = name
	}
	return &cfg, nil
}

func (c *Config) AttentionPolicy(remote string) (bool, int) {
	for _, r := range c.Repos {
		if r.NormalizedRemote == remote {
			max := 3
			if r.AttentionFixAttempts != nil {
				max = *r.AttentionFixAttempts
			}
			return r.AutoRetry == nil || *r.AutoRetry, max
		}
	}
	return false, 3
}
