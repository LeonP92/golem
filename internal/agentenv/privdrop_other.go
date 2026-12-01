//go:build !unix

package agentenv

import (
	"io/fs"
	"os/exec"
)

func setCredential(*exec.Cmd, uint32, uint32) {}

func hasCredential(*exec.Cmd) bool { return false }

func ownedBy(fs.FileInfo, uint32, uint32) bool { return false }
