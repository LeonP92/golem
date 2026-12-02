package commentlint

import (
	"bufio"
	"bytes"
	"fmt"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const DecisionPrefix = "Decision:"

var directivePrefixes = []string{
	"//go:", "// +build", "//nolint", "//export ", "//line ", "//lint:",
	"//staticcheck", "//gosec", "// Output:", "// Unordered output:",
}

var skipDirs = map[string]bool{".git": true, "testdata": true, "vendor": true, "node_modules": true}

func isDirective(lit string) bool {
	for _, p := range directivePrefixes {
		if strings.HasPrefix(lit, p) {
			return true
		}
	}
	return false
}

func commentBody(lines []string) string {
	for _, l := range lines {
		l = strings.TrimSpace(l)
		l = strings.TrimPrefix(l, "/*")
		l = strings.TrimPrefix(l, "//")
		l = strings.TrimSuffix(l, "*/")
		l = strings.TrimSpace(strings.TrimLeft(l, "*"))
		if l != "" {
			return l
		}
	}
	return ""
}

func allowed(lines []string) bool {
	body := commentBody(lines)
	if strings.HasPrefix(body, DecisionPrefix) {
		return true
	}
	joined := strings.Join(lines, "\n")
	return strings.Contains(joined, "SPDX-License-Identifier:") || strings.HasPrefix(body, "Copyright")
}

func isGenerated(src []byte) bool {
	return bytes.Contains(src, []byte("Code generated")) && bytes.Contains(src, []byte("DO NOT EDIT"))
}

func nextCodeLine(src []byte, off int) string {
	rest := src[off:]
	if i := bytes.IndexByte(rest, '\n'); i >= 0 {
		rest = rest[i+1:]
	} else {
		return ""
	}
	if i := bytes.IndexByte(rest, '\n'); i >= 0 {
		rest = rest[:i]
	}
	return strings.TrimSpace(string(rest))
}

func Count(name string, src []byte) (int, error) {
	if isGenerated(src) {
		return 0, nil
	}
	fset := token.NewFileSet()
	file := fset.AddFile(name, -1, len(src))
	var sc scanner.Scanner
	var scanErr error
	sc.Init(file, src, func(pos token.Position, msg string) {
		if scanErr == nil {
			scanErr = fmt.Errorf("%s: %s", pos, msg)
		}
	}, scanner.ScanComments)

	banned := 0
	lastTokLine := 0
	var group []string
	groupEnd := 0
	groupLastLine := 0
	flush := func() {
		if group == nil {
			return
		}
		if !allowed(group) && nextCodeLine(src, groupEnd-1) != `import "C"` {
			banned++
		}
		group = nil
	}
	for {
		pos, tok, lit := sc.Scan()
		if tok == token.EOF {
			break
		}
		p := fset.Position(pos)
		if tok != token.COMMENT {
			flush()
			if tok != token.SEMICOLON || lit != "\n" {
				lastTokLine = p.Line
			}
			continue
		}
		lit = strings.TrimRight(lit, "\r")
		trailing := lastTokLine == p.Line
		if strings.HasPrefix(lit, "/*") {
			flush()
			if !allowed(strings.Split(lit, "\n")) {
				banned++
			}
			continue
		}
		if isDirective(lit) {
			flush()
			continue
		}
		if trailing {
			flush()
			if !allowed([]string{lit}) {
				banned++
			}
			continue
		}
		if group != nil && groupLastLine == p.Line-1 {
			group = append(group, lit)
		} else {
			flush()
			group = []string{lit}
		}
		groupEnd = p.Offset + len(lit)
		groupLastLine = p.Line
	}
	flush()
	return banned, scanErr
}

func Scan(root string) (map[string]int, error) {
	counts := map[string]int{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		n, err := Count(filepath.ToSlash(rel), src)
		if err != nil {
			return err
		}
		if n > 0 {
			counts[filepath.ToSlash(rel)] = n
		}
		return nil
	})
	return counts, err
}

func ReadBaseline(path string) (map[string]int, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return map[string]int{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	out := map[string]int{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		num, name, ok := strings.Cut(line, "\t")
		if !ok {
			return nil, fmt.Errorf("%s: malformed line %q", path, line)
		}
		n, err := strconv.Atoi(num)
		if err != nil {
			return nil, fmt.Errorf("%s: malformed count in %q", path, line)
		}
		out[name] = n
	}
	return out, sc.Err()
}

func FormatBaseline(counts map[string]int) string {
	names := make([]string, 0, len(counts))
	for name, n := range counts {
		if n > 0 {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var b strings.Builder
	for _, name := range names {
		fmt.Fprintf(&b, "%d\t%s\n", counts[name], name)
	}
	return b.String()
}

func Compare(current, baseline map[string]int) (over, under []string) {
	for name, n := range current {
		if n > baseline[name] {
			over = append(over, fmt.Sprintf("%s: %d banned comment(s), baseline allows %d", name, n, baseline[name]))
		}
	}
	for name, n := range baseline {
		if current[name] < n {
			under = append(under, fmt.Sprintf("%s: %d banned comment(s), baseline still says %d", name, current[name], n))
		}
	}
	sort.Strings(over)
	sort.Strings(under)
	return over, under
}

func Tighten(current, baseline map[string]int) (map[string]int, error) {
	over, _ := Compare(current, baseline)
	if len(over) > 0 {
		return nil, fmt.Errorf("refusing to raise the baseline:\n%s", strings.Join(over, "\n"))
	}
	next := map[string]int{}
	for name, n := range current {
		if n > 0 {
			next[name] = n
		}
	}
	return next, nil
}
