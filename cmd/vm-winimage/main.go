// cmd/vm-winimage builds and uses unattended Windows golden images with
// pkg/vm.
//
// Usage:
//
//	vm-winimage install -iso os.iso -dir golden/ [-image-index 1]
//	vm-winimage session -golden golden/ -work run/ \
//	  -upload host=guest ... -script step.ps1 ... -download guest=host ...
//
// The Administrator password is generated into a 0600 file (default
// <dir>/admin.pw) and is never printed or placed on a command line.
//
// install generates the guest's SSH host key, puts it on the answer media and
// records the public half in <dir>/ssh_host_ed25519_key.pub; every login
// accepts only that key, so a golden image without the file must be
// reinstalled.
//
// On success install also writes <dir>/EXPIRES (see docs/vm-winimage-expires.md):
// install start + -eval-days (default 180), a UTC YYYY-MM-DD date.
//
// Exit codes:
//
//	0 — everything ran and every script exited 0
//	1 — a guest script exited non-zero
//	2 — the machine could not be built, booted or reached (undetermined)
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"digital.vasic.containers/pkg/vm"
	"digital.vasic.containers/pkg/vm/unattend"
)

type machineFlags struct {
	memMB, cpus            int
	code, varsTemplate     string
	sockDir, shots, pwFile string
	timeout                time.Duration
}

func (m *machineFlags) register(fs *flag.FlagSet) {
	fs.IntVar(&m.memMB, "mem", 5120, "guest memory in MiB")
	fs.IntVar(&m.cpus, "cpus", 4, "guest CPUs")
	fs.StringVar(&m.code, "firmware-code", "/usr/share/OVMF/OVMF_CODE_4M.ms.fd", "UEFI code image")
	fs.StringVar(&m.varsTemplate, "vars-template", "/usr/share/OVMF/OVMF_VARS_4M.ms.fd", "UEFI variable template")
	fs.StringVar(&m.sockDir, "sock-dir", "", "short directory for control sockets and TPM state (required)")
	fs.StringVar(&m.shots, "shots", "", "directory for screenshots")
	fs.StringVar(&m.pwFile, "password-file", "", "Administrator password file (0600)")
	fs.DurationVar(&m.timeout, "timeout", 90*time.Minute, "overall deadline")
}

func (m *machineFlags) spec(disk, vars string, sshPort int) vm.MachineSpec {
	return vm.MachineSpec{
		Name: "windows-guest", MemoryMB: m.memMB, CPUs: m.cpus, KVM: true,
		SecureBootSMM: true,
		Firmware: &vm.UEFIFirmware{
			CodePath: m.code, VarsTemplatePath: m.varsTemplate, VarsPath: vars, SecureBoot: true,
		},
		TPM: &vm.TPMSpec{
			StateDir:   filepath.Join(m.sockDir, "tpm"),
			SocketPath: filepath.Join(m.sockDir, "tpm.sock"),
		},
		Disks:     []vm.DiskSpec{{Path: disk, Bus: "nvme", BootIndex: 2}},
		NetModel:  "e1000e",
		Forwards:  []vm.PortForward{{HostPort: sshPort, GuestPort: 22}},
		QMPSocket: filepath.Join(m.sockDir, "qmp.sock"),
	}
}

// runContext is cancelled on Ctrl-C or SIGTERM too, so deferred cleanup (the
// answer media holds the password) still runs when a run is interrupted.
func runContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	sctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	ctx, cancel := context.WithTimeout(sctx, timeout)
	return ctx, func() { cancel(); stop() }
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func logArgv(spec vm.MachineSpec) {
	if args, err := spec.Args(); err == nil {
		b, _ := json.Marshal(args)
		log.Printf("qemu argv: %s", b)
	}
}

func screenshot(ctx context.Context, inst *vm.Instance, dir, name string) {
	if dir == "" {
		return
	}
	p := filepath.Join(dir, name+".png")
	if err := inst.Screendump(ctx, p); err != nil {
		log.Printf("screenshot %s: %v", name, err)
		return
	}
	log.Printf("screenshot: %s", p)
}

// During setup the guest's sshd may briefly run with a key of its own, so an
// install tolerates some mismatches; no password is sent on any of them.
const installMismatches = 10

