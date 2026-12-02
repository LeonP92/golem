package config

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type TLSConfig struct {
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
}

type CSPConfig struct {
	Mode string `yaml:"mode"`
}

type GitHubConfig struct {
	TokenEnv           string `yaml:"token_env"`
	DefaultLabel       string `yaml:"default_label"`
	PollInterval       string `yaml:"poll_interval"`
	DrainInterval      string `yaml:"drain_interval"`
	ManualSyncCooldown string `yaml:"manual_sync_cooldown"`
	APIBase            string `yaml:"api_base"`
	PRFixAttempts      int    `yaml:"pr_fix_attempts"`
	PRMonitorInterval  string `yaml:"pr_monitor_interval"`
}

const (
	defaultPollInterval       = 15 * time.Minute
	defaultDrainInterval      = 20 * time.Second
	defaultManualSyncCooldown = time.Minute
	defaultPRMonitorInterval  = 2 * time.Minute
	defaultTokenEnv           = "GOLEM_GITHUB_TOKEN"
	defaultPRFixAttemptsEnv   = "GOLEM_PR_FIX_ATTEMPTS"
	defaultPRFixAttempts      = 3
	defaultLabelEnv           = "GOLEM_GITHUB_LABEL"
	defaultTriggerLabel       = "golem"
	defaultCSPMode            = "enforce"
)

func (g GitHubConfig) TriggerLabel() string {
	if env := strings.TrimSpace(os.Getenv(defaultLabelEnv)); env != "" {
		return env
	}
	if g.DefaultLabel != "" {
		return g.DefaultLabel
	}
	return defaultTriggerLabel
}

const UnlimitedPRFixAttempts = -1

// Decision: a cap is not optional: each attempt is a full agent run, push and
// CI cycle, and an unfixable failure repeats identically; any other negative
// falls back so a typo cannot remove the bound.
func (g GitHubConfig) MaxPRFixAttempts() int {
	return resolveAttempts(os.Getenv(defaultPRFixAttemptsEnv), g.PRFixAttempts)
}

const defaultFixAttemptsEnv = "GOLEM_FIX_ATTEMPTS"

func MaxFixAttempts() int {
	return resolveAttempts(os.Getenv(defaultFixAttemptsEnv), 0)
}

func resolveAttempts(env string, yamlVal int) int {
	if raw := strings.TrimSpace(env); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && (n >= 0 || n == UnlimitedPRFixAttempts) {
			return n
		}
	}
	if yamlVal > 0 || yamlVal == UnlimitedPRFixAttempts {
		return yamlVal
	}
	return defaultPRFixAttempts
}

func (g GitHubConfig) PollIntervalDuration() time.Duration {
	return parseDurationOr("github.poll_interval", g.PollInterval, defaultPollInterval)
}

func (g GitHubConfig) DrainIntervalDuration() time.Duration {
	return parseDurationOr("github.drain_interval", g.DrainInterval, defaultDrainInterval)
}

func (g GitHubConfig) PRMonitorIntervalDuration() time.Duration {
	return parseDurationOr("github.pr_monitor_interval", g.PRMonitorInterval, defaultPRMonitorInterval)
}

func (g GitHubConfig) ManualSyncCooldownDuration() time.Duration {
	return parseDurationOr("github.manual_sync_cooldown", g.ManualSyncCooldown, defaultManualSyncCooldown)
}

func parseDurationOr(name, raw string, fallback time.Duration) time.Duration {
	if raw == "" {
		return fallback
	}
	d, problem := parseDuration(name, raw, fallback)
	if problem != "" {
		return fallback
	}
	return d
}

func parseDuration(name, raw string, fallback time.Duration) (time.Duration, string) {
	if raw == "" {
		return fallback, ""
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return fallback, fmt.Sprintf("config: %s: invalid duration %q (%v) — using default %v",
			name, raw, err, fallback)
	}
	if d <= 0 {
		return fallback, fmt.Sprintf("config: %s: duration %q must be positive — using default %v",
			name, raw, fallback)
	}
	return d, ""
}

func reportBadDurations(g GitHubConfig) {
	for _, d := range []struct {
		name     string
		raw      string
		fallback time.Duration
	}{
		{"github.poll_interval", g.PollInterval, defaultPollInterval},
		{"github.drain_interval", g.DrainInterval, defaultDrainInterval},
		{"github.manual_sync_cooldown", g.ManualSyncCooldown, defaultManualSyncCooldown},
	} {
		if _, problem := parseDuration(d.name, d.raw, d.fallback); problem != "" {
			log.Print(problem)
		}
	}
}

type Config struct {
	Port          int              `yaml:"port"`
	DBPath        string           `yaml:"db_path"`
	SessionSecret string           `yaml:"session_secret"`
	BaseURL       string           `yaml:"base_url"`
	TLS           TLSConfig        `yaml:"tls"`
	GitHub        GitHubConfig     `yaml:"github"`
	CSP           CSPConfig        `yaml:"csp"`
	Supervisor    SupervisorConfig `yaml:"supervisor"`
}

type SupervisorConfig struct {
	UsageLimitMaxWait string            `yaml:"usage_limit_max_wait"`
	LimitBackoff      []string          `yaml:"limit_backoff"`
	LimitBackoffMax   string            `yaml:"limit_backoff_max"`
	Failover          map[string]string `yaml:"failover"`
	FailoverAfter     string            `yaml:"failover_after"`
}

func (c SupervisorConfig) Durations() (maxWait time.Duration, backoff []time.Duration, total time.Duration) {
	maxWait = parseDurationOr("supervisor.usage_limit_max_wait", c.UsageLimitMaxWait, 0)
	total = parseDurationOr("supervisor.limit_backoff_max", c.LimitBackoffMax, 0)
	for _, raw := range c.LimitBackoff {
		d := parseDurationOr("supervisor.limit_backoff", raw, 0)
		if d == 0 {
			return maxWait, nil, total
		}
		backoff = append(backoff, d)
	}
	return maxWait, backoff, total
}

func (c SupervisorConfig) FailoverAfterDuration() time.Duration {
	return parseDurationOr("supervisor.failover_after", c.FailoverAfter, 0)
}

const defaultPortEnv = "GOLEM_PORT"

const defaultPort = 8080

func (c Config) ListenPort() int {
	if p, ok := validPort(strings.TrimSpace(os.Getenv(defaultPortEnv))); ok {
		return p
	}
	if c.Port > 0 && c.Port <= 65535 {
		return c.Port
	}
	return defaultPort
}

func validPort(raw string) (int, bool) {
	if raw == "" {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 || n > 65535 {
		return 0, false
	}
	return n, true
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
	if cfg.GitHub.TokenEnv == "" {
		cfg.GitHub.TokenEnv = defaultTokenEnv
	}
	reportBadDurations(cfg.GitHub)
	switch cfg.CSP.Mode {
	case "":
		cfg.CSP.Mode = defaultCSPMode
	case "enforce", "report-only", "off":
	default:
		log.Printf("config: csp.mode: invalid value %q (must be enforce, report-only, or off) — using default %q",
			cfg.CSP.Mode, defaultCSPMode)
		cfg.CSP.Mode = defaultCSPMode
	}
	return &cfg, nil
}
