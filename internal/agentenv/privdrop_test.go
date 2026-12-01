package agentenv

import (
	"os/exec"
	"testing"
)

// Decision: overrideEnv stops the dropped process inheriting root's identity;
// HOME matters most since /root is unwritable for the agent.
func TestOverrideEnv(t *testing.T) {
	in := []string{"PATH=/usr/bin", "HOME=/root", "USER=root", "LANG=C"}
	out := overrideEnv(in, map[string]string{
		"HOME": "/home/golem-agent", "USER": "golem-agent", "LOGNAME": "golem-agent",
	})

	got := map[string]string{}
	for _, kv := range out {
		k, v, _ := cutEnv(kv)
		if _, dup := got[k]; dup {
			t.Errorf("%s appears twice; the last one wins in exec and it may not be ours", k)
		}
		got[k] = v
	}
	for k, want := range map[string]string{
		"HOME": "/home/golem-agent", "USER": "golem-agent",
		"LOGNAME": "golem-agent",
		"PATH":    "/usr/bin", "LANG": "C",
	} {
		if got[k] != want {
			t.Errorf("%s = %q, want %q", k, got[k], want)
		}
	}
}

// Decision: outside a container there is no account to drop to;
// DropPrivileges must leave the command alone since a Credential would fail
// with EPERM.
func TestDropPrivileges_NoAccountIsANoOp(t *testing.T) {
	t.Setenv(UserEnv, "")
	agentOnce = onceReset()
	agentAcct = nil

	cmd := exec.Command("true")
	cmd.Env = []string{"HOME=/root"}
	DropPrivileges(cmd)

	if hasCredential(cmd) {
		t.Error("DropPrivileges set a Credential with no agent account configured; " +
			"the exec would fail with EPERM wherever this is not root")
	}
	if len(cmd.Env) != 1 || cmd.Env[0] != "HOME=/root" {
		t.Errorf("environment was rewritten with no account configured: %v", cmd.Env)
	}
}

func TestEnsureOwnership_NoAccountIsANoOp(t *testing.T) {
	t.Setenv(UserEnv, "")
	agentOnce = onceReset()
	agentAcct = nil

	if err := EnsureOwnership(t.TempDir()); err != nil {
		t.Errorf("EnsureOwnership with no account = %v, want nil", err)
	}
	if err := EnsureOwnership(""); err != nil {
		t.Errorf("EnsureOwnership(\"\") = %v, want nil", err)
	}
}
