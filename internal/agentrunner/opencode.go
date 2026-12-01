package agentrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/leonp92/golem/internal/evidence"
	"github.com/leonp92/golem/internal/models"
)

type OpenCode struct{ opts Options }

func init() {
	Register("opencode", func(o Options) Adapter { return OpenCode{opts: o} })
}

func (o OpenCode) Name() string { return "opencode" }

func (o OpenCode) ReservedArgs() []string {
	return []string{"run", "--model", "-m", "--agent", "--format"}
}

func (o OpenCode) argv(model string) ([]string, error) {
	cmd := o.opts.Command
	if cmd == "" {
		cmd = "opencode"
	}
	args := []string{cmd, "run"}
	if model != "" {
		if !models.ValidModelID(model) {
			return nil, fmt.Errorf("invalid model id %q", model)
		}
		args = append(args, "--model", model)
	}
	return append(args, o.opts.ExtraArgs...), nil
}

var opencodeBashAllow = []string{
	"git *",
	"golem *", "./golem *", "./golem.exe *",
	"go *",
	"python3 *", "python *", "pip *", "pip3 *",
	"npm *", "npx *", "node *",
	"cargo *", "rustc *", "mvn *", "gradle *", "make *",
	"ls *", "cat *", "echo *", "mkdir *", "cp *", "mv *", "rm *",
	"touch *", "chmod *", "find *", "grep *", "sed *", "awk *",
}

type jsonField struct {
	Key   string
	Value json.RawMessage
}

func orderedObject(raw []byte) ([]jsonField, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, fmt.Errorf("not a JSON object")
	}
	var out []jsonField
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out = setField(out, tok.(string), v)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("trailing data after JSON object")
	}
	return out, nil
}

func setField(fields []jsonField, key string, v json.RawMessage) []jsonField {
	for i := range fields {
		if fields[i].Key == key {
			fields[i].Value = v
			return fields
		}
	}
	return append(fields, jsonField{key, v})
}

func getField(fields []jsonField, key string) (json.RawMessage, bool) {
	for _, f := range fields {
		if f.Key == key {
			return f.Value, true
		}
	}
	return nil, false
}

func encodeObject(fields []jsonField) json.RawMessage {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := marshalJSON(f.Key)
		b.Write(k)
		b.WriteByte(':')
		b.Write(f.Value)
	}
	b.WriteByte('}')
	return b.Bytes()
}

func jsonString(s string) json.RawMessage {
	out, _ := marshalJSON(s)
	return out
}

// Decision: opencode applies the last matching rule, so rule order is
// load-bearing: golem's catch-all and allows, the operator's entries, then
// golem's denies.
func mergeOpenCodePermission(existing json.RawMessage) (json.RawMessage, error) {
	var perm []jsonField
	if len(existing) > 0 {
		var err error
		if perm, err = orderedObject(existing); err != nil {
			return nil, fmt.Errorf("permission: %w", err)
		}
	}
	bash := []jsonField{{"*", jsonString("deny")}}
	for _, g := range opencodeBashAllow {
		bash = setField(bash, g, jsonString("allow"))
	}
	if v, ok := getField(perm, "bash"); ok {
		var s string
		if json.Unmarshal(v, &s) == nil {
			bash = setField(bash, "*", v)
		} else {
			ops, err := orderedObject(v)
			if err != nil {
				return nil, fmt.Errorf("permission.bash: %w", err)
			}
			for _, f := range ops {
				bash = setField(bash, f.Key, f.Value)
			}
		}
	}
	for _, g := range bashDeny {
		for i := range bash {
			if bash[i].Key == g {
				bash = append(bash[:i], bash[i+1:]...)
				break
			}
		}
		bash = append(bash, jsonField{g, jsonString("deny")})
	}
	perm = setField(perm, "bash", encodeObject(bash))
	for _, d := range []jsonField{
		{"edit", jsonString("allow")}, {"webfetch", jsonString("deny")},
		{"external_directory", jsonString("deny")}, {"doom_loop", jsonString("deny")},
	} {
		if _, ok := getField(perm, d.Key); !ok {
			perm = append(perm, d)
		}
	}
	return encodeObject(perm), nil
}

func opencodePermissionJSON() json.RawMessage {
	out, _ := mergeOpenCodePermission(nil)
	return out
}

