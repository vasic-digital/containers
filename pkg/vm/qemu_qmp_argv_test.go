package vm

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func loopbackPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// bootArgv returns the argv Boot would launch, and its monitor port.
func bootArgv(t *testing.T, disk string) ([]string, int) {
	t.Helper()
	procs := &fakeProcessRunner{}
	v := newQEMUVMWithDeps(procs, &fakeSSHClient{}, &fakeQMPClient{}, false)
	v.nextSSHPort.Store(int32(loopbackPort(t)))
	mon := loopbackPort(t)
	v.nextMonPort.Store(int32(mon))
	_, err := v.Boot(context.Background(), VMConfig{Target: VMTarget{ID: "t", Arch: "x86_64"}, QCowPath: disk})
	require.NoError(t, err)
	require.Len(t, procs.startedCmds, 1)
	return procs.startedCmds[0][1:], mon
}

// The argv Boot emits must serve the protocol the client speaks. It runs
// under -S: the guest CPU never executes.
func TestQEMUVM_BootArgvServesQMP(t *testing.T) {
	bin, err := exec.LookPath("qemu-system-x86_64")
	if err != nil {
		t.Skip("qemu-system-x86_64 not installed") // SKIP-OK: topology
	}
	dir := t.TempDir()
	disk := filepath.Join(dir, "d.img")
	require.NoError(t, os.WriteFile(disk, make([]byte, 1<<20), 0o600))
	args, mon := bootArgv(t, disk)

	cmd := exec.Command(bin, append(args, "-S")...)
	stderr := &tailBuffer{}
	cmd.Stderr = stderr
	require.NoError(t, cmd.Start())
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	q := &realQMPClient{}
	for {
		if err = q.Dial(ctx, mon, time.Second); err == nil || ctx.Err() != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	require.NoError(t, err, "dial; qemu stderr: %s", stderr.String())
	defer func() { _ = q.Close() }()
	shot := filepath.Join(dir, "shot.ppm")
	require.NoError(t, q.Screendump(ctx, shot))
	data, err := os.ReadFile(shot)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(data), "P6"), "not a PPM")
}

// The stuck-VM fallback matches argv literally, so it must follow Boot.
func TestKillByQEMUMonitorPort_MatchesBootArgv(t *testing.T) {
	args, mon := bootArgv(t, "/d.qcow2")
	walker := &fakeVMProcWalker{cmdlines: map[int][]string{42: append([]string{"qemu-system-x86_64"}, args...)}}
	rep, err := killByQEMUMonitorPortWithDeps(context.Background(), mon, walker, newFakeVMKiller())
	require.NoError(t, err)
	assert.Equal(t, 1, rep.Matched)
}