// waitLogin waits for SSH login, taking periodic screenshots; it fails as
// soon as the machine exits, or after maxMismatch consecutive host key
// mismatches.
func waitLogin(ctx context.Context, inst *vm.Instance, g *vm.Guest, shots string, maxMismatch int) error {
	mismatches := 0
	start := time.Now()
	lastShot := start
	for n := 0; ; {
		err := g.Connect(ctx, 20*time.Second)
		if err == nil {
			log.Printf("guest login ok after %s", time.Since(start).Round(time.Second))
			return nil
		}
		if errors.Is(err, vm.ErrHostKeyMismatch) {
			log.Print(err)
			if mismatches++; mismatches >= maxMismatch {
				return err
			}
		} else {
			mismatches = 0
		}
		select {
		case <-inst.Done():
			return fmt.Errorf("machine exited while waiting for login: %s", inst.Stderr())
		case <-ctx.Done():
			screenshot(context.Background(), inst, shots, "timeout")
			return ctx.Err()
		case <-time.After(30 * time.Second):
		}
		if time.Since(lastShot) >= 2*time.Minute {
			lastShot = time.Now()
			n++
			screenshot(ctx, inst, shots, fmt.Sprintf("wait-%02d", n))
		}
	}
}

const setupDone = `$s=Get-ItemProperty 'HKLM:\SYSTEM\Setup'
if($s.SystemSetupInProgress -ne 0 -or $s.OOBEInProgress -ne 0){exit 3}
if((Get-Service sshd).Status -ne 'Running'){exit 4}`

const verifyScript = `Remove-Item -Force -ErrorAction SilentlyContinue C:\Windows\Panther\unattend.xml, C:\Windows\Panther\Unattend\unattend.xml
$o=Get-CimInstance Win32_OperatingSystem
"caption=$($o.Caption)"
"version=$($o.Version)"
"architecture=$($o.OSArchitecture)"
"secureboot=$(try{Confirm-SecureBootUEFI}catch{'unknown'})"
"tpm_present=$((Get-Tpm).TpmPresent)"
"sshd=$((Get-Service sshd).Status)"
"whoami=$(whoami)"`

func shutdown(ctx context.Context, inst *vm.Instance, g *vm.Guest) error {
	if _, _, code, err := g.Run(ctx, "shutdown.exe /s /t 5 /f", nil, time.Minute); err != nil || code != 0 {
		return fmt.Errorf("guest shutdown request: exit=%d err=%v", code, err)
	}
	wctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if err := inst.Wait(wctx); err != nil {
		return fmt.Errorf("guest did not power off cleanly: %w", err)
	}
	return nil
}

