// Package qa holds the QA stage's output contract: the scenarios the QA agent
// proposes. The worker runs them in the tester sandbox; the tester judges the
// recorded results.
package qa

import "strings"

// MaxScenarios caps how many scenarios one QA run executes.
const MaxScenarios = 5

// Contract is appended to every QA prompt, so an old or customized qa.md
// still yields parseable scenarios.
const Contract = `

## Required output

List each scenario on its own line, exactly in this form, nothing after the list:

    SCENARIO: <short name> | <one shell command that exits 0 when the behaviour is right>

Propose at most five. A line in any other form is ignored. Each command gets
three minutes; anything it leaves running is killed when it ends.
`

// WorkerContract is appended to the prompt that asks the worker to react to
// failing scenarios.
const WorkerContract = `

## Required reply

Start your reply with exactly one of these lines, then your reasons:

    VERDICT: AGREE     (the failure is real: the code is wrong)
    VERDICT: DISPUTE   (the scenario is wrong or unfair: say why)
`

// ResponseContract is appended to the prompt that asks QA to react to a
// worker's dispute.
const ResponseContract = `

## Required reply

Start your reply with exactly one of these lines, then your reasons:

    RESPONSE: REVISE   (follow with replacement SCENARIO lines)
    RESPONSE: DROP     (the scenario was wrong; remove it)
    RESPONSE: HOLD     (you stand by the scenario; a person decides)
`

// Scenario is one runnable check.
type Scenario struct {
	Name    string
	Command string
}

// ParseScenarios reads the SCENARIO lines, up to MaxScenarios.
func ParseScenarios(output string) []Scenario {
	var out []Scenario
	for _, line := range strings.Split(output, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "SCENARIO:")
		if !ok {
			continue
		}
		name, cmd, ok := strings.Cut(rest, "|")
		name, cmd = strings.TrimSpace(name), strings.TrimSpace(cmd)
		if !ok || name == "" || cmd == "" {
			continue
		}
		out = append(out, Scenario{Name: name, Command: cmd})
		if len(out) == MaxScenarios {
			break
		}
	}
	return out
}

// Keyword returns the word after the first "<key>:" line of text, upper-cased
// ("" when absent). It reads the worker's VERDICT and QA's RESPONSE.
func Keyword(text, key string) string {
	for _, line := range strings.Split(text, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), key+":"); ok {
			if f := strings.Fields(rest); len(f) > 0 {
				return strings.ToUpper(f[0])
			}
		}
	}
	return ""
}
