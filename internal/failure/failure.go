package failure

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/leonp92/golem/internal/gate"
)

const (
	UsageLimit = "usage_limit"
	Transient  = "transient"
)

const failureTail = 4 << 10

var (
	limitRE     = regexp.MustCompile(`(?i)\b(?:usage|session|weekly|daily|monthly|hourly|plan)[ _]limit\b|\bhit your limit\b|\b\d+[- ]?(?:hours?|hrs?|days?|weeks?)[- ]limit\b`)
	transientRE = regexp.MustCompile(`(?i)\brate[ _]limit(?:ed|ing|s|_error)?\b|too many requests|overloaded|bad gateway|service unavailable|gateway time-?out|temporarily unavailable|connection (?:reset|refused)|econnreset|socket hang up|network error|(?:connection|request|read|dial|tls|i/o) time(?:d )?-?out|\b(?:http|status|error|code)\b[ :=]*(?:429|502|503|504|529)\b`)
)

func Classify(reason string) string {
	if gate.EnvironmentOutput(reason) {
		return ""
	}
	if strings.Contains(reason, "review gate did not pass") {
		reason, _, _ = strings.Cut(reason, "\n")
	}
	if len(reason) > failureTail {
		reason = reason[len(reason)-failureTail:]
	}
	switch {
	case limitRE.MatchString(reason):
		return UsageLimit
	case transientRE.MatchString(reason):
		return Transient
	}
	return ""
}

var (
	clockPat  = `(\d{1,2})(?::(\d{2}))?\s*([ap]\.?m\b\.?)?`
	zonePat   = `(?:\s*\(([^)]+)\))?`
	delayRE   = regexp.MustCompile(`(?i)\b(?:in|after|retry[ -]after:?)\s*((?:\d+\s*(?:days?|d|hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)\b[\s,]*(?:and\s+)?)+)`)
	delayUnit = regexp.MustCompile(`(?i)(\d+)\s*([dhms])`)
	isoRE     = regexp.MustCompile(`\d{4}-\d\d-\d\d[T ]\d\d:\d\d(?::\d\d)?(?:\.\d+)?(?:Z|[+-]\d\d:?\d\d)?`)
	dateRE    = regexp.MustCompile(`(?i)\b(jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*\.?\s+(\d{1,2})(?:st|nd|rd|th)?,?\s+(?:(\d{4}),?\s+)?(?:at\s+)?` + clockPat + zonePat)
	clockRE   = regexp.MustCompile(`(?i)\b(?:at|until|by|resets?)\s+` + clockPat + zonePat)
	isoLayout = []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02T15:04", "2006-01-02 15:04"}
	delayMult = map[byte]time.Duration{'d': 24 * time.Hour, 'h': time.Hour, 'm': time.Minute, 's': time.Second}
)

func ParseReset(msg string, now time.Time) (time.Time, bool) {
	if at := limitRE.FindAllStringIndex(msg, -1); len(at) > 0 {
		msg = msg[at[len(at)-1][0]:]
	}
	if len(msg) > 300 {
		msg = msg[:300]
	}
	t, ok := resetTime(msg, now)
	return t, ok && t.After(now)
}

func resetTime(msg string, now time.Time) (time.Time, bool) {
	if m := delayRE.FindStringSubmatch(msg); m != nil {
		var d time.Duration
		for _, u := range delayUnit.FindAllStringSubmatch(m[1], -1) {
			n, _ := strconv.Atoi(u[1])
			d += time.Duration(n) * delayMult[strings.ToLower(u[2])[0]]
		}
		return now.Add(d), d > 0
	}
	if s := isoRE.FindString(msg); s != "" {
		for _, layout := range isoLayout {
			if t, err := time.ParseInLocation(layout, s, now.Location()); err == nil {
				return t, true
			}
		}
		return time.Time{}, false
	}
	if m := dateRE.FindStringSubmatch(msg); m != nil {
		loc, ok := zoneOf(m[7], now.Location())
		hour, min, ok2 := clockOf(m[4], m[5], m[6])
		if !ok || !ok2 {
			return time.Time{}, false
		}
		day, _ := strconv.Atoi(m[2])
		year, mon := now.In(loc).Year(), strings.Index("janfebmaraprmayjunjulaugsepoctnovdec", strings.ToLower(m[1]))/3+1
		if m[3] != "" {
			year, _ = strconv.Atoi(m[3])
		}
		t := time.Date(year, time.Month(mon), day, hour, min, 0, 0, loc)
		if m[3] == "" && !t.After(now) {
			t = t.AddDate(1, 0, 0)
		}
		return t, true
	}
	if m := clockRE.FindStringSubmatch(msg); m != nil {
		loc, ok := zoneOf(m[4], now.Location())
		hour, min, ok2 := clockOf(m[1], m[2], m[3])
		if !ok || !ok2 {
			return time.Time{}, false
		}
		local := now.In(loc)
		t := time.Date(local.Year(), local.Month(), local.Day(), hour, min, 0, 0, loc)
		if !t.After(now) {
			t = t.AddDate(0, 0, 1)
		}
		return t, true
	}
	return time.Time{}, false
}

func zoneOf(name string, def *time.Location) (*time.Location, bool) {
	if strings.TrimSpace(name) == "" {
		return def, true
	}
	loc, err := time.LoadLocation(strings.TrimSpace(name))
	return loc, err == nil
}

func clockOf(h, m, ampm string) (hour, min int, ok bool) {
	hour, _ = strconv.Atoi(h)
	if m != "" {
		min, _ = strconv.Atoi(m)
	}
	if min > 59 {
		return 0, 0, false
	}
	if ampm == "" {
		return hour, min, m != "" && hour <= 23
	}
	if hour < 1 || hour > 12 {
		return 0, 0, false
	}
	hour %= 12
	if strings.EqualFold(ampm[:1], "p") {
		hour += 12
	}
	return hour, min, true
}
