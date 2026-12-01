package agentenv

import (
	"log"
	"os"
	"sort"
	"strings"
)

// Decision: the agent subprocess runs with an allow-listed environment, not
// Golem's own, so a successful prompt injection does not hold Golem's
// credentials (e.g. the repo-write GOLEM_GITHUB_TOKEN). Everything Golem
// itself reads is denied absolutely, before the GOLEM_AGENT_ENV escape hatch
// is consulted; TestAgentEnvStripsEveryVariableGolemItselfReads keeps that
// true. Golem's own commands (ticket advance, git push) keep the full
// environment.
const (
	golemNamespace = "GOLEM_"
	passthroughVar = "GOLEM_AGENT_ENV"
)

// Decision: golemOwnedNames are the variables Golem reads that do not carry the
// GOLEM_ prefix. Keep in step with TestAgentEnvStripsEveryVariableGolemItselfReads,
// which will fail if a new one appears.
var golemOwnedNames = map[string]bool{
	"ORCHESTRATOR_DB": true,
}

var envNames = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true,
	"PWD": true, "TMPDIR": true, "TMP": true, "TEMP": true, "TERM": true,
	"TZ": true, "LANG": true, "LANGUAGE": true, "CI": true,
	// Decision: Egress and trust roots, without which every network call fails behind
	// a corporate proxy or a private CA.
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true,
	"http_proxy": true, "https_proxy": true, "all_proxy": true, "no_proxy": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true, "CURL_CA_BUNDLE": true,
	"REQUESTS_CA_BUNDLE": true,
	"LD_LIBRARY_PATH":    true, "DYLD_LIBRARY_PATH": true, "PKG_CONFIG_PATH": true,
	"CC": true, "CXX": true, "CFLAGS": true, "CXXFLAGS": true, "LDFLAGS": true,
	"MAKEFLAGS": true,
	"GOROOT":    true, "GOPATH": true, "GOBIN": true, "GOCACHE": true, "GOMODCACHE": true,
	"GOFLAGS": true, "GOPROXY": true, "GOPRIVATE": true, "GOSUMDB": true,
	"GONOSUMDB": true, "GOTOOLCHAIN": true, "GOOS": true, "GOARCH": true,
	"CGO_ENABLED": true,
	"VIRTUAL_ENV": true, "PYTHONPATH": true, "PYTHONHOME": true,
	"JAVA_HOME": true, "ANDROID_HOME": true, "ANDROID_SDK_ROOT": true,
}

var envPrefixes = []string{
	"LC_", "XDG_",
	// Decision: The agent's own model credentials and configuration. AWS_ and GOOGLE_
	// are here because Claude Code reaches Bedrock and Vertex through them;
	// on a host that uses neither, they are worth unsetting.
	"ANTHROPIC_", "CLAUDE_", "AWS_", "GOOGLE_", "CLOUD_ML_", "VERTEX_",
	// Decision: Codex CLI (CODEX_API_KEY, CODEX_HOME), OpenCode (OPENCODE_CONFIG and
	// friends), and the OpenAI SDK-style variables both of them read
	// (OPENAI_API_KEY, OPENAI_BASE_URL). Without these a codex or opencode
	// backend had its credentials silently stripped from the agent's
	// environment even when the operator set them.
	"CODEX_", "OPENCODE_", "OPENAI_",
	// Decision: Git identity and behaviour. Note that the shem's push credential is
	// NOT here: deploy/shem-entrypoint.sh installs a helper that expands
	// GOLEM_GITHUB_TOKEN at use time, and that name is denied above, so the
	// helper works for Golem's own `git push` and yields nothing for the
	// agent's.
	"GIT_",
	"NODE_", "NPM_", "npm_config_", "YARN_", "PNPM_",
	"PIP_", "POETRY_", "CONDA_", "PYENV_", "RBENV_", "NVM_", "SDKMAN_",
	"CARGO_", "RUSTUP_", "RUST_", "MAVEN_", "GRADLE_", "DOTNET_", "NUGET_",
	"GEM_", "BUNDLE_",
}

func Filter(parent []string) []string {
	extra := passthroughNames(parent)
	out := make([]string, 0, len(parent))
	for _, kv := range parent {
		name, _, ok := strings.Cut(kv, "=")
		if !ok || name == "" {
			// Decision: os.Environ() does not produce these, but a caller can, and
			// guessing at what a separator-less entry meant is worse than
			// dropping it.
			continue
		}
		if denied(name) {
			continue
		}
		if envNames[name] || extra[name] || hasAllowedPrefix(name) {
			out = append(out, kv)
		}
	}
	return out
}

func denied(name string) bool {
	return strings.HasPrefix(name, golemNamespace) || golemOwnedNames[name]
}

func hasAllowedPrefix(name string) bool {
	for _, p := range envPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// Decision: passthroughNames reads the operator's GOLEM_AGENT_ENV list out of parent.
// A name in Golem's own namespace is refused and said so out loud, because an
// operator who wrote it there is expecting it to arrive.
func passthroughNames(parent []string) map[string]bool {
	names := map[string]bool{}
	for _, kv := range parent {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || name != passthroughVar {
			continue
		}
		for _, n := range strings.Split(value, ",") {
			n = strings.TrimSpace(n)
			if n == "" {
				continue
			}
			if denied(n) {
				log.Printf("shem: %s lists %q, which is golem's own configuration and is never passed to an agent; ignoring it",
					passthroughVar, n)
				continue
			}
			names[n] = true
		}
	}
	return names
}

func Environ() []string { return Filter(os.Environ()) }

// Decision: GolemCLIEnviron is for a trusted nested Golem CLI, not an agent process.
// The CLI may run a gate, which filters its own child environment again. Keep
// the operator's allow-list policy across that boundary so explicitly allowed
// build/test variables survive the second filter; Filter still strips the
// policy itself before any agent or gate command runs.
func GolemCLIEnviron() []string { return FilterForGolemCLI(os.Environ()) }

func FilterForGolemCLI(parent []string) []string {
	out := Filter(parent)
	for _, kv := range parent {
		name, value, ok := strings.Cut(kv, "=")
		if ok && name == passthroughVar && strings.TrimSpace(value) != "" {
			return append(out, kv)
		}
	}
	return out
}

// Decision: FilterPairs returns operator-declared variables as KEY=VALUE pairs, minus
// golem's own. The allow-list does not apply: the operator named them.
func FilterPairs(m map[string]string) []string {
	pairs := make([]string, 0, len(m))
	for k, v := range m {
		if k == "" || IsGolemOwned(k) {
			continue
		}
		pairs = append(pairs, k+"="+v)
	}
	sort.Strings(pairs)
	return pairs
}

func IsGolemOwned(name string) bool { return denied(name) }
