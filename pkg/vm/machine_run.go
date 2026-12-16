package vm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Instance is a running machine owned by this process. It is stopped only
// through the process handles it created, never by matching other processes.
type Instance struct {
	spec MachineSpec
	qemu *ownedProc
	tpm  *ownedProc

	qmpMu sync.Mutex
}

type ownedProc struct {
	cmd    *exec.Cmd
	done   chan struct{}
	err    error
	stderr *tailBuffer
}

// tailBuffer keeps the last few KiB written to it.
type tailBuffer struct {
	mu sync.Mutex
	b  []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > 4096 {
		t.b = t.b[len(t.b)-4096:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.b))
}

func startOwned(name string, args ...string) (*ownedProc, error) {
	p := &ownedProc{cmd: exec.Command(name, args...), done: make(chan struct{}), stderr: &tailBuffer{}}
	p.cmd.Stderr = p.stderr
	if err := startWithParentDeathSignal(p.cmd, func(err error) {
		p.err = err
		close(p.done)
	}); err != nil {
		return nil, err
	}
	return p, nil
}

// stop sends SIGTERM, then SIGKILL, to the process this handle started.
func (p *ownedProc) stop(grace time.Duration) error {
	for _, sig := range []os.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		select {
		case <-p.done:
			return nil
		default:
		}
		_ = p.cmd.Process.Signal(sig)
		select {
		case <-p.done:
			return nil
		case <-time.After(grace + time.Second):
		}
	}
	return fmt.Errorf("vm: process %d survived SIGKILL", p.cmd.Process.Pid)
}

func (p *ownedProc) exitedEarly(window time.Duration) error {
	select {
	case <-p.done:
		return fmt.Errorf("%s exited immediately (%v): %s", p.cmd.Path, p.err, p.stderr.String())
	case <-time.After(window):
		return nil
	}
}

// StartMachine prepares NVRAM, starts swtpm when requested, then QEMU. The
// processes die with the caller (Linux parent-death signal).
func StartMachine(ctx context.Context, spec MachineSpec) (*Instance, error) {
	args, err := spec.Args()
	if err != nil {
		return nil, err
	}
	if spec.Firmware != nil {
		if err := prepareVars(spec.Firmware); err != nil {
			return nil, err
		}
	}
	// Refuse to take over control sockets another live machine is using.
	sockets := []string{spec.QMPSocket}
	if spec.TPM != nil {
		sockets = append(sockets, spec.TPM.SocketPath)
	}
	for _, path := range sockets {
		if err := removeStaleSocket(path); err != nil {
			return nil, err
		}
	}
	inst := &Instance{spec: spec}
	if t := spec.TPM; t != nil {
		if err := os.MkdirAll(t.StateDir, 0o700); err != nil {
			return nil, fmt.Errorf("vm: TPM state dir: %w", err)
		}
		inst.tpm, err = startOwned(orDefault(t.Binary, "swtpm"), "socket", "--tpm2",
			"--tpmstate", "dir="+t.StateDir, "--ctrl", "type=unixio,path="+t.SocketPath)
		if err != nil {
			return nil, fmt.Errorf("vm: start swtpm: %w", err)
		}
		if err := waitForPath(ctx, t.SocketPath, inst.tpm, 10*time.Second); err != nil {
			_ = inst.tpm.stop(time.Second)
			return nil, err
		}
	}
	inst.qemu, err = startOwned(orDefault(spec.Binary, "qemu-system-x86_64"), args...)
	if err == nil {
		err = inst.qemu.exitedEarly(livenessCheckWindow)
	}
	if err != nil {
		if inst.tpm != nil {
			_ = inst.tpm.stop(time.Second)
		}
		return nil, fmt.Errorf("vm: start qemu: %w", err)
	}
	return inst, nil
}

// removeStaleSocket deletes a leftover unix socket. It fails when the path is
// not a socket or something is still listening on it. A live swtpm accepts one
// control connection, so this also guards its state directory.
func removeStaleSocket(path string) error {
	if path == "" {
		return nil
	}
	st, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("vm: socket %s: %w", path, err)
	}
	if st.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("vm: %s exists and is not a socket", path)
	}
	if conn, err := net.DialTimeout("unix", path, time.Second); err == nil {
		_ = conn.Close()
		return fmt.Errorf("vm: socket %s is in use", path)
	}
	return os.Remove(path)
}

