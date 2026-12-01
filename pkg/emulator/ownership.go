// ownership.go — proof that a process belongs to a launch made by this run.
//
// Signalling a process is allowed only when it is provably ours (§11.4.174).
// A console port, an AVD name or a process name is not proof: another run on
// the same host can have any of them. The proof used here is set at launch:
// Boot puts a random token in the environment of the process it starts. The
// environment is inherited through exec and fork, so the qemu process carries
// it however the SDK launcher starts it.
//
// A process is signalled only if ALL of these hold: its name starts with
// "qemu-system-", its argv has the adjacent pair `-avd <name>`, and its
// environment has the exact entry LaunchEnvVar=<token of that launch>. The
// environment entry is read again immediately before every signal, so a
// reused PID is not signalled. A very small window between that read and the
// signal itself remains.
//
// When the proof cannot be obtained (no token, unreadable environment, an
// executor or walker that cannot set or read it) nothing is signalled and the
// candidates are reported as refused.
package emulator

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// LaunchEnvVar is the environment variable that carries a launch token.
const LaunchEnvVar = "CONTAINERS_EMULATOR_LAUNCH"

// ErrOwnershipUnproven reports that candidate processes were left alone
// because nothing proves this run launched them.
var ErrOwnershipUnproven = errors.New("emulator: process ownership not proven; refusing to signal")

// OwnedLaunch identifies one launch: the AVD it booted and the token placed
// in its environment (BootResult.LaunchToken). Both are required.
type OwnedLaunch struct {
	AVD   string
	Token string
}

func (l OwnedLaunch) provable() bool { return l.AVD != "" && l.Token != "" }

func (l OwnedLaunch) envEntry() string { return LaunchEnvVar + "=" + l.Token }

func newLaunchToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("launch token: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// envStarter is implemented by executors that can add environment entries to a
// detached process. Without it a launch cannot be proven later.
type envStarter interface {
	StartWithEnv(ctx context.Context, env []string, name string, args ...string) error
}

// StartWithEnv is Start with extra "KEY=VALUE" environment entries.
func (osExecutor) StartWithEnv(_ context.Context, env []string, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), env...)
	return startDetached(cmd)
}

// envReader is implemented by walkers that can read a process environment.
type envReader interface {
	PidHasEnv(pid int, entry string) bool
}

// PidHasEnv reports whether /proc/<pid>/environ has exactly entry.
func (procFSWalker) PidHasEnv(pid int, entry string) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ")
	if err != nil {
		return false
	}
	for _, e := range strings.Split(string(b), "\x00") {
		if e == entry {
			return true
		}
	}
	return false
}

// PidHasEnv reports whether the BSD `ps -E` output of pid, which appends the
// environment to the command line, has exactly entry as one of its fields.
// Entries must not contain whitespace; a launch token never does.
func (w psWalker) PidHasEnv(pid int, entry string) bool {
	out, err := w.exec.Execute(context.Background(),
		"ps", "-Eww", "-p", strconv.Itoa(pid), "-o", "command=")
	if err != nil {
		return false
	}
	for _, f := range strings.Fields(string(out)) {
		if f == entry {
			return true
		}
	}
	return false
}

// processDeps is the package-level seam for the walker and killer that
// AndroidEmulator uses. Tests that override it MUST NOT use t.Parallel().
var processDeps = func() (procWalker, killer) {
	return newOSProcWalker(runtime.GOOS), osKiller{}
}

// CleanupOwned stops the emulator process(es) of one launch: SIGTERM, up to 5
// seconds of grace, then SIGKILL. Other qemu-system-* processes running the
// same AVD are listed in CleanupReport.Refused and left alone; if they are the
// only candidates the error is ErrOwnershipUnproven.
func CleanupOwned(ctx context.Context, launch OwnedLaunch) (CleanupReport, error) {
	return reapOwned(ctx, launch, newOSProcWalker(runtime.GOOS), osKiller{}, 5*time.Second)
}

// reapOwned is the only place in this package that signals a process.
func reapOwned(
	ctx context.Context,
	launch OwnedLaunch,
	w procWalker,
	k killer,
	grace time.Duration,
) (CleanupReport, error) {
	var report CleanupReport
	if launch.AVD == "" {
		return report, nil
	}
	pidComms, err := w.PidComms()
	if err != nil {
		return report, err
	}
	cmdlines, err := w.PidCmdlines()
	if err != nil {
		return report, err
	}
	env, canReadEnv := w.(envReader)
	owned := func(pid int) bool {
		return launch.provable() && canReadEnv && env.PidHasEnv(pid, launch.envEntry())
	}
	for pid, comm := range pidComms {
		if comm == "" {
			report.SkippedReadErr = append(report.SkippedReadErr, pid)
			continue
		}
		// Class pre-filter first (strict "qemu-system-" prefix and the
		// adjacent argv pair), then the ownership proof.
		if !strings.HasPrefix(comm, "qemu-system-") ||
			!argvHasAdjacent(cmdlines[pid], "-avd", launch.AVD) {
			continue
		}
		if owned(pid) {
			report.Found = append(report.Found, pid)
		} else {
			report.Refused = append(report.Refused, pid)
		}
	}
	if len(report.Found) == 0 {
		if len(report.Refused) > 0 {
			return report, fmt.Errorf("avd %q: pids %v: %w", launch.AVD, report.Refused, ErrOwnershipUnproven)
		}
		return report, nil
	}

	// signal re-proves ownership immediately before signalling.
	signal := func(pid int, sig syscall.Signal) bool {
		return owned(pid) && k.Signal(pid, sig) == nil
	}
	// remaining waits up to d and returns the PIDs that still exist and are
	// still provably ours. A PID that no longer proves ownership has exited
	// (or been reused) and is never signalled again.
	remaining := func(pids []int, d time.Duration) ([]int, error) {
		deadline := time.Now().Add(d)
		for {
			var left []int
			for _, pid := range pids {
				if k.Exists(pid) && owned(pid) {
					left = append(left, pid)
				}
			}
			if len(left) == 0 || !time.Now().Before(deadline) {
				return left, nil
			}
			pids = left
			select {
			case <-ctx.Done():
				return left, ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
	}

	for _, pid := range report.Found {
		signal(pid, syscall.SIGTERM)
	}
	stragglers, err := remaining(report.Found, grace)
	if err != nil {
		report.Surviving = stragglers
		return report, err
	}
	isStraggler := make(map[int]bool, len(stragglers))
	for _, pid := range stragglers {
		isStraggler[pid] = true
	}
	for _, pid := range report.Found {
		if !isStraggler[pid] {
			report.TerminatedTERM = append(report.TerminatedTERM, pid)
		}
	}
	var killed []int
	for _, pid := range stragglers {
		if signal(pid, syscall.SIGKILL) {
			killed = append(killed, pid)
		}
	}
	left, err := remaining(stragglers, 5*time.Second)
	isLeft := make(map[int]bool, len(left))
	for _, pid := range left {
		isLeft[pid] = true
	}
	for _, pid := range killed {
		if !isLeft[pid] {
			report.KilledKILL = append(report.KilledKILL, pid)
		}
	}
	report.Surviving = left
	return report, err
}
