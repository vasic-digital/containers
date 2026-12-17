package vm

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seqProcWalker returns each snapshot once, then repeats the last one.
type seqProcWalker struct{ snapshots []map[int][]string }

func (w *seqProcWalker) PidCmdlines() (map[int][]string, error) {
	s := w.snapshots[0]
	if len(w.snapshots) > 1 {
		w.snapshots = w.snapshots[1:]
	}
	return s, nil
}

// noQEMUProcesses keeps a Teardown test from seeing the host's processes.
func noQEMUProcesses(t *testing.T) {
	t.Helper()
	useProcSnapshots(t, map[int][]string{})
}

func useProcSnapshots(t *testing.T, snapshots ...map[int][]string) {
	t.Helper()
	prev, prevGrace := teardownProcWalker, teardownGracePeriod
	teardownProcWalker = &seqProcWalker{snapshots: snapshots}
	teardownGracePeriod = 50 * time.Millisecond
	t.Cleanup(func() { teardownProcWalker, teardownGracePeriod = prev, prevGrace })
}

func qemuOn14444(pid int) map[int][]string {
	return map[int][]string{pid: {"qemu-system-x86_64", "-qmp", "tcp:127.0.0.1:14444,server,nowait"}}
}

func teardownWithKill(t *testing.T, report KillReport) (kills int, err error) {
	t.Helper()
	prev := killByPortHook
	killByPortHook = func(context.Context, int) (KillReport, error) { kills++; return report, nil }
	t.Cleanup(func() { killByPortHook = prev })
	v := newQEMUVMWithDeps(&fakeProcessRunner{}, &fakeSSHClient{}, &fakeQMPClient{}, true)
	err = v.Teardown(context.Background(), 14444, 10022)
	return kills, err
}

func TestTeardown_GuestPoweredOffIsSuccess(t *testing.T) {
	useProcSnapshots(t, qemuOn14444(42), map[int][]string{})
	_, err := teardownWithKill(t, KillReport{})
	require.NoError(t, err)
}

func TestTeardown_NeverMatchedStaysAnError(t *testing.T) {
	noQEMUProcesses(t)
	_, err := teardownWithKill(t, KillReport{})
	require.ErrorContains(t, err, "did not exit")
}

// A later VM that reuses the port during the grace period is not ours.
func TestTeardown_PortReusedByAnotherProcessIsNotKilled(t *testing.T) {
	useProcSnapshots(t, qemuOn14444(42), qemuOn14444(43))
	kills, err := teardownWithKill(t, KillReport{Matched: 1, Sigtermed: []int{43}})
	require.NoError(t, err)
	assert.Zero(t, kills)
}

func TestTeardown_StillRunningIsKilled(t *testing.T) {
	useProcSnapshots(t, qemuOn14444(42))
	kills, err := teardownWithKill(t, KillReport{Matched: 1, Sigtermed: []int{42}})
	require.NoError(t, err)
	assert.Equal(t, 1, kills)
}

// quitOnPowerdown stands in for a guest that honours ACPI powerdown: under -S
// no guest runs, so QEMU is told to quit over the same QMP connection.
type quitOnPowerdown struct{ realQMPClient }

func (q *quitOnPowerdown) SystemPowerdown(context.Context) error {
	_, err := q.conn.Write([]byte("{\"execute\":\"quit\"}\n"))
	if err == nil {
		_, err = q.readCommandResponse()
	}
	return err
}

type pausedRunner struct{ osProcessRunner }

func (p pausedRunner) StartDetached(name string, args ...string) error {
	return p.osProcessRunner.StartDetached(name, append(args, "-S")...)
}

// Real QEMU, real /proc: Boot, then a Teardown in which the machine exits.
func TestQEMUVM_TeardownOfExitingQEMUSucceeds(t *testing.T) {
	if _, err := exec.LookPath("qemu-system-x86_64"); err != nil {
		t.Skip("qemu-system-x86_64 not installed") // SKIP-OK: topology
	}
	disk := filepath.Join(t.TempDir(), "d.img")
	require.NoError(t, os.WriteFile(disk, make([]byte, 1<<20), 0o600))
	prevGrace := teardownGracePeriod
	teardownGracePeriod = 2 * time.Second
	defer func() { teardownGracePeriod = prevGrace }()

	v := newQEMUVMWithDeps(pausedRunner{}, &fakeSSHClient{}, &quitOnPowerdown{}, false)
	v.nextSSHPort.Store(int32(loopbackPort(t)))
	v.nextMonPort.Store(int32(loopbackPort(t)))
	boot, err := v.Boot(context.Background(), VMConfig{Target: VMTarget{ID: "t", Arch: "x86_64"}, QCowPath: disk})
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = KillByQEMUMonitorPort(context.Background(), boot.MonitorPort) })

	require.NoError(t, v.Teardown(context.Background(), boot.MonitorPort, boot.SSHPort))
}