func install(args []string) (int, error) {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	var m machineFlags
	m.register(fs)
	iso := fs.String("iso", "", "Windows installation ISO (required)")
	dir := fs.String("dir", "", "output directory for the golden image (required)")
	index := fs.Int("image-index", 1, "image index inside install.wim")
	diskGB := fs.Int("disk-gb", 40, "virtual disk size")
	name := fs.String("computer-name", "WINGUEST", "guest computer name")
	evalDays := fs.Int("eval-days", defaultEvalDays, "evaluation period in days, written to <dir>/EXPIRES (180 = Microsoft's published Windows Server 2025 Evaluation period)")
	if err := fs.Parse(args); err != nil {
		return 2, err
	}
	if *evalDays <= 0 {
		return 2, fmt.Errorf("-eval-days must be positive, got %d", *evalDays)
	}
	installStart := time.Now()
	if *iso == "" || *dir == "" || m.sockDir == "" {
		return 2, errors.New("install needs -iso, -dir and -sock-dir")
	}
	abs, err := filepath.Abs(*dir)
	if err != nil {
		return 2, err
	}
	for _, d := range []string{abs, m.sockDir, m.shots} {
		if d != "" {
			if err := os.MkdirAll(d, 0o700); err != nil {
				return 2, err
			}
		}
	}
	if m.pwFile == "" {
		m.pwFile = filepath.Join(abs, "admin.pw")
	}
	if _, err := os.Stat(m.pwFile); os.IsNotExist(err) {
		if err := vm.GeneratePasswordFile(m.pwFile); err != nil {
			return 2, err
		}
	}
	pw, err := vm.ReadPasswordFile(m.pwFile)
	if err != nil {
		return 2, err
	}

	ctx, cancel := runContext(m.timeout)
	defer cancel()

	disk := filepath.Join(abs, "golden.qcow2")
	if err := vm.CreateDisk(ctx, disk, *diskGB); err != nil {
		return 2, err
	}
	// After CreateDisk, which refuses an existing image: its pin stays intact.
	hostKeyFile := filepath.Join(abs, vm.HostKeyFileName)
	hostKey, err := vm.GenerateHostKey(hostKeyFile)
	if err != nil {
		return 2, err
	}

	media := filepath.Join(abs, "unattend.iso")
	_ = os.Remove(media)
	answer := unattend.Windows{ComputerName: *name, ImageIndex: *index, AdminPassword: pw, HostKey: hostKey}
	if err := answer.WriteMedia(ctx, media); err != nil {
		return 2, err
	}
	defer func() { _ = os.Remove(media) }() // holds the password and host key

	port, err := freePort()
	if err != nil {
		return 2, err
	}
	spec := m.spec(disk, filepath.Join(abs, "vars.fd"), port)
	spec.CDROMs = []vm.CDROMSpec{{Path: *iso, BootIndex: 1}, {Path: media}}
	logArgv(spec)
	inst, err := vm.StartMachine(ctx, spec)
	if err != nil {
		return 2, err
	}
	defer func() { _ = inst.Stop(context.Background(), 30*time.Second) }()
	log.Printf("qemu pid %d, ssh forward 127.0.0.1:%d", inst.PID(), port)

	// "Press any key to boot from CD": Enter also confirms a boot menu.
	for i := 0; i < 40 && ctx.Err() == nil; i++ { // a loaded host reaches the prompt late
		if err := inst.SendKey(ctx, "ret"); err != nil {
			log.Printf("sendkey: %v", err)
		}
		time.Sleep(time.Second)
	}
	screenshot(ctx, inst, m.shots, "boot")

	g, err := vm.NewGuest(vm.GuestConfig{OS: vm.GuestWindows, User: "Administrator", PasswordFile: m.pwFile, HostKeyFile: hostKeyFile, Port: port})
	if err != nil {
		return 2, err
	}
	defer g.Close()
	if err := waitLogin(ctx, inst, g, m.shots, installMismatches); err != nil {
		return 2, err
	}
	for {
		_, _, code, err := g.Run(ctx, setupDone, nil, 2*time.Minute)
		if err == nil && code == 0 {
			break
		}
		log.Printf("setup not finished (exit=%d err=%v)", code, err)
		select {
		case <-inst.Done():
			return 2, fmt.Errorf("machine exited during setup: %s", inst.Stderr())
		case <-ctx.Done():
			return 2, ctx.Err()
		case <-time.After(30 * time.Second):
		}
		_ = g.Connect(ctx, 20*time.Second) // setup may have rebooted the guest
	}
	stdout, stderr, code, err := g.Run(ctx, verifyScript, nil, 5*time.Minute)
	log.Printf("verify exit=%d err=%v\n%s%s", code, err, stdout, stderr)
	if err != nil || code != 0 {
		return 2, errors.New("verification in guest failed")
	}
	screenshot(ctx, inst, m.shots, "installed")
	if err := shutdown(ctx, inst, g); err != nil {
		return 2, err
	}
	if err := writeExpires(abs, installStart, *evalDays); err != nil {
		return 2, err
	}
	log.Printf("golden image: %s (EXPIRES written, %d days from install start)", disk, *evalDays)
	return 0, nil
}

type pairs []string

func (p *pairs) String() string     { return strings.Join(*p, ",") }
func (p *pairs) Set(v string) error { *p = append(*p, v); return nil }

func splitPair(v string) (string, string, error) {
	a, b, ok := strings.Cut(v, "=")
	if !ok || a == "" || b == "" {
		return "", "", fmt.Errorf("expected from=to, got %q", v)
	}
	return a, b, nil
}

