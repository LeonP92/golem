//go:build !unix

package tester

import "os/exec"

// Decision: Process groups are a unix notion; elsewhere the timeout kills the shell
// and WaitDelay bounds the wait on anything it left behind.
func ownGroup(*exec.Cmd) {}

func killGroup(*exec.Cmd) {}
