package gating

import (
	"path"
	"strings"
	"unicode"
)

var shellTools = map[string]bool{"bash": true, "sh": true, "zsh": true, "shell": true, "exec_command": true}

func commandSegments(tool string, args []string) [][]string {
	if shellTools[strings.ToLower(tool)] {
		return splitCommandLine(strings.Join(args, " "), 0)
	}
	return [][]string{append([]string{tool}, args...)}
}

// Decision: tokenizes without evaluating: quotes group words, separators
// outside quotes start a new command, and `sh -c` scripts are expanded. A
// heuristic, not a shell parser.
func splitCommandLine(line string, depth int) [][]string {
	var segments [][]string
	var current []string
	var word strings.Builder
	inWord := false
	var quote rune
	endWord := func() {
		if inWord {
			current = append(current, word.String())
			word.Reset()
			inWord = false
		}
	}
	endSegment := func() {
		endWord()
		if len(current) > 0 {
			segments = append(segments, current)
			current = nil
		}
	}
	for _, r := range line {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote = r
			inWord = true
		case unicode.IsSpace(r) && r != '\n':
			endWord()
		case strings.ContainsRune(";&|()`\n", r):
			endSegment()
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	endSegment()

	var out [][]string
	for _, seg := range segments {
		out = append(out, seg)
		if depth < 3 && shellTools[strings.ToLower(path.Base(seg[0]))] {
			for i := 1; i+1 < len(seg); i++ {
				if seg[i] == "-c" || seg[i] == "-lc" {
					out = append(out, splitCommandLine(seg[i+1], depth+1)...)
					break
				}
			}
		}
	}
	return out
}
