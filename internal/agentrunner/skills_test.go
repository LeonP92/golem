package agentrunner

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSkillsSection(t *testing.T) {
	if got := SkillsSection(nil); got != "" {
		t.Fatalf("empty = %q", got)
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".golem", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".golem", "skills", "audit.md"), []byte("AUDIT BODY"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := SkillsSection(ResolveSkills(root, []string{"audit", "ponytail-review"}))
	for _, want := range []string{"### audit (repo file)\nAUDIT BODY", "### ponytail-review (plugin skill)", "skill=ponytail-review", "must-fix"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
}

func TestLoadSkillRejectsSeparator(t *testing.T) {
	if s := LoadSkill(t.TempDir(), "../x"); s.Body != "" {
		t.Fatalf("body = %q", s.Body)
	}
}

func TestUnavailableSkills(t *testing.T) {
	out := "x\nSKILL UNAVAILABLE: a\nSKILL UNAVAILABLE: a\nSKILL UNAVAILABLE: b\nnot SKILL UNAVAILABLE: c\nVERDICT: PASS"
	if got := UnavailableSkills(out); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("got %v", got)
	}
}
