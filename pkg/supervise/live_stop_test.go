package supervise

import (
	"archive/tar"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// workload runs until SIGTERM and then exits 0, so only the supervision can
// make a stop end in "failed".
const workload = `package main

import ("os"; "os/signal"; "syscall")

func main() {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGTERM)
	<-c
}
`

// importWorkload builds a one-binary image offline and returns its reference.
func importWorkload(t *testing.T, podman, tag string) string {
	t.Helper()
	dir := t.TempDir()
	src, bin := filepath.Join(dir, "main.go"), filepath.Join(dir, "app")
	require.NoError(t, os.WriteFile(src, []byte(workload), 0o600))
	build := exec.Command(needTool(t, "go"), "build", "-o", bin, src)
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := build.CombinedOutput()
	require.NoError(t, err, string(out))
	body, err := os.ReadFile(bin)
	require.NoError(t, err)
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	require.NoError(t, w.WriteHeader(&tar.Header{Name: "app", Mode: 0o755, Size: int64(len(body))}))
	_, err = w.Write(body)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	img := "localhost/" + tag + ":test"
	imp := exec.Command(podman, "import", "-", img)
	imp.Stdin = &buf
	out, err = imp.CombinedOutput()
	require.NoError(t, err, string(out))
	t.Cleanup(func() { _ = exec.Command(podman, "rmi", "--force", img).Run() })
	return img
}

// A unit written by RenderUnit is started and stopped in the live user
// manager. The stop must run ExecStop= and end inactive/success: without
// Delegate=yes systemd cannot spawn it beside the --cgroups=split subcgroups
// ("Device or resource busy") and the unit ends failed/resources.
func TestLive_StopRunsExecStopAndEndsInactive(t *testing.T) {
	if testing.Short() {
		// SKIP-OK: starts a real unit and container; not for -short
		t.Skip("live systemd test skipped in -short mode")
	}
	podman, systemctl := needTool(t, "podman"), needTool(t, "systemctl")
	unitDir := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "systemd", "user")
	paths, err := exec.Command(systemctl, "--user", "show", "-p", "UnitPath", "--value").Output()
	if err != nil || !strings.Contains(" "+strings.TrimSpace(string(paths))+" ", " "+unitDir+" ") {
		// SKIP-OK: no user manager to talk to; reason printed in the skip message
		t.Skipf("no systemd user manager reading %s: %v", unitDir, err)
	}
	name := fmt.Sprintf("supervise-live-%d", os.Getpid())
	// The engine wrapper logs each call and its exit code. systemd's own record
	// cannot be used: it unloads a cleanly stopped unit, and with it the
	// ExecStop= result.
	dir := t.TempDir()
	engine, calls := filepath.Join(dir, "engine"), filepath.Join(dir, "calls")
	require.NoError(t, os.WriteFile(engine, []byte(fmt.Sprintf(
		"#!/bin/sh\n'%s' \"$@\"\nrc=$?\necho \"$1 $rc\" >>'%s'\nexit $rc\n", podman, calls)), 0o700))
	r, err := RenderUnit(Spec{Name: name, Executable: engine, Image: importWorkload(t, podman, name),
		Command: []string{"/app"}, Restart: Restart{Policy: RestartOnFailure}})
	require.NoError(t, err)
	p, err := Write(unitDir, r)
	require.NoError(t, err)
	unit := r.FileName
	ctl := func(args ...string) string {
		out, cerr := exec.Command(systemctl, append([]string{"--user"}, args...)...).CombinedOutput()
		assert.NoError(t, cerr, "%v: %s", args, out)
		return string(out)
	}
	t.Cleanup(func() {
		_ = exec.Command(systemctl, "--user", "stop", unit).Run()
		_ = exec.Command(podman, "rm", "--force", "--ignore", name).Run()
		_ = os.Remove(p)
		_ = exec.Command(systemctl, "--user", "reset-failed", unit).Run()
	})

	ctl("start", unit)
	require.Contains(t, ctl("show", "-p", "ActiveState", unit), "ActiveState=active")
	ctl("stop", unit)
	state := ctl("show", "-p", "ActiveState,Result", unit)
	assert.Contains(t, state, "ActiveState=inactive\n")
	assert.Contains(t, state, "Result=success\n")
	log, err := os.ReadFile(calls)
	require.NoError(t, err)
	assert.Equal(t, "run 0\nstop 0\nrm 0\n", string(log), "ExecStop= and ExecStopPost= must both run")
	assert.Error(t, exec.Command(podman, "container", "exists", name).Run(), "container left behind")
}
