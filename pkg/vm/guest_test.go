package vm

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"golang.org/x/crypto/ssh"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func pwFile(t *testing.T, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "pw")
	require.NoError(t, os.WriteFile(p, []byte("s3cret-value\n"), mode))
	require.NoError(t, os.Chmod(p, mode))
	return p
}

func TestNewGuest_RejectsWorldReadablePasswordFile(t *testing.T) {
	_, err := NewGuest(GuestConfig{OS: GuestWindows, User: "u", PasswordFile: pwFile(t, 0o644), Port: 1})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "s3cret")
}

func TestNewGuest_RejectsUnknownOS(t *testing.T) {
	_, err := NewGuest(GuestConfig{OS: "plan9", User: "u", PasswordFile: pwFile(t, 0o600), Port: 1})
	require.Error(t, err)
}

func decodePS(t *testing.T, cmd string) string {
	t.Helper()
	f := strings.Fields(cmd)
	raw, err := base64.StdEncoding.DecodeString(f[len(f)-1])
	require.NoError(t, err)
	u := make([]uint16, len(raw)/2)
	for i := range u {
		u[i] = uint16(raw[2*i]) | uint16(raw[2*i+1])<<8
	}
	return string(utf16.Decode(u))
}

type sshCapture struct {
	mu    sync.Mutex
	cmd   string
	stdin []byte
}

func captureServer(t *testing.T, c *sshCapture, reply []byte, code uint32) int {
	t.Helper()
	return startSSHServer(t, sshServerOpts{sessionHandler: func(t *testing.T, ch ssh.Channel, reqs <-chan *ssh.Request) {
		cmd, ok := readExecCommand(reqs)
		if !ok {
			return
		}
		in, _ := io.ReadAll(ch)
		c.mu.Lock()
		c.cmd, c.stdin = cmd, in
		c.mu.Unlock()
		_, _ = ch.Write(reply)
		sendExitStatus(ch, code)
		_ = ch.Close()
	}})
}

func winGuest(t *testing.T, port int) *Guest {
	t.Helper()
	g, err := NewGuest(GuestConfig{OS: GuestWindows, User: "Administrator", PasswordFile: pwFile(t, 0o600), Port: port})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, g.Connect(ctx, 5*time.Second))
	t.Cleanup(func() { _ = g.Close() })
	return g
}

func TestGuestRun_WindowsSendsScriptOnStdinNotArgv(t *testing.T) {
	c := &sshCapture{}
	g := winGuest(t, captureServer(t, c, []byte("out"), 3))
	stdout, _, code, err := g.Run(context.Background(), "Write-Output hi", map[string]string{"A": "it's ‘q’"}, 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, "out", stdout)
	assert.Equal(t, 3, code)
	assert.True(t, strings.HasPrefix(c.cmd, "powershell -NoProfile -NonInteractive"))
	assert.NotContains(t, c.cmd, "Write-Output")
	assert.Contains(t, decodePS(t, c.cmd), "[Console]::OpenStandardInput")
	assert.Equal(t, "$env:A = 'it''s ‘‘q’’'\nWrite-Output hi", string(c.stdin))
}

func TestGuestRun_WindowsRejectsBadEnvName(t *testing.T) {
	g := winGuest(t, captureServer(t, &sshCapture{}, nil, 0))
	_, _, _, err := g.Run(context.Background(), "x", map[string]string{"A;rm": "1"}, time.Second)
	require.Error(t, err)
}

// winServer emulates Windows OpenSSH: scp.exe for file bytes, PowerShell for
// everything else. reported overrides the guest-side "length hash" answer.
type winServer struct {
	mu       sync.Mutex
	commands []string
	received []byte
	serve    []byte
	reported string
}

func (w *winServer) start(t *testing.T) int {
	t.Helper()
	return startSSHServer(t, sshServerOpts{sessionHandler: func(t *testing.T, ch ssh.Channel, reqs <-chan *ssh.Request) {
		cmd, ok := readExecCommand(reqs)
		if !ok {
			return
		}
		defer ch.Close()
		w.mu.Lock()
		w.commands = append(w.commands, cmd)
		w.mu.Unlock()
		r := bufio.NewReader(ch)
		ack := func() { _, _ = ch.Write([]byte{0}) }
		switch {
		case strings.HasPrefix(cmd, "scp -t "):
			ack()
			var mode string
			var n int
			var name string
			header, _ := r.ReadString('\n')
			_, _ = fmt.Sscanf(header, "%s %d %s", &mode, &n, &name)
			ack()
			data := make([]byte, n)
			_, _ = io.ReadFull(r, data)
			_, _ = r.ReadByte()
			w.mu.Lock()
			w.received = data
			w.mu.Unlock()
			ack()
		case strings.HasPrefix(cmd, "scp -f "):
			_, _ = r.ReadByte()
			if w.serve == nil {
				_, _ = ch.Write([]byte("\x01no such file\n"))
				sendExitStatus(ch, 1)
				return
			}
			_, _ = fmt.Fprintf(ch, "C0666 %d f\n", len(w.serve))
			_, _ = r.ReadByte()
			_, _ = ch.Write(w.serve)
			_, _ = r.ReadByte()
		default:
			_, _ = io.ReadAll(r)
			answer := w.reported
			if answer == "" {
				w.mu.Lock()
				data := w.received
				if data == nil {
					data = w.serve
				}
				answer = fmt.Sprintf("%d %X", len(data), sha256.Sum256(data))
				w.mu.Unlock()
			}
			_, _ = ch.Write([]byte(answer + "\r\n"))
		}
		sendExitStatus(ch, 0)
	}})
}

