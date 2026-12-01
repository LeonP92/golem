package tester

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/leonp92/golem/internal/agentenv"
)

var deniedEnvExact = map[string]bool{
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true,
	"http_proxy": true, "https_proxy": true, "all_proxy": true, "no_proxy": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true, "CURL_CA_BUNDLE": true,
	"REQUESTS_CA_BUNDLE": true,
}

var deniedEnvPrefixes = []string{
	"ANTHROPIC_", "CLAUDE_", "AWS_", "GOOGLE_", "CLOUD_ML_", "VERTEX_",
	"GITHUB_", "GH_", "CODEX_", "OPENAI_", "OPENCODE_",
}

func Env() []string {
	var out []string
	for _, kv := range agentenv.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if deniedEnvExact[name] {
			continue
		}
		denied := false
		for _, p := range deniedEnvPrefixes {
			if strings.HasPrefix(name, p) {
				denied = true
				break
			}
		}
		if !denied {
			out = append(out, kv)
		}
	}
	return out
}

// Decision: scenarios run inside a network namespace when the host can create
// one, making no network a property of the process; networkIsolated reports
// which happened.
func Command(ctx context.Context, dir, name string, args ...string) (cmd *exec.Cmd, networkIsolated bool) {
	argv := append([]string{name}, args...)
	if unshare, ok := netnsUnshare(); ok {
		argv = append([]string{unshare, "--net", "--"}, argv...)
		networkIsolated = true
	}
	cmd = exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = Env()
	agentenv.DropPrivileges(cmd)
	ownGroup(cmd)
	cmd.WaitDelay = 5 * time.Second
	return cmd, networkIsolated
}

func Run(cmd *exec.Cmd) ([]byte, int) {
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	killGroup(cmd)
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		err = nil
	}
	exit := 0
	if err != nil {
		exit = -1
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exit = ee.ExitCode()
		}
	}
	return out.Bytes(), exit
}

var (
	netnsOnce   sync.Once
	netnsPath   string
	netnsUsable bool
)

func netnsUnshare() (string, bool) {
	netnsOnce.Do(func() {
		path, err := exec.LookPath("unshare")
		if err != nil {
			return
		}
		probe := exec.Command(path, "--net", "--", "true")
		probe.Env = Env()
		agentenv.DropPrivileges(probe)
		if probe.Run() != nil {
			return
		}
		netnsPath, netnsUsable = path, true
	})
	return netnsPath, netnsUsable
}
