package emulator

// Positive side of the ownership rule, with real decoy processes: a launch we
// can prove is stopped, and only that one.

import (
	"context"
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// onlyPIDs and guardSet are onlyPID and guardKiller for several decoys.
type onlyPIDs struct {
	inner procWalker
	pids  map[int]bool
}

func (o onlyPIDs) PidComms() (map[int]string, error) {
	all, err := o.inner.PidComms()
	out := map[int]string{}
	for pid := range o.pids {
		if c, ok := all[pid]; ok {
			out[pid] = c
		}
	}
	return out, err
}

func (o onlyPIDs) PidCmdlines() (map[int][]string, error) {
	all, err := o.inner.PidCmdlines()
	out := map[int][]string{}
	for pid := range o.pids {
		out[pid] = all[pid]
	}
	return out, err
}

func (o onlyPIDs) PidHasEnv(pid int, entry string) bool {
	r, ok := o.inner.(envReader)
	return ok && o.pids[pid] && r.PidHasEnv(pid, entry)
}

type guardSet struct {
	t    *testing.T
	pids map[int]bool
}

func (g guardSet) Signal(pid int, sig syscall.Signal) error {
	if !g.pids[pid] {
		g.t.Errorf("refusing to signal pid %d: not a decoy", pid)
		return syscall.EPERM
	}
	return osKiller{}.Signal(pid, sig)
}

func (g guardSet) Exists(pid int) bool { return osKiller{}.Exists(pid) }

// Two decoys run the same AVD; only the one carrying our token is stopped.
func TestOwnership_ReapStopsOnlyOurLaunch(t *testing.T) {
	avd := randomName(t)
	ours := OwnedLaunch{AVD: avd, Token: randomName(t)}
	mine := startDecoy(t, avd, "47230", ours.envEntry())
	other := startDecoy(t, avd, "47232", LaunchEnvVar+"="+randomName(t))
	set := map[int]bool{mine.pid: true, other.pid: true}
	w := onlyPIDs{newOSProcWalker(runtime.GOOS), set}

	report, err := reapOwned(context.Background(), ours, w, guardSet{t, set}, 5*time.Second)

	require.NoError(t, err)
	assert.Equal(t, []int{mine.pid}, report.Found)
	assert.Equal(t, []int{other.pid}, report.Refused)
	assert.Empty(t, report.Surviving)
	assert.False(t, mine.alive(), "our launch must be stopped")
	assert.True(t, other.alive(), "another launch of the same AVD must survive")
}

// The right token with another AVD name is not enough either.
func TestOwnership_ReapNeedsTheAVDName(t *testing.T) {
	ours := OwnedLaunch{AVD: randomName(t), Token: randomName(t)}
	d := startDecoy(t, randomName(t), "47234", ours.envEntry())
	w := onlyPID{inner: newOSProcWalker(runtime.GOOS), pid: d.pid}

	report, err := reapOwned(context.Background(), ours, w, guardKiller{t, d.pid}, time.Second)

	require.NoError(t, err)
	assert.Empty(t, report.Found)
	assert.True(t, d.alive())
}

// decoyLauncher plays the SDK launcher: it starts a real decoy through the
// production StartWithEnv, and makes adb list a console port afterwards.
type decoyLauncher struct {
	t       *testing.T
	bin     string
	started bool
}

func (l *decoyLauncher) Execute(_ context.Context, _ string, args ...string) ([]byte, error) {
	if strings.Join(args, " ") == "devices" && l.started {
		return []byte("List of devices attached\nemulator-47240\tdevice\n"), nil
	}
	return []byte("List of devices attached\n"), nil
}

func (l *decoyLauncher) Start(context.Context, string, ...string) error {
	l.t.Error("Boot must use StartWithEnv when the executor offers it")
	return nil
}

func (l *decoyLauncher) StartWithEnv(ctx context.Context, env []string, _ string, args ...string) error {
	l.started = true
	argv := append([]string{"-test.run=^TestHelperDecoyProcess$", "--"}, args...)
	return osExecutor{}.StartWithEnv(ctx, append(env, decoyEnv+"=1"), l.bin, argv...)
}

// Boot records its launch; Teardown stops exactly that process, and a second
// Teardown of the same port is refused.
func TestOwnership_BootThenTeardownStopsOurProcessOnly(t *testing.T) {
	if os.Getenv(decoyEnv) == "1" {
		// SKIP-OK: recursion guard, active only inside a decoy child process (CONTAINERS_TEST_DECOY=1, set by the launcher in ownership_decoy_test.go); the parent run of this test is not skipped and runs for real in `go test ./pkg/emulator`
		t.Skip("inside a decoy")
	}
	prevHygiene := adbHygieneHook
	adbHygieneHook = func(context.Context, string, CommandExecutor) ADBHygieneResult {
		return ADBHygieneResult{}
	}
	defer func() { adbHygieneHook = prevHygiene }()

	avd := randomName(t)
	bystander := startDecoy(t, avd, "47242")
	em := &AndroidEmulator{executor: &decoyLauncher{t: t, bin: decoyBinary(t)}, androidSdkRoot: "/opt/android-sdk"}
	boot, err := em.Boot(context.Background(), AVD{Name: avd}, true)
	require.NoError(t, err)
	require.NotEmpty(t, boot.LaunchToken)

	// Restrict the code under test to the bystander and our own launch.
	real := newOSProcWalker(runtime.GOOS)
	comms, err := real.PidComms()
	require.NoError(t, err)
	entry := LaunchEnvVar + "=" + boot.LaunchToken
	set := map[int]bool{bystander.pid: true}
	launched := 0
	for pid, comm := range comms {
		if strings.HasPrefix(comm, "qemu-system-") && real.(envReader).PidHasEnv(pid, entry) {
			set[pid], launched = true, pid
		}
	}
	require.NotZero(t, launched, "the launched process must carry the token")
	defer func() {
		if real.(envReader).PidHasEnv(launched, entry) {
			_ = syscall.Kill(launched, syscall.SIGKILL)
		}
	}()
	prevDeps, prevGrace := processDeps, teardownGracePeriod
	processDeps = func() (procWalker, killer) { return onlyPIDs{real, set}, guardSet{t, set} }
	teardownGracePeriod = 5 * time.Second
	defer func() { processDeps, teardownGracePeriod = prevDeps, prevGrace }()

	require.NoError(t, em.Teardown(context.Background(), boot.ADBPort))

	assert.False(t, real.(envReader).PidHasEnv(launched, entry), "our emulator must have exited")
	assert.True(t, bystander.alive(), "the bystander must survive")
	assert.ErrorIs(t, em.Teardown(context.Background(), boot.ADBPort), ErrOwnershipUnproven)
}

// fadingProof proves ownership until the first signal, like a PID that exits
// and is reused: it still "exists" but no longer carries the token.
type fadingProof struct {
	fakeWalkerOwned
	signals []syscall.Signal
}

type fakeWalkerOwned struct{ proven *bool }

func (f fakeWalkerOwned) PidComms() (map[int]string, error) {
	return map[int]string{4242: "qemu-system-x86_64"}, nil
}

func (f fakeWalkerOwned) PidCmdlines() (map[int][]string, error) {
	return map[int][]string{4242: {"qemu-system-x86_64", "-avd", "a"}}, nil
}

func (f fakeWalkerOwned) PidHasEnv(int, string) bool { return *f.proven }

func (p *fadingProof) Signal(_ int, sig syscall.Signal) error {
	p.signals = append(p.signals, sig)
	*p.proven = false
	return nil
}

func (p *fadingProof) Exists(int) bool { return true }

// Ownership is proved again before every signal.
func TestOwnership_ReusedPIDIsNotSignalledAgain(t *testing.T) {
	proven := true
	p := &fadingProof{fakeWalkerOwned: fakeWalkerOwned{&proven}}

	_, err := reapOwned(context.Background(), OwnedLaunch{AVD: "a", Token: "t"}, p, p, 300*time.Millisecond)

	require.NoError(t, err)
	assert.Equal(t, []syscall.Signal{syscall.SIGTERM}, p.signals)
}

// The BSD walker matches the exact environment field, not a substring.
func TestOwnership_PsWalkerPidHasEnvIsExact(t *testing.T) {
	w := psWalker{exec: &consoleOutput{"qemu-system-aarch64 -avd a HOME=/h " + LaunchEnvVar + "=abcdef\n"}}
	assert.True(t, w.PidHasEnv(1, LaunchEnvVar+"=abcdef"))
	assert.False(t, w.PidHasEnv(1, LaunchEnvVar+"=abc"))
}

type consoleOutput struct{ out string }

func (c *consoleOutput) Execute(context.Context, string, ...string) ([]byte, error) {
	return []byte(c.out), nil
}
