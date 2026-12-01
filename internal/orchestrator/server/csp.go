package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strings"
)

const (
	cspModeReportOnly = "report-only"
	cspModeOff        = "off"
)

var inlineScriptRE = regexp.MustCompile(`(?is)<script([^>]*)>(.*?)</script>`)

var srcAttrRE = regexp.MustCompile(`(?i)\bsrc\s*=`)

var openScriptTagRE = regexp.MustCompile(`(?i)<script([^>]*)>`)

func InlineScriptHashes(fsys fs.FS) ([]string, error) {
	if fsys == nil {
		return nil, fmt.Errorf("csp: template filesystem is nil")
	}

	seen := make(map[string]struct{})
	walkErr := fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("csp: walk %s: %w", name, err)
		}
		if d.IsDir() || !strings.EqualFold(path.Ext(d.Name()), ".html") {
			return nil
		}
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			return fmt.Errorf("csp: read %s: %w", name, err)
		}
		found, err := extractInlineScriptHashes(data)
		if err != nil {
			return fmt.Errorf("csp: %s: %w", name, err)
		}
		for _, hash := range found {
			seen[hash] = struct{}{}
		}
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}

	hashes := make([]string, 0, len(seen))
	for h := range seen {
		hashes = append(hashes, h)
	}
	sort.Strings(hashes)
	return hashes, nil
}

func extractInlineScriptHashes(data []byte) ([]string, error) {
	var hashes []string
	for _, m := range inlineScriptRE.FindAllSubmatch(data, -1) {
		attrs, body := m[1], m[2]
		if srcAttrRE.Match(attrs) {
			continue
		}
		if bytes.Contains(attrs, []byte("{{")) || bytes.Contains(body, []byte("{{")) {
			return nil, fmt.Errorf(`inline <script> (or its opening tag's attributes) contains "{{": ` +
				`its rendered bytes would depend on per-request data, so no startup-time hash can be correct`)
		}
		rendered, err := renderScriptBody(attrs, body)
		if err != nil {
			return nil, err
		}
		rendered = bytes.ReplaceAll(rendered, []byte("\r\n"), []byte("\n"))
		rendered = bytes.ReplaceAll(rendered, []byte("\r"), []byte("\n"))
		sum := sha256.Sum256(rendered)
		hashes = append(hashes, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'")
	}

	openWithoutSrc := 0
	for _, m := range openScriptTagRE.FindAllSubmatch(data, -1) {
		if !srcAttrRE.Match(m[1]) {
			openWithoutSrc++
		}
	}
	if len(hashes) != openWithoutSrc {
		return nil, fmt.Errorf("found %d <script> opening tag(s) without a src attribute "+
			"but extracted %d inline script body/bodies — a non-standard closing tag "+
			`(e.g. "</script >" or "</script/>") may have been missed`, openWithoutSrc, len(hashes))
	}

	return hashes, nil
}

func renderScriptBody(attrs, body []byte) ([]byte, error) {
	const closeTag = "</script>"
	openTag := "<script" + string(attrs) + ">"
	tmpl, err := template.New("csp-inline-script").Parse(openTag + string(body) + closeTag)
	if err != nil {
		return nil, fmt.Errorf("parse inline script for rendering: %w", err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, nil); err != nil {
		return nil, fmt.Errorf("render inline script: %w", err)
	}
	out := buf.Bytes()
	if len(out) < len(openTag)+len(closeTag) {
		return nil, fmt.Errorf("rendered inline script is shorter than its own wrapper tags")
	}
	return out[len(openTag) : len(out)-len(closeTag)], nil
}

// Decision: inline scripts are allowed only by hash; unsafe-eval (Tailwind
// CDN, htmx) does not re-permit them. img-src allows any HTTPS host because
// GitHub image URLs redirect to S3 hosts; the tracking-pixel risk is accepted
// since script execution stays blocked.
func BuildPolicy(scriptHashes []string) string {
	scriptSrc := make([]string, 0, 2+len(scriptHashes)+4)
	scriptSrc = append(scriptSrc, "'self'", "'unsafe-eval'")
	scriptSrc = append(scriptSrc, scriptHashes...)
	scriptSrc = append(scriptSrc,
		"https://cdn.tailwindcss.com",
		"https://unpkg.com",
		"https://cdn.jsdelivr.net",
		"https://code.iconify.design",
	)

	directives := []string{
		"default-src 'self'",
		"script-src " + strings.Join(scriptSrc, " "),
		"style-src 'self' 'unsafe-inline' https://cdn.jsdelivr.net",
		"img-src 'self' data: https:",
		"font-src 'self' data:",
		"connect-src 'self' https://api.iconify.design https://api.simplesvg.com https://api.unisvg.com",
		"base-uri 'self'",
		"form-action 'self'",
		"frame-ancestors 'none'",
		"object-src 'none'",
	}
	return strings.Join(directives, "; ")
}

func CSPMiddleware(policy, mode string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch mode {
			case cspModeOff:
			case cspModeReportOnly:
				w.Header().Set("Content-Security-Policy-Report-Only", policy)
			default:
				w.Header().Set("Content-Security-Policy", policy)
			}
			next.ServeHTTP(w, r)
		})
	}
}
