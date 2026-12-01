package qa

import "testing"

func TestParseScenarios(t *testing.T) {
	out := "thinking\nSCENARIO: boot | go run ./cmd/app --check\n  SCENARIO: api | curl -f localhost:1/x | grep ok\nSCENARIO: no command\nSCENARIO:  | x\nSCENARIO: b2 | true"
	got := ParseScenarios(out)
	if len(got) != 3 {
		t.Fatalf("got %d scenarios %v, want 3", len(got), got)
	}
	if got[1].Command != "curl -f localhost:1/x | grep ok" {
		t.Errorf("pipe in command was cut: %q", got[1].Command)
	}
}

func TestParseScenariosCaps(t *testing.T) {
	var in string
	for i := 0; i < 9; i++ {
		in += "SCENARIO: s | true\n"
	}
	if n := len(ParseScenarios(in)); n != MaxScenarios {
		t.Errorf("got %d, want %d", n, MaxScenarios)
	}
}

func TestKeyword(t *testing.T) {
	text := "thinking\n  VERDICT: dispute\nbecause x"
	if got := Keyword(text, "VERDICT"); got != "DISPUTE" {
		t.Errorf("got %q", got)
	}
	if got := Keyword(text, "RESPONSE"); got != "" {
		t.Errorf("absent key gave %q", got)
	}
}
