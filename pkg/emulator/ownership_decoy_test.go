package emulator

// These tests use REAL processes and REAL signals, on decoys that this test
// binary starts itself. Two safety belts make it impossible to reach any other
// process, including when the code under test is wrong: onlyPID hides every
// other process from enumeration, and guardKiller fails the test instead of
// signalling a PID that is not the decoy's.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const decoyEnv = "CONTAINERS_TEST_DECOY"

// TestHelperDecoyProcess is not a test: it is the body of a decoy process.
func TestHelperDecoyProcess(t *testing.T) {
	if os.Getenv(decoyEnv) != "1" {
		// SKIP-OK: re-exec helper, not a test: its body runs only in the decoy child where CONTAINERS_TEST_DECOY=1; the tests that launch it (TestOwnership_*) run for real in every normal `go test ./pkg/emulator`
		t.Skip("helper process body")
	}
	time.Sleep(2 * time.Minute)
}

type decoy struct {
	pid    int
	exited chan struct{}
}

func (d decoy) alive() bool {
	select {
	case <-d.exited:
		return false
	case <-time.After(500 * time.Millisecond):
		return true
	}
}

// decoyBinary copies this test binary to a file whose name passes the
// "qemu-system-" process-class filter.
func decoyBinary(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	src, err := os.Open(self)
	require.NoError(t, err)
	defer src.Close()
	dst := filepath.Join(t.TempDir(), "qemu-system-decoy")
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY, 0o700)
	require.NoError(t, err)
	_, err = io.Copy(out, src)
	require.NoError(t, err)
	require.NoError(t, out.Close())
	return dst
}

// startDecoy starts a decoy that carries `-avd <avd> -port <port>` in argv.
// extraEnv is appended to its environment.
func startDecoy(t *testing.T, avd, port string, extraEnv ...string) decoy {
	t.Helper()
	cmd := exec.Command(decoyBinary(t),
		"-test.run=^TestHelperDecoyProcess$", "--", "-avd", avd, "-port", port)
	cmd.Env = append(append(os.Environ(), decoyEnv+"=1"), extraEnv...)
	require.NoError(t, cmd.Start())
	d := decoy{pid: cmd.Process.Pid, exited: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(d.exited) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-d.exited
	})
	require.True(t, d.alive(), "decoy must be running before the code under test")
	return d
}

type onlyPID struct {
	inner procWalker
	pid   int
}

func (o onlyPID) PidComms() (map[int]string, error) {
	all, err := o.inner.PidComms()
	if err != nil {
		return nil, err
	}
	return map[int]string{o.pid: all[o.pid]}, nil
}

func (o onlyPID) PidCmdlines() (map[int][]string, error) {
	all, err := o.inner.PidCmdlines()
	if err != nil {
		return nil, err
	}
	return map[int][]string{o.pid: all[o.pid]}, nil
}

func (o onlyPID) PidHasEnv(pid int, entry string) bool {
	r, ok := o.inner.(envReader)
	return ok && pid == o.pid && r.PidHasEnv(pid, entry)
}

type guardKiller struct {
	t   *testing.T
	pid int
}

func (g guardKiller) Signal(pid int, sig syscall.Signal) error {
	if pid != g.pid {
		g.t.Errorf("refusing to signal pid %d: not the decoy %d", pid, g.pid)
		return syscall.EPERM
	}
	return osKiller{}.Signal(pid, sig)
}

func (g guardKiller) Exists(pid int) bool { return osKiller{}.Exists(pid) }

func randomName(t *testing.T) string {
	t.Helper()
	b := make([]byte, 8)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return "decoy-avd-" + hex.EncodeToString(b)
}

// A process this run did not launch must survive even though its argv
// matches the port.
func TestOwnership_KillByPortSparesUnlaunchedProcess(t *testing.T) {
	d := startDecoy(t, randomName(t), "47214")
	w := onlyPID{inner: newOSProcWalker(runtime.GOOS), pid: d.pid}

	_, _ = killByPortWithDeps(context.Background(), 47214, w, guardKiller{t, d.pid})

	assert.True(t, d.alive(), "KillByPort signalled a process this run did not launch")
}

// The same AVD name is not proof of launch: another run can use it.
func TestOwnership_CleanupSparesUnlaunchedProcessWithSameAVD(t *testing.T) {
	avd := randomName(t)
	d := startDecoy(t, avd, "47216")
	w := onlyPID{inner: newOSProcWalker(runtime.GOOS), pid: d.pid}

	_, _ = cleanupWithDeps(context.Background(), avd, w, guardKiller{t, d.pid})

	assert.True(t, d.alive(), "Cleanup signalled a process this run did not launch")
}
