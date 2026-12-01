package deploy

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Decision: only the service environment blocks are parsed, so unrelated
// compose changes cannot break this test.
type composeFile struct {
	Services map[string]struct {
		Environment []string `yaml:"environment"`
		EnvFile     any      `yaml:"env_file"`
	} `yaml:"services"`
}

func repoFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

func envValue(env []string, name string) (string, bool) {
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok && k == name {
			return v, true
		}
	}
	return "", false
}

// Decision: refuses a service with an env_file, which would deliver every
// .env secret and satisfy checks for the wrong reason.
func service(t *testing.T, compose composeFile, name string) []string {
	t.Helper()
	svc, ok := compose.Services[name]
	if !ok {
		t.Fatalf("docker-compose.yml has no %q service", name)
	}
	if svc.EnvFile != nil {
		t.Fatalf("service %q gained an env_file; revisit this test before relying on it", name)
	}
	return svc.Environment
}

func parseCompose(t *testing.T) composeFile {
	t.Helper()
	var compose composeFile
	if err := yaml.Unmarshal([]byte(repoFile(t, "docker-compose.yml")), &compose); err != nil {
		t.Fatalf("parse docker-compose.yml: %v", err)
	}
	return compose
}

// Decision: the orchestrator gets GOLEM_GITHUB_TOKEN; the shem gets a push
// credential only through a second, separate variable, set when no_push is
// turned off. The container-side name stays GOLEM_GITHUB_TOKEN so the
// entrypoint's credential helper is unchanged.
func TestComposeDeliversEachGitHubCredentialOnlyWhereItIsUsed(t *testing.T) {
	compose := parseCompose(t)

	t.Run("orchestrator", func(t *testing.T) {
		env := service(t, compose, "orchestrator")
		value, ok := envValue(env, "GOLEM_GITHUB_TOKEN")
		if !ok {
			t.Fatalf("the orchestrator does not receive GOLEM_GITHUB_TOKEN, but it reads it via "+
				"config.github.token_env to poll issues and drain the write outbox.\nenvironment: %v", env)
		}
		if !strings.Contains(value, "${GOLEM_GITHUB_TOKEN") {
			t.Fatalf("the orchestrator sets GOLEM_GITHUB_TOKEN to %q; it must interpolate from .env", value)
		}
	})

	t.Run("shem", func(t *testing.T) {
		env := service(t, compose, "shem")
		value, ok := envValue(env, "GOLEM_GITHUB_TOKEN")
		if !ok {
			t.Fatalf("the shem no longer receives GOLEM_GITHUB_TOKEN at all; "+
				"deploy/shem-entrypoint.sh reads exactly that name to install the push "+
				"credential, so no_push: false can no longer open a pull request.\nenvironment: %v", env)
		}
		if strings.Contains(value, "${GOLEM_GITHUB_TOKEN") {
			t.Fatalf("the shem is handed the orchestrator's GOLEM_GITHUB_TOKEN (%q). "+
				"That ships a repo-write PAT into the container that runs the agent, on a "+
				"default configuration (no_push: true) that cannot use it. It must come from "+
				"a separate opt-in variable.", value)
		}
		if !strings.Contains(value, "${GOLEM_SHEM_GITHUB_TOKEN") {
			t.Fatalf("the shem's GOLEM_GITHUB_TOKEN is %q; it must interpolate from "+
				"GOLEM_SHEM_GITHUB_TOKEN, the opt-in push credential", value)
		}
		if !strings.Contains(value, ":-}") {
			t.Fatalf("the shem's GOLEM_GITHUB_TOKEN is %q; it must default to empty so an "+
				"operator who has not opted in ships no credential", value)
		}
	})
}

func TestEnvExampleDocumentsBothGitHubTokens(t *testing.T) {
	env := repoFile(t, ".env.example")
	for _, name := range []string{"GOLEM_GITHUB_TOKEN", "GOLEM_SHEM_GITHUB_TOKEN"} {
		t.Run(name, func(t *testing.T) {
			for _, line := range strings.Split(env, "\n") {
				line = strings.TrimSpace(line)
				line = strings.TrimPrefix(line, "# ")
				if strings.HasPrefix(line, name+"=") {
					return
				}
			}
			t.Fatalf(".env.example no longer declares %s, but docker-compose.yml interpolates it", name)
		})
	}
}

