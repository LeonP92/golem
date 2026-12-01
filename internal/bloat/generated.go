package bloat

import (
	"path"
	"strings"
)

var lockfileNames = map[string]bool{
	"go.sum":            true,
	"package-lock.json": true,
	"pnpm-lock.yaml":    true,
	"yarn.lock":         true,
	"Cargo.lock":        true,
	"poetry.lock":       true,
	"uv.lock":           true,
}

var generatedSuffixes = []string{
	".pb.go",
	"_pb2.py",
	"_pb2.pyi",
	"_pb2_grpc.py",
	".snap",
}

// Decision: plan steps estimate hand-written lines, so generated artifacts
// must not count against the SCOPE_BLOAT expectation; repo-specific paths
// belong in .gitattributes as linguist-generated, which the caller honours
// separately.
func IsGenerated(p string) bool {
	base := path.Base(p)
	if lockfileNames[base] {
		return true
	}
	for _, s := range generatedSuffixes {
		if strings.HasSuffix(base, s) {
			return true
		}
	}
	return path.Base(path.Dir(p)) == "pacts" && path.Ext(base) == ".json"
}
