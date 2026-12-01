package emulator

import (
	"context"
	"fmt"
	"runtime"
	"strconv"
	"syscall"
)

// CleanupReport summarises the outcome of a Cleanup invocation.
type CleanupReport struct {
	Found          []int // PIDs whose comm matched "qemu-system-*"
	TerminatedTERM []int // PIDs that exited within the SIGTERM grace window
	KilledKILL     []int // PIDs that required SIGKILL
	Surviving      []int // PIDs still alive after SIGKILL (rare; permission errors)
	SkippedReadErr []int // PIDs whose comm couldn't be read (permission/race)
	Refused        []int // Candidates left alone: ownership not proven
}

// procWalker abstracts process enumeration so cleanup_test.go can inject
// synthetic data. Production uses the OS-appropriate implementation from
// cleanup_os.go (Linux: procFSWalker via /proc; macOS/other: psWalker via
// `ps -A`).
//
// PidComms returns pid → process name (used by Cleanup's prefix matcher).
// PidCmdlines returns pid → argv slice (used by KillByPort's strict
// adjacent-token matcher).
type procWalker interface {
	PidComms() (map[int]string, error)
	PidCmdlines() (map[int][]string, error)
}

// killer abstracts signalling for testability.
type killer interface {
	Signal(pid int, sig syscall.Signal) error
	Exists(pid int) bool
}

type osKiller struct{}

func (osKiller) Signal(pid int, sig syscall.Signal) error {
	return syscall.Kill(pid, sig)
}

func (osKiller) Exists(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// Cleanup lists the qemu-system-* processes running avdName and signals
// NOTHING. An AVD name does not prove that this run launched a process: another
// run on the same host can use it (§11.4.174). Candidates are returned in
// CleanupReport.Refused with ErrOwnershipUnproven. To stop an emulator that
// this run launched, use CleanupOwned with BootResult.LaunchToken. An empty
// avdName is a safe no-op.
//
// On Linux the process list is walked via /proc (procFSWalker); on macOS and
// other POSIX systems via `ps -A` (psWalker), selected by newOSProcWalker.
func Cleanup(ctx context.Context, avdName string) (CleanupReport, error) {
	return cleanupWithDeps(ctx, avdName, newOSProcWalker(runtime.GOOS), osKiller{})
}

// cleanupWithDeps is the testable core of Cleanup: a reap with no token, so
// reapOwned can only report.
func cleanupWithDeps(ctx context.Context, avdName string, w procWalker, k killer) (CleanupReport, error) {
	return reapOwned(ctx, OwnedLaunch{AVD: avdName}, w, k, 0)
}

// argvHasAdjacent reports whether argv contains flag immediately followed by
// val as adjacent tokens — the same strict-adjacent discipline KillByPort's
// "-port <n>" matcher uses. Substring matches are intentionally NOT honoured
// (that is the §11.4.174 name-match bluff vector this gate exists to prevent).
func argvHasAdjacent(argv []string, flag, val string) bool {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == flag && argv[i+1] == val {
			return true
		}
	}
	return false
}

// KillReport is the result of KillByPort.
type KillReport struct {
	// Matched is the number of processes whose argv has "-port <port>" as
	// adjacent tokens.
	Matched int
	// Refused lists those processes. They are never signalled.
	Refused []int
	// Sigtermed, Sigkilled and Surviving are always empty. They are kept so
	// existing callers still compile.
	Sigtermed []int
	Sigkilled []int
	Surviving []int
}

// KillByPort lists the processes whose argv has "-port <port>" as adjacent
// tokens and signals NOTHING. A port number does not prove that this run
// launched a process, and does not even show that it is an emulator
// (§11.4.174). If anything matches, the error is ErrOwnershipUnproven. To stop
// an emulator that this run launched, use CleanupOwned.
//
// The match is strict adjacent-token: "-port" "25554" does not match 5554.
func KillByPort(ctx context.Context, port int) (KillReport, error) {
	return killByPortWithDeps(ctx, port, newOSProcWalker(runtime.GOOS), osKiller{})
}

// killByPortWithDeps is the testable core of KillByPort. The killer is not
// used; the parameter lets tests prove that.
func killByPortWithDeps(
	_ context.Context,
	port int,
	w procWalker,
	_ killer,
) (KillReport, error) {
	var report KillReport
	cmdlines, err := w.PidCmdlines()
	if err != nil {
		return report, err
	}
	target := strconv.Itoa(port)
	for pid, argv := range cmdlines {
		if argvHasAdjacent(argv, "-port", target) {
			report.Matched++
			report.Refused = append(report.Refused, pid)
		}
	}
	if report.Matched > 0 {
		return report, fmt.Errorf("port %d: pids %v: %w", port, report.Refused, ErrOwnershipUnproven)
	}
	return report, nil
}
