package vm

// Guest SSH host keys are generated on the host and provisioned into the guest
// through the install media, so the key is pinned before the first connection:
// there is no trust-on-first-use, and a process that takes the forwarded port
// never receives a password.

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"
)

// HostKeyFileName is the pinned public key's name beside a golden image.
const HostKeyFileName = "ssh_host_ed25519_key.pub"

// ErrHostKeyMismatch means the server did not prove it holds the pinned key.
var ErrHostKeyMismatch = errors.New("vm: guest SSH host key does not match the pinned key " +
	"(another process may hold the forwarded port, or the guest was not provisioned with this key)")

// GenerateHostKey creates an ed25519 host key, records the public half at
// pubPath (0600, replacing any previous pin) and returns the private half in
// OpenSSH format for the guest. The private half is not stored.
func GenerateHostKey(pubPath string) ([]byte, error) {
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("vm: host key: %w", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("vm: host key: %w", err)
	}
	block, err := ssh.MarshalPrivateKey(private, "")
	if err != nil {
		return nil, fmt.Errorf("vm: host key: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(pubPath), ".hostkey-*") // 0600
	if err != nil {
		return nil, fmt.Errorf("vm: host key: %w", err)
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(ssh.MarshalAuthorizedKey(sshPub))
	if err = errors.Join(err, f.Close()); err != nil {
		return nil, fmt.Errorf("vm: host key: %w", err)
	}
	if err := os.Rename(f.Name(), pubPath); err != nil {
		return nil, fmt.Errorf("vm: host key: %w", err)
	}
	return pem.EncodeToMemory(block), nil
}

// ReadHostKeyFile loads a pinned public key. The file must not be writable by
// group or others.
func ReadHostKeyFile(path string) (ssh.PublicKey, error) {
	if path == "" {
		return nil, errors.New("vm: no pinned SSH host key file given")
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("vm: pinned SSH host key: %w (a golden image without one must be reinstalled)", err)
	}
	if st.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("vm: pinned SSH host key %s is writable by others (mode %o)", path, st.Mode().Perm())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("vm: pinned SSH host key: %w", err)
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey(b)
	if err != nil {
		return nil, fmt.Errorf("vm: pinned SSH host key %s: %w", path, err)
	}
	return key, nil
}

// pinHostKey makes cfg accept only key.
func pinHostKey(cfg *ssh.ClientConfig, key ssh.PublicKey) {
	cfg.HostKeyCallback = func(_ string, _ net.Addr, got ssh.PublicKey) error {
		if string(got.Marshal()) != string(key.Marshal()) {
			return ErrHostKeyMismatch
		}
		return nil
	}
	// Ask for the pinned type: the server usually holds several keys.
	cfg.HostKeyAlgorithms = []string{key.Type()}
	if key.Type() == ssh.KeyAlgoRSA {
		cfg.HostKeyAlgorithms = []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
	}
}

// hostKeyError marks a failed negotiation of the pinned key type as a
// mismatch too.
func hostKeyError(err error) error {
	if strings.Contains(err.Error(), "no common algorithm for host key") {
		return fmt.Errorf("%w: %w", ErrHostKeyMismatch, err)
	}
	return err
}
