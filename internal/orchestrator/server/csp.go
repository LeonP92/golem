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

// Decision: config.Load validates and normalizes csp.mode before it reaches
// here; CSPMiddleware treats anything else as enforce for callers (e.g.
// tests) building a Server without Load.
const (
	cspModeReportOnly = "report-only"
	cspModeOff        = "off"
)

// Decision: (?s) lets . match newlines so a multi-line script body is
// captured whole; non-greedy so two script tags on a page are separate
// blocks.
var inlineScriptRE = regexp.MustCompile(`(?is)<script([^>]*)>(.*?)</script>`)

// Decision: scripts with a src load external code; hashing their empty inline
// body is meaningless, so they are skipped.
var srcAttrRE = regexp.MustCompile(`(?i)\bsrc\s*=`)

// Decision: HTML terminates a script element at a case-insensitive </script
// followed by any of tab, newline, formfeed, space, / , > or =, not only the
// literal </script> inlineScriptRE requires; a tag closed another way would
// silently skip a pair or swallow through to a later one. Comparing this
// count against the hashes extracted turns that silent under-production into
// a startup error.
var openScriptTagRE = regexp.MustCompile(`(?i)<script([^>]*)>`)

// Decision: fsys must be the filesystem the app renders from
// (ui.TemplateFS(), the embedded one), not a disk path: a stale or modified
// copy yields a policy that authorizes bytes nobody serves, and the container
// image has no disk copy. The hash is over the exact bytes the browser
// receives: html/template elides JS comments while rendering, so hashing the
// source would compute a token the browser never matches; each body is
// round-tripped through html/template (renderScriptBody). An error is
// returned, never an empty slice, if the walk or a render fails, a body has a
// template action, or the hash count does not match the qualifying opening
// tags: returning fewer hashes would silently block a script, and the caller
// falls back to CSP off.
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

// Decision: a body OR an opening-tag attribute string containing {{ is
// rejected: a template action's rendered bytes depend on per-request data so
// no startup hash could be right, and renderScriptBody slices the rendered
// output at the source tag's length, so an action in attrs would silently
// yield a wrong hash. The number of hashes must equal the number of src-less
// opening tags (openScriptTagRE), since HTML closes a script on more than the
// literal </script>.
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
		// Decision: Browsers hash after the parser turns CRLF and CR into LF, so a
		// CRLF checkout must too.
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

// Decision: parses and executes the element in isolation as its own tiny
// template (attrs preserved so a type=application/json script is classified
// as in the page); a script opens a fresh JS context, so the result is
// byte-identical to the real page. The caller rejected any {{ in body or
// attrs, so it executes with nil data: openTag is built from the SOURCE attrs
// and the body is sliced at len(openTag), which would be wrong if attrs
// rendered to a different length.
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

// Decision: scriptHashes are the sha256 tokens for every inline script in the
// UI templates; each must be in script-src or the script is blocked.
// 'unsafe-eval' is needed by Tailwind's Play CDN and htmx hx-on evaluation;
// it does not re-permit inline script blocks or handlers, so blocking an
// injected <img onerror=...> is retained. style-src keeps 'unsafe-inline'
// because Tailwind injects <style> at runtime; style-only injection is far
// lower severity. connect-src includes Iconify's API and fallback hosts, or
// every icon renders blank. img-src allows any HTTPS host, not a targeted
// allowlist: GitHub issue image URLs 302-redirect to an S3 host, every
// redirect hop is matched again (scheme and host only past the first), so a
// targeted list blocked the images; hardcoding the bucket host is a GitHub
// implementation detail that can change. The cost is accepted deliberately:
// an <img> in issue content can be a tracking pixel leaking the operator's
// IP, user agent and review timing, but script-src blocks execution and
// DOMPurify sanitizes markup, so the residual risk is a tracking pixel, not
// exfiltration. Broken images are what gets a whole policy switched off,
// which would forfeit script protection, so a slightly permissive img-src is
// the better trade.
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

// Decision: mode off is a pure pass-through setting neither header: an
// explicit escape hatch for a deployment where the policy breaks something
// the fix cannot reach in time.
func CSPMiddleware(policy, mode string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch mode {
			case cspModeOff:
			case cspModeReportOnly:
				w.Header().Set("Content-Security-Policy-Report-Only", policy)
			default:
				// Decision: "enforce" and any unrecognized value. Enforce is the safe
				// default: a policy that protects nothing by default is not
				// protection.
				w.Header().Set("Content-Security-Policy", policy)
			}
			next.ServeHTTP(w, r)
		})
	}
}
