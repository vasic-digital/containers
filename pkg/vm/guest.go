package vm

// Guest is an SSH client for a machine reached through a loopback port
// forward. Linux guests use the POSIX/SCP client QEMUVM uses; Windows guests
// (OpenSSH Server) copy scripts and files with scp and run scripts with PowerShell;
// credentials come from files, nothing secret reaches a command line.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf16"

	"golang.org/x/crypto/ssh"
)

// GuestOS selects how commands and transfers are expressed in the guest.
type GuestOS string

// Supported guest operating systems.
const (
	GuestLinux   GuestOS = "linux"
	GuestWindows GuestOS = "windows"
)

// GuestConfig describes how to reach a guest.
type GuestConfig struct {
	OS   GuestOS
	User string
	// PasswordFile holds the password (first line); it must not be readable
	// by group or others.
	PasswordFile string
	KeyPath      string // private key; takes precedence over PasswordFile
	// HostKeyFile holds the guest's pinned SSH host public key (required);
	// see GenerateHostKey.
	HostKeyFile string
	Port        int // loopback host port forwarded to guest:22
}

// Guest is a connected (after Connect) SSH session factory. It is not safe
// for concurrent use.
type Guest struct {
	cfg GuestConfig
	ssh *realSSHClient
	// budgetFor returns the time each guest-side step of an upload may take
	// for a payload of size bytes. nil means UploadBudget.
	budgetFor func(size int64) time.Duration
}

// UploadOption tunes Guest.Upload.
type UploadOption func(*uploadOpts)

type uploadOpts struct {
	timeout    time.Duration
	hasTimeout bool
}

// WithUploadTimeout sets the budget for EACH guest-side step of a Windows
// upload (directory creation, then length/SHA-256 verification), replacing the
// size-derived default. d must be positive. The scp transfer itself is bounded
// only by ctx.
func WithUploadTimeout(d time.Duration) UploadOption {
	return func(o *uploadOpts) { o.timeout, o.hasTimeout = d, true }
}

// UploadBudget is the default per-step budget for an upload of size bytes: a
// five minute floor plus one second per MiB (a 1 MiB/s worst-case disk and
// hash rate), so a multi-GiB file is not cut off by a budget sized for a script.
func UploadBudget(size int64) time.Duration {
	if size < 0 {
		size = 0
	}
	return 5*time.Minute + time.Duration(size>>20)*time.Second
}

// NewGuest validates cfg and loads the password.
func NewGuest(cfg GuestConfig) (*Guest, error) {
	if cfg.OS != GuestLinux && cfg.OS != GuestWindows {
		return nil, fmt.Errorf("vm: unknown guest OS %q", cfg.OS)
	}
	if cfg.User == "" || cfg.Port < 1 {
		return nil, fmt.Errorf("vm: guest needs User and Port")
	}
	hostKey, err := ReadHostKeyFile(cfg.HostKeyFile)
	if err != nil {
		return nil, err
	}
	c := newRealSSHClient(cfg.User, cfg.KeyPath)
	c.hostKey = hostKey
	if cfg.PasswordFile != "" {
		pw, err := ReadPasswordFile(cfg.PasswordFile)
		if err != nil {
			return nil, err
		}
		c.password = pw
	}
	if cfg.OS == GuestWindows {
		c.quote = cmdQuote
	}
	return &Guest{cfg: cfg, ssh: c}, nil
}

// ReadPasswordFile returns the first line of a private password file.
func ReadPasswordFile(path string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("vm: password file: %w", err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("vm: password file %s is readable by others (mode %o)", path, st.Mode().Perm())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("vm: password file: %w", err)
	}
	line, _, _ := strings.Cut(string(b), "\n")
	line = strings.TrimSuffix(line, "\r")
	if line == "" {
		return "", fmt.Errorf("vm: password file %s is empty", path)
	}
	return line, nil
}

// Connect performs the SSH handshake and authentication once.
func (g *Guest) Connect(ctx context.Context, timeout time.Duration) error {
	return g.ssh.Authenticate(ctx, g.cfg.Port, timeout)
}

// WaitForLogin retries Connect every interval until it succeeds or ctx ends.
// Keep interval generous: repeated failed logins can lock an account.
// A host key mismatch ends the wait at once.
func (g *Guest) WaitForLogin(ctx context.Context, interval time.Duration) error {
	for {
		err := g.Connect(ctx, 20*time.Second)
		if err == nil || errors.Is(err, ErrHostKeyMismatch) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("vm: guest login: %w (last: %v)", ctx.Err(), err)
		case <-time.After(interval):
		}
	}
}

// Close releases the connection.
func (g *Guest) Close() error { return g.ssh.Close() }