type shemRepoPaths struct {
	Services map[string]struct {
		Volumes []string `yaml:"volumes"`
	} `yaml:"services"`
	Volumes map[string]any `yaml:"volumes"`
}

type shemConfig struct {
	Repos []struct {
		Path   string `yaml:"path"`
		Remote string `yaml:"remote"`
	} `yaml:"repos"`
}

// Decision: every shem repo must resolve to a mount, otherwise its checkout,
// .golem state and worktrees vanish on container recreate with no visible
// failure.
func TestEveryShemRepoHasAMount(t *testing.T) {
	var compose shemRepoPaths
	if err := yaml.Unmarshal([]byte(repoFile(t, "docker-compose.yml")), &compose); err != nil {
		t.Fatalf("parse docker-compose.yml: %v", err)
	}
	var cfg shemConfig
	if err := yaml.Unmarshal([]byte(repoFile(t, "deploy/shem.yaml")), &cfg); err != nil {
		t.Fatalf("parse deploy/shem.yaml: %v", err)
	}
	if len(cfg.Repos) == 0 {
		t.Fatal("deploy/shem.yaml declares no repos; this test would pass vacuously")
	}

	var targets []string
	for _, v := range compose.Services["shem"].Volumes {
		parts := strings.Split(v, ":")
		if len(parts) < 2 {
			continue
		}
		targets = append(targets, parts[1])
		// Decision: A named volume must also be declared, or compose refuses to start.
		if !strings.HasPrefix(parts[0], ".") && !strings.HasPrefix(parts[0], "/") &&
			!strings.HasPrefix(parts[0], "$") {
			if _, ok := compose.Volumes[parts[0]]; !ok {
				t.Errorf("shem mounts named volume %q, which is not declared under volumes:", parts[0])
			}
		}
	}

	for _, repo := range cfg.Repos {
		covered := false
		for _, target := range targets {
			if repo.Path == target || strings.HasPrefix(repo.Path, strings.TrimSuffix(target, "/")+"/") {
				covered = true
				break
			}
		}
		if !covered {
			t.Errorf("shem.yaml repo %q (%s) is under no mount in docker-compose.yml: "+
				"its checkout would live in the container's writable layer and be lost "+
				"on the next recreate. Mount a volume at /repos or at that path.",
				repo.Path, repo.Remote)
		}
	}
}

// Decision: init is a compose tri-state (absent inherits the daemon default),
// so a pointer tells not-set from false.
type shemInit struct {
	Services map[string]struct {
		Build struct {
			Target string `yaml:"target"`
		} `yaml:"build"`
		Init *bool `yaml:"init"`
	} `yaml:"services"`
}

// Decision: every shem-image service needs an init process: golem-shem is PID
// 1 and orphaned agent children pile up as zombies until PID exhaustion.
// Checked by build target so extra shems are covered.
func TestShemServicesRunUnderAnInit(t *testing.T) {
	var compose shemInit
	if err := yaml.Unmarshal([]byte(repoFile(t, "docker-compose.yml")), &compose); err != nil {
		t.Fatalf("parse docker-compose.yml: %v", err)
	}

	checked := 0
	for name, svc := range compose.Services {
		if svc.Build.Target != "shem" {
			continue
		}
		// Decision: repo-init only borrows git and spawns no agent tree.
		if name == "repo-init" {
			continue
		}
		checked++
		if svc.Init == nil || !*svc.Init {
			t.Errorf("service %q builds the shem image but does not set init: true; "+
				"golem-shem would be PID 1 and would not reap the agent's orphaned "+
				"grandchildren, leaking zombies until the container hits its PID limit", name)
		}
	}
	if checked == 0 {
		t.Fatal("no service builds target shem; this test would pass vacuously")
	}
}

type portsFile struct {
	Services map[string]struct {
		Ports       []string `yaml:"ports"`
		Environment []string `yaml:"environment"`
		Healthcheck struct {
			Test []string `yaml:"test"`
		} `yaml:"healthcheck"`
	} `yaml:"services"`
}

