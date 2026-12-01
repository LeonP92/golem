package roles

import (
	"os"
	"path/filepath"
)

// Decision: skips any file that already exists: once unpacked, role files are
// owned by the target repo and golem init never overwrites a customized file
// on re-run.
func Unpack(golemDir string) ([]string, error) {
	rolesDir := filepath.Join(golemDir, "roles")
	if err := os.MkdirAll(rolesDir, 0o755); err != nil {
		return nil, err
	}

	var written []string
	for _, name := range RoleNames {
		dest := filepath.Join(rolesDir, name+".md")
		if _, err := os.Stat(dest); err == nil {
			continue
		}
		content, err := Defaults.ReadFile("defaults/" + name + ".md")
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(dest, content, 0o644); err != nil {
			return nil, err
		}
		written = append(written, dest)
	}
	return written, nil
}
