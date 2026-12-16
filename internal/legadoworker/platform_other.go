//go:build !linux

package legadoworker

import "os/exec"

// Non-Linux builds have no Pdeathsig/rlimit equivalent wired here; the parent
// RSS watchdog and Close() still bound the worker's lifetime.
func applyWorkerSysProcAttr(cmd *exec.Cmd) {}

func applyWorkerRlimits() {}
