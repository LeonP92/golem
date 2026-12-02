package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/leonp92/golem/internal/commentlint"
)

func main() {
	root := flag.String("root", ".", "repository root to scan")
	baselinePath := flag.String("baseline", ".commentlint-baseline", "baseline file, relative to root")
	update := flag.Bool("update", false, "lower the baseline to the current counts; refuses to raise any count")
	flag.Parse()
	os.Exit(run(*root, *baselinePath, *update))
}

func run(root, baselineRel string, update bool) int {
	baselineFile := root + string(os.PathSeparator) + baselineRel
	current, err := commentlint.Scan(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "commentlint:", err)
		return 2
	}
	baseline, err := commentlint.ReadBaseline(baselineFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "commentlint:", err)
		return 2
	}
	if update {
		next, err := commentlint.Tighten(current, baseline)
		if err != nil {
			fmt.Fprintln(os.Stderr, "commentlint:", err)
			return 1
		}
		if err := os.WriteFile(baselineFile, []byte(commentlint.FormatBaseline(next)), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "commentlint:", err)
			return 2
		}
		return 0
	}
	over, under := commentlint.Compare(current, baseline)
	if len(over) > 0 {
		fmt.Fprintln(os.Stderr, "commentlint: new comments are banned; keep only a `Decision:` comment for a non-obvious why:")
		fmt.Fprintln(os.Stderr, strings.Join(over, "\n"))
		return 1
	}
	if len(under) > 0 {
		fmt.Fprintln(os.Stderr, "commentlint: comments were removed; tighten the baseline with `go run ./cmd/commentlint -update` and commit it:")
		fmt.Fprintln(os.Stderr, strings.Join(under, "\n"))
		return 1
	}
	return 0
}