func waitForPath(ctx context.Context, path string, p *ownedProc, timeout time.Duration) error {
	deadline := time.After(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		select {
		case <-p.done:
			return fmt.Errorf("vm: swtpm exited (%v): %s", p.err, p.stderr.String())
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return fmt.Errorf("vm: %s did not appear within %s", path, timeout)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// PID returns the QEMU process id.
func (i *Instance) PID() int { return i.qemu.cmd.Process.Pid }

// Done is closed when QEMU has exited.
func (i *Instance) Done() <-chan struct{} { return i.qemu.done }

// Stderr returns the tail of QEMU's stderr.
func (i *Instance) Stderr() string { return i.qemu.stderr.String() }

// qmpExec runs one QMP command on a fresh connection.
func (i *Instance) qmpExec(ctx context.Context, command string, arguments map[string]any) (json.RawMessage, error) {
	if i.spec.QMPSocket == "" {
		return nil, errors.New("vm: machine has no QMP socket")
	}
	i.qmpMu.Lock()
	defer i.qmpMu.Unlock()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", i.spec.QMPSocket)
	if err != nil {
		return nil, fmt.Errorf("vm: qmp dial: %w", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(qmpDeadline(ctx)); err != nil {
		return nil, fmt.Errorf("vm: qmp deadline: %w", err)
	}
	r := &realQMPClient{conn: conn, reader: bufio.NewReader(conn)}
	if _, err := r.reader.ReadString('\n'); err != nil {
		return nil, fmt.Errorf("vm: qmp greeting: %w", err)
	}
	send := func(name string, a map[string]any) (json.RawMessage, error) {
		msg := map[string]any{"execute": name}
		if a != nil {
			msg["arguments"] = a
		}
		if err := json.NewEncoder(conn).Encode(msg); err != nil {
			return nil, fmt.Errorf("vm: qmp %s: %w", name, err)
		}
		env, err := r.readCommandResponse()
		if err != nil {
			return nil, fmt.Errorf("vm: qmp %s: %w", name, err)
		}
		if env.Error != nil {
			return nil, fmt.Errorf("vm: qmp %s rejected: %s", name, env.Error)
		}
		return env.Return, nil
	}
	if _, err := send("qmp_capabilities", nil); err != nil {
		return nil, err
	}
	return send(command, arguments)
}

// SendKey presses one key, named by its QEMU qcode (for example "spc").
func (i *Instance) SendKey(ctx context.Context, qcode string) error {
	_, err := i.qmpExec(ctx, "send-key", map[string]any{
		"keys": []map[string]string{{"type": "qcode", "data": qcode}},
	})
	return err
}

// Screendump writes the guest framebuffer to a host path; ".png" selects PNG,
// anything else PPM.
func (i *Instance) Screendump(ctx context.Context, hostPath string) error {
	format := "ppm"
	if strings.HasSuffix(hostPath, ".png") {
		format = "png"
	}
	args := map[string]any{"filename": hostPath}
	if format != "ppm" { // the default; naming it needs QEMU 7.1+
		args["format"] = format
	}
	_, err := i.qmpExec(ctx, "screendump", args)
	return err
}

// Status returns QEMU's run state, such as "running" or "shutdown".
func (i *Instance) Status(ctx context.Context) (string, error) {
	raw, err := i.qmpExec(ctx, "query-status", nil)
	if err != nil {
		return "", err
	}
	var st struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return "", fmt.Errorf("vm: qmp query-status: %w", err)
	}
	return st.Status, nil
}

// Stop asks the guest to power down (ACPI), waits up to grace, then ends the
// processes this instance started. It always stops swtpm too.
func (i *Instance) Stop(ctx context.Context, grace time.Duration) error {
	select {
	case <-i.qemu.done:
	default:
		if _, err := i.qmpExec(ctx, "system_powerdown", nil); err == nil {
			select {
			case <-i.qemu.done:
			case <-time.After(grace):
			case <-ctx.Done():
			}
		}
	}
	err := i.qemu.stop(5 * time.Second)
	if i.tpm != nil {
		err = errors.Join(err, i.tpm.stop(2*time.Second))
	}
	return err
}

// Wait blocks until QEMU exits by itself (for example after a guest-initiated
// shutdown), then stops swtpm.
func (i *Instance) Wait(ctx context.Context) error {
	select {
	case <-i.qemu.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	var err error
	if i.qemu.err != nil {
		err = fmt.Errorf("vm: qemu: %w: %s", i.qemu.err, i.qemu.stderr.String())
	}
	if i.tpm != nil {
		err = errors.Join(err, i.tpm.stop(2*time.Second))
	}
	return err
}