func session(args []string) (int, error) {
	fs := flag.NewFlagSet("session", flag.ContinueOnError)
	var m machineFlags
	m.register(fs)
	golden := fs.String("golden", "", "golden image directory (required)")
	work := fs.String("work", "", "new directory for the overlay (required)")
	restrict := fs.Bool("restrict-net", false, "cut the guest off from every network except the SSH forward")
	var uploads, scripts, downloads pairs
	fs.Var(&uploads, "upload", "host=guest file to copy in (repeatable)")
	fs.Var(&scripts, "script", "PowerShell script file to run, in order (repeatable)")
	fs.Var(&downloads, "download", "guest=host file to copy out (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2, err
	}
	if *golden == "" || *work == "" || m.sockDir == "" {
		return 2, errors.New("session needs -golden, -work and -sock-dir")
	}
	gdir, err := filepath.Abs(*golden)
	if err != nil {
		return 2, err
	}
	hostKeyFile := filepath.Join(gdir, vm.HostKeyFileName)
	if _, err := vm.ReadHostKeyFile(hostKeyFile); err != nil {
		return 2, err
	}
	for _, d := range []string{*work, m.sockDir, m.shots} {
		if d != "" {
			if err := os.MkdirAll(d, 0o700); err != nil {
				return 2, err
			}
		}
	}
	if m.pwFile == "" {
		m.pwFile = filepath.Join(gdir, "admin.pw")
	}
	ctx, cancel := runContext(m.timeout)
	defer cancel()

	overlay, err := filepath.Abs(filepath.Join(*work, "overlay.qcow2"))
	if err != nil {
		return 2, err
	}
	if err := vm.CreateOverlay(ctx, filepath.Join(gdir, "golden.qcow2"), overlay); err != nil {
		return 2, err
	}
	port, err := freePort()
	if err != nil {
		return 2, err
	}
	m.varsTemplate = filepath.Join(gdir, "vars.fd")
	spec := m.spec(overlay, filepath.Join(*work, "vars.fd"), port)
	spec.RestrictNet = *restrict
	logArgv(spec)
	inst, err := vm.StartMachine(ctx, spec)
	if err != nil {
		return 2, err
	}
	defer func() { _ = inst.Stop(context.Background(), time.Minute) }()
	log.Printf("qemu pid %d, ssh forward 127.0.0.1:%d", inst.PID(), port)
	g, err := vm.NewGuest(vm.GuestConfig{OS: vm.GuestWindows, User: "Administrator", PasswordFile: m.pwFile, HostKeyFile: hostKeyFile, Port: port})
	if err != nil {
		return 2, err
	}
	defer g.Close()
	if err := waitLogin(ctx, inst, g, m.shots, 1); err != nil {
		return 2, err
	}
	for _, u := range uploads {
		from, to, err := splitPair(u)
		if err != nil {
			return 2, err
		}
		if err := g.Upload(ctx, from, to); err != nil {
			return 2, err
		}
		log.Printf("uploaded %s -> %s", from, to)
	}
	result := 0
	for _, path := range scripts {
		body, err := os.ReadFile(path)
		if err != nil {
			return 2, err
		}
		stdout, stderr, code, err := g.Run(ctx, string(body), nil, 20*time.Minute)
		log.Printf("script %s: exit=%d err=%v\n--- stdout\n%s\n--- stderr\n%s", path, code, err, stdout, stderr)
		if err != nil {
			return 2, err
		}
		if code != 0 {
			result = 1
		}
	}
	for _, d := range downloads {
		from, to, err := splitPair(d)
		if err != nil {
			return 2, err
		}
		if err := g.Download(ctx, from, to); err != nil {
			return 2, err
		}
		log.Printf("downloaded %s -> %s", from, to)
	}
	screenshot(ctx, inst, m.shots, "session")
	if err := shutdown(ctx, inst, g); err != nil {
		log.Print(err)
	}
	return result, nil
}

func run(args []string) (int, error) {
	if len(args) == 0 {
		return 2, errors.New("usage: vm-winimage install|session [flags]")
	}
	switch args[0] {
	case "install":
		return install(args[1:])
	case "session":
		return session(args[1:])
	}
	return 2, fmt.Errorf("unknown subcommand %q", args[0])
}

func main() {
	code, err := run(os.Args[1:])
	if err != nil {
		log.Print("error: ", err)
	}
	os.Exit(code)
}
