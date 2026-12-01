// Decision: every prompt wraps third-party text in explicit boundary markers
// with treat-as-data framing; that only works if the text inside cannot
// reproduce the boundary. Escaping was once implemented in one prompt builder
// while the same bytes reached a second builder with none; the fence is as
// strong as the weakest builder, so there is exactly one implementation here
// and every builder calls it.
package promptfence

import (
	"fmt"
	"strings"
)

// Decision: replacement is not free-form: see ValidateMarkers for the
// property it must hold; looking different from the marker is not that
// property.
type Marker struct {
	Literal string
	// Decision: should say plainly that the occurrence is quoted content
	// rather than a real boundary; the model is the audience.
	Replacement string
}

// Decision: a single left-to-right pass (one strings.Replacer), not
// sequential ReplaceAll calls: a sequential pass can match one marker inside
// text a previous pass inserted, making the result depend on marker order.
// With markers that satisfy ValidateMarkers the output provably contains no
// Literal, so Escape is idempotent. A visible ASCII annotation is used, not
// an invisible Unicode character: that depends on the invisible codepoint
// surviving a pipeline this code does not control, and zero-width space is
// itself a prompt-injection vector that a layer may strip, silently reverting
// to the original marker.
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

// Decision: reports whether a marker set can be escaped without a literal
// marker reappearing, including by reconstitution, where leftover marker
// characters recombine with replacement text (an earlier replacement began
// with TICKET_DESCRIPTION, the tail of <<<TICKET_DESCRIPTION, so six or more
// leading '<' spelled the marker again). A surviving Literal must span a
// boundary, giving four conditions: no Replacement contains a Literal; none
// is a substring of a Literal; no non-empty prefix of a Literal is a suffix
// of a Replacement; no non-empty suffix of a Literal is a prefix of a
// Replacement. The last two are checked across every (Literal, Replacement)
// pair because following text is attacker-controlled. The simplest way to
// satisfy all four is a replacement with none of the marker characters that
// is longer than every marker, making reconstitution structurally impossible;
// call it from a test over each prompt builder's marker set.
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
