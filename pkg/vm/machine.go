package vm

// MachineSpec describes a fully-specified QEMU machine: UEFI firmware, TPM,
// several drives, host port forwards and a QMP control socket. It is an
// additive sibling of QEMUVM (the Linux matrix path), which is unchanged.
// Use it for guests QEMUVM cannot express, such as UEFI Secure Boot + TPM
// installs from optical media.

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// maxUnixSocketPath is the usable length of sockaddr_un.sun_path on Linux.
const maxUnixSocketPath = 107

// q35SATAPorts is the number of AHCI ports the q35 machine provides.
const q35SATAPorts = 6

// UEFIFirmware selects pflash firmware (OVMF/AAVMF).
type UEFIFirmware struct {
	CodePath string // read-only firmware code image
	// VarsTemplatePath is copied to VarsPath when VarsPath does not exist.
	VarsTemplatePath string
	VarsPath         string // writable NVRAM; never overwritten if present
	SecureBoot       bool   // needs MachineSpec.SecureBootSMM
}

// TPMSpec attaches a TPM 2.0 served by swtpm over a unix socket.
type TPMSpec struct {
	Binary     string // default "swtpm"
	StateDir   string
	SocketPath string // keep short; some AppArmor profiles restrict its location
}

// DiskSpec is one writable (or snapshot) hard disk.
type DiskSpec struct {
	Path      string
	Format    string // default "qcow2"
	Bus       string // "virtio" (default), "nvme" or "sata"
	Serial    string
	BootIndex int  // 0 = unset
	Snapshot  bool // discard writes on exit
}

// CDROMSpec is one read-only optical drive.
type CDROMSpec struct {
	Path      string
	BootIndex int
}

// PortForward maps a loopback host port to a guest TCP port.
type PortForward struct {
	HostPort  int
	GuestPort int
}

// MachineSpec is the complete description of one QEMU machine.
type MachineSpec struct {
	Name     string
	Binary   string // default "qemu-system-x86_64"
	Machine  string // default "q35"
	CPUModel string // default "host" with KVM, "max" without
	MemoryMB int    // default 2048
	CPUs     int    // default 2
	KVM      bool

	// SecureBootSMM enables System Management Mode, required by Secure Boot
	// firmware to protect its variable store.
	SecureBootSMM bool

	Firmware *UEFIFirmware
	TPM      *TPMSpec
	Disks    []DiskSpec
	CDROMs   []CDROMSpec

	NetModel    string // default "virtio-net-pci"
	Forwards    []PortForward
	RestrictNet bool // guest may only be reached through Forwards

	VGA       string // default "std"
	QMPSocket string // unix socket path for QMP control
}

// Validate reports the first problem that would make Args unusable.
func (s MachineSpec) Validate() error {
	if len(s.Disks) == 0 && len(s.CDROMs) == 0 {
		return fmt.Errorf("vm: machine has no drives")
	}
	for i, d := range s.Disks {
		if d.Path == "" {
			return fmt.Errorf("vm: disk %d has no path", i)
		}
		switch d.Bus {
		case "", "virtio", "nvme", "sata":
		default:
			return fmt.Errorf("vm: disk %d: unknown bus %q", i, d.Bus)
		}
	}
	sata := len(s.CDROMs)
	for _, d := range s.Disks {
		if d.Bus == "sata" {
			sata++
		}
	}
	if sata > q35SATAPorts {
		return fmt.Errorf("vm: %d SATA devices exceed the %d available ports", sata, q35SATAPorts)
	}
	for i, c := range s.CDROMs {
		if c.Path == "" {
			return fmt.Errorf("vm: cdrom %d has no path", i)
		}
	}
	if f := s.Firmware; f != nil {
		if f.CodePath == "" || f.VarsPath == "" {
			return fmt.Errorf("vm: firmware needs both CodePath and VarsPath")
		}
		if f.SecureBoot && !s.SecureBootSMM {
			return fmt.Errorf("vm: Secure Boot firmware needs SecureBootSMM")
		}
	}
	if t := s.TPM; t != nil {
		if t.SocketPath == "" || t.StateDir == "" {
			return fmt.Errorf("vm: TPM needs SocketPath and StateDir")
		}
		// swtpm has no comma escaping in its option grammar.
		if strings.Contains(t.SocketPath+t.StateDir, ",") {
			return fmt.Errorf("vm: TPM paths must not contain commas")
		}
		if len(t.SocketPath) > maxUnixSocketPath {
			return fmt.Errorf("vm: TPM socket path longer than %d bytes", maxUnixSocketPath)
		}
	}
	if len(s.QMPSocket) > maxUnixSocketPath {
		return fmt.Errorf("vm: QMP socket path longer than %d bytes", maxUnixSocketPath)
	}
	for _, f := range s.Forwards {
		if f.HostPort < 1 || f.HostPort > 65535 || f.GuestPort < 1 || f.GuestPort > 65535 {
			return fmt.Errorf("vm: invalid port forward %d->%d", f.HostPort, f.GuestPort)
		}
	}
	return nil
}

