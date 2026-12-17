package vm

import (
	"context"
	"crypto/ed25519"
	cryptorand "crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func pinFile(t *testing.T, key ssh.PublicKey) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "host.pub")
	require.NoError(t, os.WriteFile(p, ssh.MarshalAuthorizedKey(key), 0o600))
	return p
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(cryptorand.Reader)
	require.NoError(t, err)
	s, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	return s
}

func connectPinned(t *testing.T, port int, pin string) error {
	t.Helper()
	g, err := NewGuest(GuestConfig{OS: GuestWindows, User: "Administrator",
		PasswordFile: pwFile(t, 0o600), HostKeyFile: pin, Port: port})
	require.NoError(t, err)
	t.Cleanup(func() { _ = g.Close() })
	return g.Connect(context.Background(), 5*time.Second)
}

func TestGuestConnect_PinnedHostKeyMatches(t *testing.T) {
	for name, signer := range map[string]ssh.Signer{"ed25519": newSigner(t), "rsa": testHostSigner()} {
		var seen atomic.Int32
		port := startSSHServer(t, sshServerOpts{hostSigner: signer, passwords: &seen})
		require.NoError(t, connectPinned(t, port, pinFile(t, signer.PublicKey())), name)
		assert.Equal(t, int32(1), seen.Load(), name)
	}
}

// A process that took the forwarded port must never receive the password.
func TestGuestConnect_HostKeyMismatchSendsNoPassword(t *testing.T) {
	for name, server := range map[string]ssh.Signer{
		"same type": newSigner(t), "other type": testHostSigner(),
	} {
		var seen atomic.Int32
		port := startSSHServer(t, sshServerOpts{hostSigner: server, passwords: &seen})
		err := connectPinned(t, port, pinFile(t, newSigner(t).PublicKey()))
		require.ErrorIs(t, err, ErrHostKeyMismatch, name)
		assert.NotContains(t, err.Error(), "s3cret", name)
		assert.Zero(t, seen.Load(), name)
	}
}

func TestGuest_WaitForLoginStopsOnMismatch(t *testing.T) {
	port := startSSHServer(t, sshServerOpts{hostSigner: newSigner(t)})
	g, err := NewGuest(GuestConfig{OS: GuestLinux, User: "u", HostKeyFile: pinFile(t, newSigner(t).PublicKey()), Port: port})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.ErrorIs(t, g.WaitForLogin(ctx, time.Minute), ErrHostKeyMismatch)
	assert.NoError(t, ctx.Err())
}

func TestNewGuest_FailsClosedWithoutUsableHostKey(t *testing.T) {
	dir := t.TempDir()
	junk := filepath.Join(dir, "junk")
	require.NoError(t, os.WriteFile(junk, []byte("not a key\n"), 0o600))
	open := pinFile(t, newSigner(t).PublicKey())
	require.NoError(t, os.Chmod(open, 0o666))
	for name, pin := range map[string]string{
		"unset": "", "absent": filepath.Join(dir, "none"), "junk": junk, "writable by others": open,
	} {
		_, err := NewGuest(GuestConfig{OS: GuestWindows, User: "u", PasswordFile: pwFile(t, 0o600), HostKeyFile: pin, Port: 1})
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "host key", name)
	}
}

// The unpinned client (QEMUVM path) must refuse to send a real password.
func TestRealSSHClient_UnpinnedNeverSendsPassword(t *testing.T) {
	var seen atomic.Int32
	port := startSSHServer(t, sshServerOpts{passwords: &seen})
	c := newRealSSHClient("u", "")
	c.password = "s3cret-value"
	require.ErrorContains(t, c.Authenticate(context.Background(), port, time.Second), "host key")
	assert.Zero(t, seen.Load())
}

func TestGenerateHostKey_PinsWhatOpenSSHCanLoad(t *testing.T) {
	dir := t.TempDir()
	pin := filepath.Join(dir, HostKeyFileName)
	require.NoError(t, os.WriteFile(pin, []byte("stale"), 0o644))
	private, err := GenerateHostKey(pin)
	require.NoError(t, err)
	st, err := os.Stat(pin)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "only the public half is stored")

	signer, err := ssh.ParsePrivateKey(private)
	require.NoError(t, err)
	got, err := ReadHostKeyFile(pin)
	require.NoError(t, err)
	assert.Equal(t, signer.PublicKey().Marshal(), got.Marshal())

	bin, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("ssh-keygen not installed") // SKIP-OK: topology
	}
	key := filepath.Join(t.TempDir(), "k")
	require.NoError(t, os.WriteFile(key, private, 0o600))
	out, err := exec.Command(bin, "-y", "-f", key).Output()
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(ssh.MarshalAuthorizedKey(got)), strings.Join(strings.Fields(string(out))[:2], " ")))
}
