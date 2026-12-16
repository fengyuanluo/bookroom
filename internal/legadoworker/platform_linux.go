package legadoworker

import (
	"os/exec"
	"syscall"
)

// applyWorkerSysProcAttr ties the worker's lifetime to the parent (F-19/F-27):
// if the parent dies for any reason (including SIGKILL), the kernel SIGKILLs
// the worker instead of leaving an orphan holding source cookies in memory.
func applyWorkerSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}

// applyWorkerRlimits bounds the worker's own resource use (F-27). RLIMIT_AS is
// deliberately not used: GOMEMLIMIT + the parent RSS watchdog already bound
// memory, and an address-space cap breaks Go's heap arena reservations.
// RLIMIT_NPROC is not used either: it counts per real UID, so it would
// throttle the parent as well. Same-UID filesystem access cannot be removed
// without a privilege drop; see the fix report's cross-group notes.
func applyWorkerRlimits() {
	// No core dumps: a crash must not spill source state/secrets to disk.
	_ = syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{Cur: 0, Max: 0})
	// Cap open files well above the worker's needs (maxConc HTTP fetches).
	var cur syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &cur); err == nil {
		const capFiles = 4096
		if cur.Cur > capFiles {
			cur.Cur = capFiles
			_ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, &cur)
		}
	}
}
