package bloat

// Decision: a cheap deterministic backstop needing no agent judgment; fixed,
// not a config knob until a real case needs it to vary.
const scopeBloatMultiplier = 3.0

// Decision: expectedLines == 0 means the plan step gave no estimate; the
// check abstains and leaves scope judgment to the LLM roles.
func Check(actualLines, expectedLines int) (exceeded bool, ratio float64) {
	if expectedLines == 0 {
		return false, 0
	}
	ratio = float64(actualLines) / float64(expectedLines)
	return ratio > scopeBloatMultiplier, ratio
}
