package graph

import (
	"path/filepath"
	"strings"
)

var subsystemSkip = map[string]bool{
	"internal":    true,
	"cmd":         true,
	"pkg":         true,
	"src":         true,
	"lib":         true,
	"staging":     true,
	"third_party": true,
	"vendor":      true,
	"packages":    true,
}

const DefaultCoarsenClusterSize = 200

func meaningfulSegments(modulePath string) []string {
	if modulePath == "" || modulePath == "." {
		return nil
	}
	// Decision: normalise both separators: filepath.ToSlash is a no-op on
	// Unix, so a Windows-style path arrived as one long segment.
	normalized := strings.ReplaceAll(filepath.ToSlash(modulePath), "\\", "/")
	raw := strings.Split(normalized, "/")
	out := make([]string, 0, len(raw))
	for _, seg := range raw {
		if seg == "" || seg == "." || subsystemSkip[seg] || strings.Contains(seg, ".") {
			continue
		}
		out = append(out, seg)
	}
	return out
}

func SubsystemForPath(modulePath string) string {
	segs := meaningfulSegments(modulePath)
	if len(segs) == 0 {
		return "misc"
	}
	return segs[0]
}

func subsystemAtDepth(modulePath string, depth int) string {
	segs := meaningfulSegments(modulePath)
	if len(segs) == 0 {
		return "misc"
	}
	end := depth + 1
	if end > len(segs) {
		end = len(segs)
	}
	return strings.Join(segs[:end], "/")
}

func CoarsenSubsystems(graphs []ModuleGraph, maxClusterSize int) []ModuleGraph {
	if maxClusterSize < 1 {
		return graphs
	}
	depths := make([]int, len(graphs))

	for pass := 0; pass < 8; pass++ {
		sizes := map[string]int{}
		tags := make([]string, len(graphs))
		for i, g := range graphs {
			tag := subsystemAtDepth(g.Module, depths[i])
			tags[i] = tag
			sizes[tag]++
		}
		oversized := false
		for _, sz := range sizes {
			if sz > maxClusterSize {
				oversized = true
				break
			}
		}
		if !oversized {
			for i := range graphs {
				graphs[i].Subsystem = tags[i]
			}
			return graphs
		}
		progressed := false
		for i, g := range graphs {
			if sizes[tags[i]] <= maxClusterSize {
				continue
			}
			if depths[i]+1 < len(meaningfulSegments(g.Module)) {
				depths[i]++
				progressed = true
			}
		}
		if !progressed {
			for i := range graphs {
				graphs[i].Subsystem = tags[i]
			}
			return graphs
		}
	}
	for i, g := range graphs {
		graphs[i].Subsystem = subsystemAtDepth(g.Module, depths[i])
	}
	return graphs
}
