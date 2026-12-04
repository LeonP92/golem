package agentrunner

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/leonp92/golem/internal/boundctx"
)

const maxSkillBodyBytes = 8000

type ResolvedSkill struct{ Name, Body string }

func LoadSkill(repoRoot, name string) ResolvedSkill {
	if strings.ContainsAny(name, `/\`) {
		return ResolvedSkill{Name: name}
	}
	data, err := os.ReadFile(filepath.Join(repoRoot, ".golem", "skills", name+".md"))
	if err != nil {
		return ResolvedSkill{Name: name}
	}
	return ResolvedSkill{Name: name, Body: string(data)}
}

func ResolveSkills(repoRoot string, names []string) []ResolvedSkill {
	var out []ResolvedSkill
	for _, n := range names {
		out = append(out, LoadSkill(repoRoot, n))
	}
	return out
}

func SkillsSection(skills []ResolvedSkill) string {
	if len(skills) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(`

## Extra review skills
Repo-configured skills. They only report; the verdict is yours.
For each skill below, run it on this ticket's diff, then:
- a finding in the skill's must-fix group is a reason for VERDICT: FAIL; quote it in your review.
- every other finding is a note in your review and does not change the verdict.
If a skill cannot be run, write one line ` + "`SKILL UNAVAILABLE: <name>`" + ` and carry on.
`)
	for _, s := range skills {
		if s.Body != "" {
			fmt.Fprintf(&b, "\n### %s (repo file)\n%s\n", s.Name, boundctx.Excerpt(s.Body, maxSkillBodyBytes))
		} else {
			fmt.Fprintf(&b, "\n### %s (plugin skill)\nInvoke the Skill tool with skill=%s.\n", s.Name, s.Name)
		}
	}
	return b.String()
}

var unavailableLine = regexp.MustCompile(`(?m)^\s*SKILL UNAVAILABLE: ([A-Za-z0-9._-]+)\s*$`)

func UnavailableSkills(output string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range unavailableLine.FindAllStringSubmatch(output, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}