func TestGuestUpload_WindowsUsesSCPAndVerifiesHash(t *testing.T) {
	data := bytes.Repeat([]byte{0, 1, '\r', '\n', 0xff}, 60_000) // > one pipe buffer
	src := filepath.Join(t.TempDir(), "f")
	require.NoError(t, os.WriteFile(src, data, 0o600))
	w := &winServer{}
	g := winGuest(t, w.start(t))
	require.NoError(t, g.Upload(context.Background(), src, `C:\t dir\o'k.bin`))
	assert.Equal(t, data, w.received)
	assert.Contains(t, w.commands, `scp -t -- "C:/t dir"`)

	bad := &winServer{reported: "5 00"}
	require.ErrorContains(t, winGuest(t, bad.start(t)).Upload(context.Background(), src, `C:\x`), "mismatch")
}

func TestGuestTransfers_WindowsRejectUnquotablePaths(t *testing.T) {
	g := winGuest(t, (&winServer{}).start(t))
	for _, p := range []string{`C:\a"b`, `C:\%TEMP%\x`, "C:\\a\nb"} {
		assert.Error(t, g.Upload(context.Background(), "/etc/hostname", p), p)
		assert.Error(t, g.Download(context.Background(), p, filepath.Join(t.TempDir(), "d")), p)
	}
}

func TestGuestDownload_WindowsVerifiesAndLeavesNothingOnFailure(t *testing.T) {
	w := &winServer{serve: []byte{9, 0, 8}}
	dst := filepath.Join(t.TempDir(), "d")
	require.NoError(t, winGuest(t, w.start(t)).Download(context.Background(), `C:\a`, dst))
	b, _ := os.ReadFile(dst)
	assert.Equal(t, []byte{9, 0, 8}, b)

	for _, srv := range []*winServer{{}, {serve: []byte{1}, reported: "9 00"}} {
		dir := t.TempDir()
		require.Error(t, winGuest(t, srv.start(t)).Download(context.Background(), `C:\a`, filepath.Join(dir, "d")))
		left, _ := os.ReadDir(dir)
		assert.Empty(t, left, "no partial artifact on failure")
	}
}

// Windows OpenSSH stalls when PowerShell reads a large stdin.
func TestGuestRun_WindowsRefusesOversizeScript(t *testing.T) {
	g := winGuest(t, (&winServer{}).start(t))
	_, _, _, err := g.Run(context.Background(), strings.Repeat("#", 40<<10), nil, time.Second)
	require.ErrorContains(t, err, "too large")
}

func TestGeneratePasswordFile_ModeComplexityNoOverwrite(t *testing.T) {
	p := filepath.Join(t.TempDir(), "pw")
	require.NoError(t, GeneratePasswordFile(p))
	st, err := os.Stat(p)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	b, _ := os.ReadFile(p)
	s := strings.TrimSpace(string(b))
	assert.GreaterOrEqual(t, len(s), 24)
	for _, class := range []string{"ABCDEFGHJKLMNPQRSTUVWXYZ", "abcdefghijkmnpqrstuvwxyz", "23456789", "-_.+"} {
		assert.True(t, strings.ContainsAny(s, class), "missing class")
	}
	require.Error(t, GeneratePasswordFile(p))
}

func TestCreateOverlayArgs(t *testing.T) {
	assert.Equal(t,
		[]string{"create", "-q", "-f", "qcow2", "-F", "qcow2", "-b", "/g/base.qcow2", "/w/o.qcow2"},
		overlayArgs("/g/base.qcow2", "/w/o.qcow2"))
}

// A forwarded port can accept while the guest is not answering; the handshake
// must still honour its timeout.
func TestRealSSHClient_Authenticate_SilentServerTimesOut(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	done := make(chan error, 1)
	go func() {
		done <- newRealSSHClient("u", "").Authenticate(context.Background(), l.Addr().(*net.TCPAddr).Port, 500*time.Millisecond)
	}()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("handshake ignored its timeout")
	}
}