// Decision: only the published host port is settable; the internal port,
// healthcheck and shem URL stay fixed. Passing GOLEM_PORT into the
// orchestrator would move its listener away from the healthcheck port.
func TestOrchestratorPortIsConfigurableWithoutMovingTheInternalPort(t *testing.T) {
	var compose portsFile
	if err := yaml.Unmarshal([]byte(repoFile(t, "docker-compose.yml")), &compose); err != nil {
		t.Fatalf("parse docker-compose.yml: %v", err)
	}
	orch, ok := compose.Services["orchestrator"]
	if !ok {
		t.Fatal("no orchestrator service in docker-compose.yml")
	}
	if len(orch.Ports) != 1 {
		t.Fatalf("orchestrator publishes %d port mappings, want exactly 1: %v", len(orch.Ports), orch.Ports)
	}

	// Decision: Split on the LAST colon: the host side is "${GOLEM_PORT:-8080}", which
	// contains a colon of its own inside the shell default syntax.
	idx := strings.LastIndex(orch.Ports[0], ":")
	if idx < 0 {
		t.Fatalf("port mapping %q is not host:container", orch.Ports[0])
	}
	host, container := orch.Ports[0][:idx], orch.Ports[0][idx+1:]
	if !strings.Contains(host, "${GOLEM_PORT") {
		t.Errorf("the published host port is %q, which no environment variable can move; "+
			"an operator already running something on that port cannot start the stack", host)
	}
	if !strings.Contains(host, ":-8080") {
		t.Errorf("host port %q has no 8080 default; an operator with no GOLEM_PORT set "+
			"would get an empty mapping", host)
	}
	if container != "8080" {
		t.Errorf("container side of the mapping is %q, want 8080", container)
	}

	if v, ok := envValue(orch.Environment, "GOLEM_PORT"); ok {
		t.Errorf("GOLEM_PORT=%q is passed into the orchestrator container; it would listen "+
			"on that port while the healthcheck and the shem still use %s", v, container)
	}

	// Decision: The healthcheck probes from inside the container, so it must use the
	// internal port, not the published one.
	probe := strings.Join(orch.Healthcheck.Test, " ")
	if probe == "" {
		t.Fatal("orchestrator has no healthcheck")
	}
	if !strings.Contains(probe, "localhost:"+container) {
		t.Errorf("healthcheck %q does not probe localhost:%s; it will report the container "+
			"unhealthy forever and compose will never start the shem", probe, container)
	}

	// Decision: And the shem reaches the orchestrator over the container network, so
	// it must agree on the same internal port.
	shemYAML := repoFile(t, "deploy/shem.yaml")
	if !strings.Contains(shemYAML, "http://orchestrator:"+container) {
		t.Errorf("deploy/shem.yaml does not point at orchestrator:%s; the shem would never "+
			"connect", container)
	}
}

// Decision: the list is derived from the config package's constants so a
// newly added setting is covered; a setting not wired into compose is
// silently dropped.
func TestOrchestratorReceivesEveryEnvSettingItReads(t *testing.T) {
	src := repoFile(t, "internal/orchestrator/config/config.go")
	names := regexp.MustCompile(`"(GOLEM_[A-Z_]+)"`).FindAllStringSubmatch(src, -1)
	if len(names) == 0 {
		t.Fatal("no GOLEM_* env names found in config.go; this test would pass vacuously")
	}

	var compose portsFile
	if err := yaml.Unmarshal([]byte(repoFile(t, "docker-compose.yml")), &compose); err != nil {
		t.Fatalf("parse docker-compose.yml: %v", err)
	}
	env := compose.Services["orchestrator"].Environment

	// Decision: GOLEM_PORT is the one deliberate omission: it moves the PUBLISHED
	// port only, and passing it in would move the container's listener away
	// from the port the healthcheck and the shem both use. That exception
	// is pinned by its own test.
	exempt := map[string]bool{"GOLEM_PORT": true}

	seen := map[string]bool{}
	for _, m := range names {
		name := m[1]
		if exempt[name] || seen[name] {
			continue
		}
		seen[name] = true
		if _, ok := envValue(env, name); !ok {
			t.Errorf("config.go reads %s but docker-compose.yml never passes it to the "+
				"orchestrator; in the container it is unset and the setting silently "+
				"does nothing", name)
		}
	}
}
