//go:build !(aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris)

package execution

import "os/exec"

// configureAmpProcess keeps the default exec.CommandContext cancellation,
// which kills only the amp process on platforms without process groups.
func configureAmpProcess(*exec.Cmd) {}

func killAmpProcessGroup(*exec.Cmd) {}
