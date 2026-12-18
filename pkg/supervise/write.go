package supervise

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// UserUnitDir returns the rootless systemd user unit directory
// ($XDG_CONFIG_HOME/systemd/user, else $HOME/.config/systemd/user).
func UserUnitDir() (string, error) { return userDir("systemd/user") }

// QuadletDir returns the rootless quadlet directory
// ($XDG_CONFIG_HOME/containers/systemd, else $HOME/.config/containers/systemd).
func QuadletDir() (string, error) { return userDir("containers/systemd") }

func userDir(rel string) (string, error) {
	if x := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(x) {
		return filepath.Join(x, rel), nil
	}
	h := os.Getenv("HOME")
	if !filepath.IsAbs(h) {
		return "", fmt.Errorf("supervise: neither XDG_CONFIG_HOME nor HOME is an absolute path")
	}
	return filepath.Join(h, ".config", rel), nil
}

// Write stores r in dir atomically (temp file + rename, mode 0644), creating
// dir with mode 0755. FileName must be a bare file name; an existing symlink
// at the destination is replaced, never followed.
func Write(dir string, r Rendered) (string, error) {
	if r.FileName == "" || r.FileName != filepath.Base(r.FileName) || strings.HasPrefix(r.FileName, ".") {
		return "", fmt.Errorf("supervise: unsafe file name %q", r.FileName)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("supervise: create %s: %w", dir, err)
	}
	f, err := os.CreateTemp(dir, ".supervise-*")
	if err != nil {
		return "", fmt.Errorf("supervise: temp file: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.WriteString(r.Content); err != nil {
		f.Close()
		return "", fmt.Errorf("supervise: write: %w", err)
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		return "", fmt.Errorf("supervise: chmod: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("supervise: close: %w", err)
	}
	dst := filepath.Join(dir, r.FileName)
	if err := os.Rename(tmp, dst); err != nil {
		return "", fmt.Errorf("supervise: rename: %w", err)
	}
	return dst, nil
}
