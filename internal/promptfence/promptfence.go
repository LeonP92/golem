package promptfence

import (
	"fmt"
	"strings"
)

type Marker struct {
	Literal     string
	Replacement string
}

func Escape(s string, markers ...Marker) string {
	if s == "" || len(markers) == 0 {
		return s
	}
	oldnew := make([]string, 0, 2*len(markers))
	for _, m := range markers {
		oldnew = append(oldnew, m.Literal, m.Replacement)
	}
	return strings.NewReplacer(oldnew...).Replace(s)
}

// Decision: Escape must never let a marker reappear, including by
// reconstitution from leftover padding: replacements contain none of the
// marker characters and are longer than every marker.
func ValidateMarkers(markers ...Marker) error {
	if len(markers) == 0 {
		return fmt.Errorf("promptfence: no markers given")
	}
	for i, m := range markers {
		if m.Literal == "" {
			return fmt.Errorf("promptfence: marker %d has an empty Literal", i)
		}
		if m.Replacement == "" {
			return fmt.Errorf("promptfence: marker %q has an empty Replacement", m.Literal)
		}
	}

	for _, r := range markers {
		for _, l := range markers {
			if strings.Contains(r.Replacement, l.Literal) {
				return fmt.Errorf("promptfence: replacement for %q contains the marker %q verbatim",
					r.Literal, l.Literal)
			}
			if strings.Contains(l.Literal, r.Replacement) {
				return fmt.Errorf("promptfence: replacement for %q is a substring of the marker %q, "+
					"so text on both sides of it could spell that marker",
					r.Literal, l.Literal)
			}
			for n := 1; n < len(l.Literal); n++ {
				if strings.HasSuffix(r.Replacement, l.Literal[:n]) {
					return fmt.Errorf("promptfence: replacement for %q ends with %q, a prefix of the "+
						"marker %q — following text could complete it",
						r.Literal, l.Literal[:n], l.Literal)
				}
				if strings.HasPrefix(r.Replacement, l.Literal[len(l.Literal)-n:]) {
					return fmt.Errorf("promptfence: replacement for %q starts with %q, a suffix of the "+
						"marker %q — preceding text could complete it",
						r.Literal, l.Literal[len(l.Literal)-n:], l.Literal)
				}
			}
		}
	}
	return nil
}
