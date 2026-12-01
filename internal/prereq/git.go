package prereq

import (
	"fmt"
	"os/exec"
	"strings"

	"github.com/leonp92/golem/internal/evidence"
)

func Git() error {
	out, _ := exec.Command("git", "check-attr", "-h").CombinedOutput()
	if !strings.Contains(string(out), "--source") {
		version, _ := exec.Command("git", "--version").Output()
		return fmt.Errorf("%s Git >=2.40 with check-attr --source is required (found %s)", evidence.EnvironmentMarker, strings.TrimSpace(string(version)))
	}
	return nil
}
