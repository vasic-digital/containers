package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"digital.vasic.containers/pkg/vm"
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
	st, err := os.Stat(filepath.Join(out, vm.HostKeyFileName))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("pinned host key not recorded 0600: %v", err)
	}
	// An interrupted install must not vouch for an image: no EXPIRES marker.
	if _, err := os.Stat(filepath.Join(out, ExpiresFileName)); !os.IsNotExist(err) {
		t.Fatalf("EXPIRES written for an interrupted install (stat err %v)", err)
	}
}

// Without a pinned host key nothing may be booted or sent.
func TestSession_FailsClosedWithoutPinnedHostKey(t *testing.T) {
	golden, work := t.TempDir(), filepath.Join(t.TempDir(), "w")
	code, err := run([]string{"session", "-golden", golden, "-work", work, "-sock-dir", t.TempDir()})
	if code != 2 || err == nil || !strings.Contains(err.Error(), "host key") {
		t.Fatalf("code=%d err=%v, want 2 and a host key error", code, err)
	}
	if _, err := os.Stat(work); !os.IsNotExist(err) {
		t.Fatalf("work directory created before the pin was checked (stat err %v)", err)
	}
}

// With one tolerated mismatch (a session) the wait ends at once; the machine
// is never consulted.
func TestWaitLogin_HostKeyMismatchIsFatal(t *testing.T) {
	_, serverKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { _, _, _, _ = ssh.NewServerConn(c, cfg); _ = c.Close() }()
		}
	}()
	pin := filepath.Join(t.TempDir(), vm.HostKeyFileName)
	if _, err := vm.GenerateHostKey(pin); err != nil { // a different key
		t.Fatal(err)
	}
	g, err := vm.NewGuest(vm.GuestConfig{OS: vm.GuestWindows, User: "u", HostKeyFile: pin,
		Port: l.Addr().(*net.TCPAddr).Port})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := waitLogin(ctx, nil, g, "", 1); !errors.Is(err, vm.ErrHostKeyMismatch) {
		t.Fatalf("err=%v, want a host key mismatch", err)
	}
}
