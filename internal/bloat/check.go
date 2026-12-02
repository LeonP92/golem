package bloat

const scopeBloatMultiplier = 3.0

func Check(actualLines, expectedLines int) (exceeded bool, ratio float64) {
	if expectedLines == 0 {
		return false, 0
	}
	ratio = float64(actualLines) / float64(expectedLines)
	return ratio > scopeBloatMultiplier, ratio
}