// Run executes a POSIX (Linux) or PowerShell (Windows) script.
func (g *Guest) Run(ctx context.Context, script string, env map[string]string, timeout time.Duration) (string, string, int, error) {
	if g.cfg.OS == GuestLinux {
		return g.ssh.Run(ctx, script, env, timeout)
	}
	prefix, err := psEnv(env)
	if err != nil {
		return "", "", -1, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	name, err := g.sendScript(ctx, prefix+script)
	if err != nil {
		return "", "", -1, err
	}
	var stdout, stderr bytes.Buffer
	code, err := g.stream(ctx, psCommand(psRunFile(name)), nil, &stdout, &stderr)
	return stdout.String(), stderr.String(), code, err
}

// sendScript copies script into the guest user's home directory and returns
// its file name. Windows OpenSSH stalled when PowerShell read more than 4 KiB
// of stdin (and on 1 MiB read as raw bytes), so nothing is streamed to it.
func (g *Guest) sendScript(ctx context.Context, script string) (string, error) {
	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("vm: script name: %w", err)
	}
	name := fmt.Sprintf(".vm-run-%x.ps1", random)
	f, err := os.CreateTemp("", "vm-run-*.ps1") // 0600
	if err != nil {
		return "", fmt.Errorf("vm: script: %w", err)
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.WriteString(script)
	if err = errors.Join(err, f.Close()); err != nil {
		return "", fmt.Errorf("vm: script: %w", err)
	}
	if err := g.ssh.uploadAs(ctx, f.Name(), ".", name); err != nil {
		return "", err
	}
	return name, nil
}

// psRunFile runs the uploaded script as a script block (no execution-policy or
// encoding surprises) and removes it, since it may carry environment values.
// The file is gone before the script runs, so $PSCommandPath is empty. If the
// connection drops before PowerShell starts, the file (env values included)
// stays in the guest user's profile.
func psRunFile(name string) string {
	return psPreamble +
		"[Console]::OutputEncoding=New-Object Text.UTF8Encoding $false\n" +
		"$p=Join-Path $env:USERPROFILE " + psQuote(name) + "\n" +
		"try{$s=[IO.File]::ReadAllText($p,[Text.Encoding]::UTF8)}finally{Remove-Item -LiteralPath $p -Force}\n" +
		"& ([ScriptBlock]::Create($s))\n" +
		"if($LASTEXITCODE){exit $LASTEXITCODE}"
}

// Upload copies a host file into the guest. Windows transfers use the guest's
// scp.exe (OpenSSH stalls when PowerShell reads a large stdin) and are then
// verified by length and SHA-256.
//
// Each guest-side step of a Windows upload gets UploadBudget(size) unless
// WithUploadTimeout says otherwise; Linux uploads are bounded by ctx alone.
func (g *Guest) Upload(ctx context.Context, hostPath, guestPath string, opts ...UploadOption) error {
	var o uploadOpts
	for _, opt := range opts {
		opt(&o)
	}
	if o.hasTimeout && o.timeout <= 0 {
		return fmt.Errorf("vm: upload: timeout must be positive, got %s", o.timeout)
	}
	if g.cfg.OS == GuestLinux {
		return g.ssh.Upload(ctx, hostPath, guestPath)
	}
	target, err := windowsPath(guestPath)
	if err != nil {
		return err
	}
	want, err := hostDigest(hostPath)
	if err != nil {
		return fmt.Errorf("vm: upload: %w", err)
	}
	var size int64
	if st, err := os.Stat(hostPath); err == nil {
		size = st.Size()
	}
	budget := o.timeout
	if !o.hasTimeout {
		budgetFor := g.budgetFor
		if budgetFor == nil {
			budgetFor = UploadBudget
		}
		budget = budgetFor(size)
	}
	dir := path.Dir(target)
	if strings.HasSuffix(dir, ":") { // "C:" alone is the current directory on C
		dir += "/"
	}
	mkdir := "[void][IO.Directory]::CreateDirectory(" + psQuote(dir) + ")"
	if _, stderr, code, err := g.Run(ctx, mkdir, nil, budget); err != nil || code != 0 {
		return fmt.Errorf("vm: upload %s: create directory: exit=%d err=%v stderr=%s", guestPath, code, err, truncate(stderr, 1024))
	}
	// scp names the file after the last element given in its header.
	if err := g.ssh.uploadAs(ctx, hostPath, dir, path.Base(target)); err != nil {
		return err
	}
	return g.verifyDigest(ctx, guestPath, want, budget)
}

// Download copies a guest file to the host; no file is left on failure.
func (g *Guest) Download(ctx context.Context, guestPath, hostPath string) error {
	if g.cfg.OS == GuestLinux {
		return g.ssh.Download(ctx, guestPath, hostPath)
	}
	source, err := windowsPath(guestPath)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(hostPath), ".download-*")
	if err != nil {
		return fmt.Errorf("vm: download: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("vm: download: %w", err)
	}
	if err := g.ssh.Download(ctx, source, tmp.Name()); err != nil {
		return err
	}
	got, err := hostDigest(tmp.Name())
	if err != nil {
		return fmt.Errorf("vm: download: %w", err)
	}
	if err := g.verifyDigest(ctx, guestPath, got, g.downloadBudget(tmp.Name())); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), hostPath)
}

