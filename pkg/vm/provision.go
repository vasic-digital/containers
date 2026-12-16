package vm

import (
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
	"os"
	"os/exec"
)

// GeneratePasswordFile writes a new random password to a new 0600 file. It
// refuses to overwrite, and never returns or logs the password. The result
// satisfies common complexity rules (four character classes).
func GeneratePasswordFile(path string) error {
	classes := []string{"ABCDEFGHJKLMNPQRSTUVWXYZ", "abcdefghijkmnpqrstuvwxyz", "23456789", "-_.+"}
	all := classes[0] + classes[1] + classes[2] + classes[3]
	pick := func(set string) (byte, error) {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(set))))
		if err != nil {
			return 0, err
		}
		return set[n.Int64()], nil
	}
	const length = 28
	pw := make([]byte, length)
	for i := range pw {
		set := all
		if i < len(classes) {
			set = classes[i]
		}
		c, err := pick(set)
		if err != nil {
			return fmt.Errorf("vm: random: %w", err)
		}
		pw[i] = c
	}
	for i := length - 1; i > 0; i-- { // shuffle the guaranteed classes
		n, err := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			return fmt.Errorf("vm: random: %w", err)
		}
		j := n.Int64()
		pw[i], pw[j] = pw[j], pw[i]
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("vm: password file: %w", err)
	}
	if _, err := f.Write(append(pw, '\n')); err != nil {
		_ = f.Close()
		return fmt.Errorf("vm: password file: %w", err)
	}
	return f.Close()
}

func overlayArgs(base, overlay string) []string {
	return []string{"create", "-q", "-f", "qcow2", "-F", "qcow2", "-b", base, overlay}
}

// CreateOverlay creates a copy-on-write disk over a golden image, which stays
// unmodified. base should be absolute: qemu resolves it from the overlay.
func CreateOverlay(ctx context.Context, base, overlay string) error {
	if _, err := os.Stat(overlay); err == nil {
		return fmt.Errorf("vm: overlay %s already exists", overlay)
	}
	return qemuImg(ctx, overlayArgs(base, overlay)...)
}

// CreateDisk creates an empty qcow2 disk; it refuses to overwrite.
func CreateDisk(ctx context.Context, path string, sizeGB int) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("vm: disk %s already exists", path)
	}
	return qemuImg(ctx, "create", "-q", "-f", "qcow2", path, fmt.Sprintf("%dG", sizeGB))
}

func qemuImg(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "qemu-img", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("vm: qemu-img %s: %w: %s", args[0], err, out)
	}
	return nil
}
