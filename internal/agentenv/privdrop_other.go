//go:build !unix

package agentenv

import (
	"io/fs"
	"os/exec"
)

// Decision: dropping privileges is a Linux container concern; elsewhere
// User() never resolves an account, so these exist only so the package
// builds.

func setCredential(*exec.Cmd, uint32, uint32) {}

func hasCredential(*exec.Cmd) bool { return false }

func ownedBy(fs.FileInfo, uint32, uint32) bool { return false }