func (g *Guest) downloadBudget(p string) time.Duration {
	var size int64
	if st, err := os.Stat(p); err == nil {
		size = st.Size()
	}
	return UploadBudget(size)
}

// hostDigest returns "<length> <SHA-256 in upper-case hex>".
func hostDigest(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum := sha256.New()
	size, err := io.Copy(sum, f)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d %X", size, sum.Sum(nil)), nil
}

func (g *Guest) verifyDigest(ctx context.Context, guestPath, want string, budget time.Duration) error {
	script := "$s=[IO.File]::OpenRead(" + psQuote(guestPath) + ")\n" +
		"try{$h=[Security.Cryptography.SHA256]::Create().ComputeHash($s);$n=$s.Length}finally{$s.Close()}\n" +
		"[Console]::Out.WriteLine(\"$n \"+[BitConverter]::ToString($h).Replace('-',''))"
	stdout, stderr, code, err := g.Run(ctx, script, nil, budget)
	if err != nil || code != 0 {
		return fmt.Errorf("vm: verify %s: exit=%d err=%v stderr=%s", guestPath, code, err, truncate(stderr, 1024))
	}
	if got := strings.TrimSpace(stdout); got != want {
		return fmt.Errorf("vm: transfer %s: length/sha256 mismatch: guest %q, host %q", guestPath, got, want)
	}
	return nil
}

// windowsPath normalises separators and rejects what cmd.exe double quotes
// cannot carry literally.
// It assumes cmd.exe is the sshd default shell (the OpenSSH default).
func windowsPath(p string) (string, error) {
	if p == "" || strings.ContainsAny(p, "\"%\r\n") {
		return "", fmt.Errorf("vm: unsupported guest path %q", p)
	}
	return strings.ReplaceAll(p, `\`, "/"), nil
}

func cmdQuote(p string) string { return `"` + p + `"` }

// stream runs command with the given stdio, bounded by ctx.
func (g *Guest) stream(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if g.ssh.client == nil {
		return -1, fmt.Errorf("vm: guest not connected; call Connect first")
	}
	session, err := g.ssh.client.NewSession()
	if err != nil {
		return -1, fmt.Errorf("vm: new session: %w", err)
	}
	defer session.Close()
	if stdin == nil {
		stdin = bytes.NewReader(nil)
	}
	session.Stdin, session.Stdout, session.Stderr = stdin, stdout, stderr
	done := make(chan error, 1)
	go func() { done <- session.Run(command) }()
	select {
	case err = <-done:
	case <-ctx.Done():
		_ = session.Signal(ssh.SIGKILL)
		_ = session.Close()
		<-done // the copy goroutines must finish before the caller reads buffers
		return -1, fmt.Errorf("vm: guest command: %w", ctx.Err())
	}
	if exitErr, ok := err.(*ssh.ExitError); ok {
		return exitErr.ExitStatus(), nil
	}
	if err != nil {
		return -1, fmt.Errorf("vm: guest command: %w", err)
	}
	return 0, nil
}

const psPreamble = "$ErrorActionPreference='Stop'; $ProgressPreference='SilentlyContinue'\n"

func psCommand(script string) string {
	u := utf16.Encode([]rune(script))
	raw := make([]byte, 0, 2*len(u))
	for _, v := range u {
		raw = append(raw, byte(v), byte(v>>8))
	}
	return "powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass -EncodedCommand " +
		base64.StdEncoding.EncodeToString(raw)
}

// psQuote makes a PowerShell single-quoted literal. PowerShell also treats the
// typographic quotes U+2018..U+201B as single quotes, so those are doubled too.
func psQuote(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for _, r := range s {
		switch r {
		case '\'', '‘', '’', '‚', '‛':
			b.WriteRune(r)
		}
		b.WriteRune(r)
	}
	b.WriteByte('\'')
	return b.String()
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func psEnv(env map[string]string) (string, error) {
	keys := make([]string, 0, len(env))
	for k := range env {
		if !envName.MatchString(k) {
			return "", fmt.Errorf("vm: invalid environment variable name %q", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "$env:%s = %s\n", k, psQuote(env[k]))
	}
	return b.String(), nil
}
