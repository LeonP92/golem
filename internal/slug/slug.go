package slug

import "strings"

func Slug(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.TrimRight(b.String(), "-")
	if len(out) > 40 {
		out = strings.TrimRight(out[:40], "-")
	}
	if out == "" {
		return "untitled"
	}
	return out
}

func Branch(title, ticketID string) string {
	suffix := ticketID
	if len(suffix) > 8 {
		suffix = suffix[:8]
	}
	return "ticket/" + Slug(title) + "-" + suffix
}