// qemuEscape doubles commas, which delimit options in QEMU arguments.
func qemuEscape(v string) string { return strings.ReplaceAll(v, ",", ",,") }

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func bootIndex(i int) string {
	if i <= 0 {
		return ""
	}
	return fmt.Sprintf(",bootindex=%d", i)
}

// Args returns the QEMU argument vector (without the binary). It contains no
// secrets: credentials never travel on the command line.
func (s MachineSpec) Args() ([]string, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	machine := orDefault(s.Machine, "q35")
	q35 := machine == "q35"
	if s.SecureBootSMM {
		machine += ",smm=on"
	}
	mem, cpus := s.MemoryMB, s.CPUs
	if mem <= 0 {
		mem = 2048
	}
	if cpus <= 0 {
		cpus = 2
	}
	args := []string{"-name", qemuEscape(s.Name), "-machine", machine}
	cpu := s.CPUModel
	if s.KVM {
		args = append(args, "-accel", "kvm")
		cpu = orDefault(cpu, "host")
	} else {
		cpu = orDefault(cpu, "max")
	}
	args = append(args, "-cpu", cpu, "-smp", fmt.Sprint(cpus), "-m", fmt.Sprint(mem))

	if f := s.Firmware; f != nil {
		if f.SecureBoot {
			args = append(args, "-global", "driver=cfi.pflash01,property=secure,value=on")
		}
		args = append(args,
			"-drive", "if=pflash,format=raw,unit=0,readonly=on,file="+qemuEscape(f.CodePath),
			"-drive", "if=pflash,format=raw,unit=1,file="+qemuEscape(f.VarsPath))
	}
	if t := s.TPM; t != nil {
		args = append(args,
			"-chardev", "socket,id=chrtpm,path="+qemuEscape(t.SocketPath),
			"-tpmdev", "emulator,id=tpm0,chardev=chrtpm",
			"-device", "tpm-tis,tpmdev=tpm0")
	}

	sataPort := 0
	nextSATA := func() string {
		if !q35 {
			return ""
		}
		p := fmt.Sprintf(",bus=ide.%d", sataPort)
		sataPort++
		return p
	}
	for i, d := range s.Disks {
		id := fmt.Sprintf("disk%d", i)
		drive := fmt.Sprintf("file=%s,if=none,id=%s,format=%s", qemuEscape(d.Path), id, orDefault(d.Format, "qcow2"))
		if d.Snapshot {
			drive += ",snapshot=on"
		}
		var dev string
		switch orDefault(d.Bus, "virtio") {
		case "nvme":
			dev = fmt.Sprintf("nvme,drive=%s,serial=%s", id, qemuEscape(orDefault(d.Serial, id)))
		case "sata":
			dev = "ide-hd,drive=" + id + nextSATA()
		default:
			dev = "virtio-blk-pci,drive=" + id
		}
		args = append(args, "-drive", drive, "-device", dev+bootIndex(d.BootIndex))
	}
	for i, c := range s.CDROMs {
		id := fmt.Sprintf("cd%d", i)
		args = append(args,
			"-drive", fmt.Sprintf("file=%s,if=none,id=%s,media=cdrom,readonly=on", qemuEscape(c.Path), id),
			"-device", "ide-cd,drive="+id+nextSATA()+bootIndex(c.BootIndex))
	}

	netdev := "user,id=net0"
	if s.RestrictNet {
		netdev += ",restrict=on"
	}
	for _, f := range s.Forwards {
		netdev += fmt.Sprintf(",hostfwd=tcp:127.0.0.1:%d-:%d", f.HostPort, f.GuestPort)
	}
	args = append(args,
		"-netdev", netdev,
		"-device", orDefault(s.NetModel, "virtio-net-pci")+",netdev=net0",
		"-vga", orDefault(s.VGA, "std"),
		"-display", "none", "-monitor", "none", "-serial", "none")
	if s.QMPSocket != "" {
		args = append(args, "-qmp", "unix:"+qemuEscape(s.QMPSocket)+",server=on,wait=off")
	}
	return args, nil
}

// prepareVars creates the writable NVRAM from the template, once.
func prepareVars(f *UEFIFirmware) error {
	if _, err := os.Stat(f.VarsPath); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("vm: stat NVRAM %s: %w", f.VarsPath, err)
	}
	if f.VarsTemplatePath == "" {
		return fmt.Errorf("vm: NVRAM %s is missing and no template was given", f.VarsPath)
	}
	in, err := os.Open(f.VarsTemplatePath)
	if err != nil {
		return fmt.Errorf("vm: open NVRAM template: %w", err)
	}
	defer in.Close()
	out, err := os.OpenFile(f.VarsPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("vm: create NVRAM: %w", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(f.VarsPath)
		return fmt.Errorf("vm: copy NVRAM template: %w", err)
	}
	return out.Close()
}
