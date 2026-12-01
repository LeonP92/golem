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

// Decision: durations are strings parsed by time.ParseDuration; an empty or
// unparseable value falls back to the documented default rather than failing
// startup.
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
	// Decision: duplicated rather than imported to keep config free of a
	// dependency on the sync engine; ghsync's
	// TestDefaultTriggerLabelMatchesConfig pins them equal.
	defaultTriggerLabel = "golem"
	defaultCSPMode      = "enforce"
)

// Decision: the environment wins because in a Docker deployment
// orchestrator.yaml is bind-mounted read-only and .env is the file an
// operator edits; not a secret, so read directly. A DEFAULT, not an override:
// it seeds the Label when a repository is first registered, and a saved
// per-repo label is never rewritten from the environment.
func (g GitHubConfig) TriggerLabel() string {
	if env := strings.TrimSpace(os.Getenv(defaultLabelEnv)); env != "" {
		return env
	}
	if g.DefaultLabel != "" {
		return g.DefaultLabel
	}
	return defaultTriggerLabel
}

// Decision: negative so no real cap can be mistaken for it, and callers test
// max >= 0 rather than a magic number.
const UnlimitedPRFixAttempts = -1

// Decision: a cap is not optional: each attempt is a full agent run, a push
// and a CI cycle, and an unfixable failure repeats identically, so without a
// bound it is an unending, costly loop. Zero is a real setting (never
// attempt, report and wait), so this does not use the 0 means default
// shorthand. -1 is unlimited and safe against the obvious runaway because the
// monitor will not dispatch twice for the same head commit, but it does not
// bound an agent producing different useless commits, so it is opt-in. Every
// other negative falls back: a typo in the one setting whose job is to bound
// cost must not remove the bound.
func (g GitHubConfig) MaxPRFixAttempts() int {
	return resolveAttempts(os.Getenv(defaultPRFixAttemptsEnv), g.PRFixAttempts)
}

// Decision: defaultFixAttemptsEnv bounds the same kind of loop outside the GitHub
// add-on: an epic child whose integration keeps failing (a merge conflict
// the agent cannot clear) goes back to revising at most this many times
// before the ticket parks for a human.
const defaultFixAttemptsEnv = "GOLEM_FIX_ATTEMPTS"

// Decision: see MaxPRFixAttempts for why a cap is not optional, why zero
// means never attempt and why -1 is the only unlimited.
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

// Decision: independent of the ingest interval: ingest polls a mostly idle
// external system, while the drain reacts to local events and must stay
// prompt for retry backoff to mean anything.
func (g GitHubConfig) DrainIntervalDuration() time.Duration {
	return parseDurationOr("github.drain_interval", g.DrainInterval, defaultDrainInterval)
}

// Decision: its own interval rather than the drain ticker: the monitor spends
// two API calls PER OPEN PULL REQUEST per pass, so at the drain rate a
// handful of pull requests would burn the hourly rate limit; and a pull
// request sitting red with nobody told is worse than an issue being noticed
// late.
func (g GitHubConfig) PRMonitorIntervalDuration() time.Duration {
	return parseDurationOr("github.pr_monitor_interval", g.PRMonitorInterval, defaultPRMonitorInterval)
}

func (g GitHubConfig) ManualSyncCooldownDuration() time.Duration {
	return parseDurationOr("github.manual_sync_cooldown", g.ManualSyncCooldown, defaultManualSyncCooldown)
}

// Decision: does NOT log: Load reports every bad value once, eagerly
// (reportBadDurations), so these accessors are safe to call anywhere; logging
// per call announced a typo once per call site, and not at all when the
// subsystem never started.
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

// Decision: parseDuration returns the parsed duration and, when the value is unusable,
// the operator-facing complaint about it. An empty raw is the documented way
// to ask for the default and is never a complaint.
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

// Decision: called from Load unconditionally: a configuration typo is a
// startup fact, not a fact about whichever subsystem reads it later; nothing
// here changes a value.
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

// Decision: SupervisorConfig sets the caps on the supervisor's usage-limit waits. Empty
// or unusable values take the defaults.
type SupervisorConfig struct {
	UsageLimitMaxWait string   `yaml:"usage_limit_max_wait"`
	LimitBackoff      []string `yaml:"limit_backoff"`
	LimitBackoffMax   string   `yaml:"limit_backoff_max"`
	// Decision: applies to local:// repositories, where both shems must run
	// on one host with the same repo path, and to tickets pinned to the
	// source backend; a ticket moves once.
	Failover      map[string]string `yaml:"failover"`
	FailoverAfter string            `yaml:"failover_after"`
}

// Decision: Durations resolves the three caps: max wait, backoff steps and total backoff
// budget. A zero or empty result tells the caller to use its own default.
func (c SupervisorConfig) Durations() (maxWait time.Duration, backoff []time.Duration, total time.Duration) {
	maxWait = parseDurationOr("supervisor.usage_limit_max_wait", c.UsageLimitMaxWait, 0)
	total = parseDurationOr("supervisor.limit_backoff_max", c.LimitBackoffMax, 0)
	for _, raw := range c.LimitBackoff {
		d := parseDurationOr("supervisor.limit_backoff", raw, 0)
		if d == 0 {
			return maxWait, nil, total // Decision: one bad step discards the schedule, not the others
		}
		backoff = append(backoff, d)
	}
	return maxWait, backoff, total
}

func (c SupervisorConfig) FailoverAfterDuration() time.Duration {
	return parseDurationOr("supervisor.failover_after", c.FailoverAfter, 0)
}

// Decision: defaultPortEnv is read by ListenPort. Not a secret, so it is read
// directly rather than through a token_env-style indirection, exactly as
// defaultLabelEnv is.
const defaultPortEnv = "GOLEM_PORT"

const defaultPort = 8080

// Decision: the environment wins because in the Docker stack
// orchestrator.yaml is bind-mounted read-only so .env is the only file an
// operator can edit. A value that cannot be listened on is ignored: port 0
// would make net/http listen on a random free port nothing else knows about,
// so falling back is louder.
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
