package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestMain lets the test binary stand in for the command in a subprocess.
func TestMain(m *testing.M) {
	if os.Getenv("VM_WINIMAGE_HELPER") == "1" {
		code, _ := run(os.Args[1:])
		os.Exit(code)
	}
	os.Exit(m.Run())
}

// The answer media holds the Administrator password: interrupting an install
// must still remove it.
func TestInstall_SIGTERMRemovesAnswerMedia(t *testing.T) {
	bin := t.TempDir()
	marker := filepath.Join(bin, "qemu-started")
	for name, body := range map[string]string{
		"qemu-img":           "exit 0",
		"xorriso":            "exit 0",
		"qemu-system-x86_64": ": > '" + marker + "'\nexec sleep 60",
		"swtpm": `for a; do case $a in type=unixio,path=*) : > "${a#*path=}";; esac; done
exec sleep 60`,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	vars := filepath.Join(bin, "vars")
	if err := os.WriteFile(vars, []byte("v"), 0o600); err != nil {
		t.Fatal(err)
	}
	sock, err := os.MkdirTemp("", "s") // unix socket paths must be short
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(sock) }()
	out := t.TempDir()

	cmd := exec.Command(os.Args[0], "install", "-iso", vars, "-dir", out,
		"-sock-dir", sock, "-vars-template", vars, "-firmware-code", vars)
	cmd.Env = append(os.Environ(), "VM_WINIMAGE_HELPER=1", "PATH="+bin+":"+os.Getenv("PATH"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	defer func() { _ = cmd.Process.Kill(); <-done }()

	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake qemu never started")
		}
	}
	media := filepath.Join(out, "unattend.iso")
	if _, err := os.Stat(media); err != nil {
		t.Fatalf("answer media missing during install: %v", err)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("install did not exit after SIGTERM")
	}
	if _, err := os.Stat(media); !os.IsNotExist(err) {
		t.Fatalf("answer media left behind (stat err %v)", err)
	}
}
