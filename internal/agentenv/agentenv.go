package agentenv

import (
	"log"
	"os"
	"sort"
	"strings"
)

// Decision: the agent subprocess runs with an allow-listed environment, not
// Golem's own, so a prompt injection cannot reach Golem's credentials (e.g.
// GOLEM_GITHUB_TOKEN); what Golem itself reads is denied before the
// GOLEM_AGENT_ENV escape hatch.
const (
	golemNamespace = "GOLEM_"
	passthroughVar = "GOLEM_AGENT_ENV"
)

var golemOwnedNames = map[string]bool{
	"ORCHESTRATOR_DB": true,
}

var envNames = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true,
	"PWD": true, "TMPDIR": true, "TMP": true, "TEMP": true, "TERM": true,
	"TZ": true, "LANG": true, "LANGUAGE": true, "CI": true,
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
	"ANTHROPIC_", "CLAUDE_", "AWS_", "GOOGLE_", "CLOUD_ML_", "VERTEX_",
	"CODEX_", "OPENCODE_", "OPENAI_",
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
