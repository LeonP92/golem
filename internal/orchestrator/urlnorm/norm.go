package urlnorm

import (
	"net/url"
	"strings"
)

func Normalize(raw string) string {
	u, err := url.Parse(strings.ToLower(raw))
	if err != nil {
		return strings.ToLower(raw)
	}
	u.Path = strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git")
	u.Fragment = ""
	u.RawQuery = ""
	return u.String()
}