func writeOpenCodeConfig(dir string) error {
	configPath := filepath.Join(dir, "opencode.json")
	existing, err := os.ReadFile(configPath) //nolint:gosec // path inside the worked repo
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	existing = bytes.TrimPrefix(existing, []byte("\xef\xbb\xbf"))
	var top []jsonField
	if len(bytes.TrimSpace(existing)) > 0 {
		if top, err = orderedObject(existing); err != nil {
			log.Printf("agentrunner: leaving %s alone (%v); golem's permission rules are not applied", configPath, err)
			return nil
		}
	}
	prev, _ := getField(top, "permission")
	perm, err := mergeOpenCodePermission(prev)
	if err != nil {
		log.Printf("agentrunner: leaving %s alone (%v); golem's permission rules are not applied", configPath, err)
		return nil
	}
	top = setField(top, "permission", perm)
	if _, ok := getField(top, "$schema"); !ok {
		top = append([]jsonField{{"$schema", jsonString("https://opencode.ai/config.json")}}, top...)
	}
	var out bytes.Buffer
	if err := json.Indent(&out, encodeObject(top), "", "  "); err != nil {
		return err
	}
	out.WriteByte('\n')
	if bytes.Equal(out.Bytes(), existing) {
		return nil
	}
	return os.WriteFile(configPath, out.Bytes(), 0o644) //nolint:gosec // not secret
}

const openCodeAgentFrontmatter = `---
description: Golem %s role
mode: subagent
---

`

func writeOpenCodeAgents(dir string, roleContent map[string]string) error {
	agentsDir := filepath.Join(dir, ".opencode", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		return err
	}
	for role, content := range roleContent {
		frontmatter := fmt.Sprintf(openCodeAgentFrontmatter, role)
		path := filepath.Join(agentsDir, "golem-"+role+".md")
		if err := os.WriteFile(path, []byte(frontmatter+content), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (o OpenCode) GenerateArtifacts(repoRoot string, roleContent map[string]string) error {
	if err := writeOpenCodeAgents(repoRoot, roleContent); err != nil {
		return err
	}
	return writeOpenCodeConfig(repoRoot)
}

func (o OpenCode) WorktreeSetup(worktreePath string) error {
	if err := writeOpenCodeConfig(worktreePath); err != nil {
		return err
	}
	skipWorktree(worktreePath, "opencode.json")
	return nil
}

func (o OpenCode) PrepareHost(repoPath string) error { return nil }

func (o OpenCode) RunAgent(ctx context.Context, role string, in Context, model string) (Result, error) {
	argv, err := o.argv(model)
	if err != nil {
		return Result{}, err
	}
	session, err := prepareTools(toolRoot(ctx, o.opts.RepoRoot), role == "diagnoser")
	if err != nil {
		return Result{}, err
	}
	defer session.close()
	policyEnv, err := session.openCodeEnv(openCodeContent(o.opts))
	if err != nil {
		return Result{}, err
	}
	cwd := o.opts.RepoRoot
	if session.noTools {
		cwd = session.root
	}
	cmd := agentCmd(ctx, o.opts, cwd, argv...)
	cmd.Env = append(cmd.Env, policyEnv...)
	in.SpillUnreadable = session.noTools
	cmd.Stdin = strings.NewReader(BuildPrompt(in))

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := runAgentCmd(cmd); err != nil {
		return Result{}, fmt.Errorf("opencode run failed for role %s: %w%s%s",
			role, err, labelled("stderr", evidence.Clean(stderr.String())), labelled("stdout", evidence.Clean(stdout.String())))
	}
	return Result{Output: evidence.Clean(stdout.String()), Model: model}, nil
}

func (o OpenCode) RunPhase(ctx context.Context, dir, prompt string, out io.Writer, model string) error {
	argv, err := o.argv(model)
	if err != nil {
		return err
	}
	session, err := prepareTools(toolRoot(ctx, dir), false)
	if err != nil {
		return err
	}
	defer session.close()
	policyEnv, err := session.openCodeEnv(openCodeContent(o.opts))
	if err != nil {
		return err
	}
	cmd := agentCmd(ctx, o.opts, dir, argv...)
	cmd.Env = append(cmd.Env, policyEnv...)
	if err := runCleaned(cmd, prompt, out); err != nil {
		return fmt.Errorf("%s: %w", strings.Join(argv, " "), err)
	}
	return nil
}
