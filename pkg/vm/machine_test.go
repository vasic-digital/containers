package vm

import (
	"bufio"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func winSpec() MachineSpec {
	return MachineSpec{
		Name: "g", MemoryMB: 5120, CPUs: 4, KVM: true, SecureBootSMM: true,
		Firmware:  &UEFIFirmware{CodePath: "/fw/code.fd", VarsPath: "/run/vars.fd", SecureBoot: true},
		TPM:       &TPMSpec{SocketPath: "/s/tpm.sock", StateDir: "/s/state"},
		Disks:     []DiskSpec{{Path: "/d/a,b.qcow2", Bus: "nvme", BootIndex: 2}},
		CDROMs:    []CDROMSpec{{Path: "/i/os.iso", BootIndex: 1}, {Path: "/i/cfg.iso"}},
		NetModel:  "e1000e",
		Forwards:  []PortForward{{HostPort: 2222, GuestPort: 22}},
		QMPSocket: "/s/qmp.sock",
	}
}

func joined(t *testing.T, s MachineSpec) string {
	t.Helper()
	args, err := s.Args()
	require.NoError(t, err)
	return strings.Join(args, " ")
}

func TestMachineSpec_Args_UEFISecureBootTPMAndDevices(t *testing.T) {
	got := joined(t, winSpec())
	for _, want := range []string{
		"-machine q35,smm=on", "-accel kvm", "-cpu host", "-m 5120", "-smp 4",
		"driver=cfi.pflash01,property=secure,value=on",
		"if=pflash,format=raw,unit=0,readonly=on,file=/fw/code.fd",
		"if=pflash,format=raw,unit=1,file=/run/vars.fd",
		"socket,id=chrtpm,path=/s/tpm.sock", "emulator,id=tpm0,chardev=chrtpm", "tpm-tis,tpmdev=tpm0",
		"file=/d/a,,b.qcow2,if=none,id=disk0,format=qcow2", "nvme,drive=disk0,serial=disk0,bootindex=2",
		"file=/i/os.iso,if=none,id=cd0,media=cdrom,readonly=on", "ide-cd,drive=cd0,bus=ide.0,bootindex=1",
		"ide-cd,drive=cd1,bus=ide.1",
		"user,id=net0,hostfwd=tcp:127.0.0.1:2222-:22", "e1000e,netdev=net0",
		"-qmp unix:/s/qmp.sock,server=on,wait=off", "-display none", "-monitor none",
	} {
		assert.Contains(t, got, want)
	}
}

func TestMachineSpec_Args_MinimalHasNoOptionalDevices(t *testing.T) {
	got := joined(t, MachineSpec{Name: "m", Disks: []DiskSpec{{Path: "/d.qcow2"}}})
	for _, absent := range []string{"pflash", "tpm", "hostfwd", "kvm", "-qmp", "cfi.pflash01"} {
		assert.NotContains(t, got, absent)
	}
	assert.Contains(t, got, "-m 2048")
	assert.Contains(t, got, "-smp 2")
	assert.Contains(t, got, "virtio-blk-pci,drive=disk0")
}

func TestMachineSpec_Args_RejectsInvalid(t *testing.T) {
	cases := map[string]func(*MachineSpec){
		"unknown bus":          func(s *MachineSpec) { s.Disks[0].Bus = "floppy" },
		"empty disk path":      func(s *MachineSpec) { s.Disks[0].Path = "" },
		"no drives":            func(s *MachineSpec) { s.Disks, s.CDROMs = nil, nil },
		"secure boot no smm":   func(s *MachineSpec) { s.SecureBootSMM = false },
		"bad forward":          func(s *MachineSpec) { s.Forwards[0].HostPort = 0 },
		"long qmp socket":      func(s *MachineSpec) { s.QMPSocket = "/" + strings.Repeat("a", 120) },
		"too many sata slots":  func(s *MachineSpec) { s.CDROMs = make([]CDROMSpec, 7) },
		"firmware no varspath": func(s *MachineSpec) { s.Firmware.VarsPath = "" },
	}
	for name, mutate := range cases {
		s := winSpec()
		mutate(&s)
		_, err := s.Args()
		assert.Error(t, err, name)
	}
}

func TestPrepareVars_CopiesTemplateOnceAndKeepsExisting(t *testing.T) {
	dir := t.TempDir()
	tmpl := filepath.Join(dir, "tmpl")
	dst := filepath.Join(dir, "vars")
	require.NoError(t, os.WriteFile(tmpl, []byte("fresh"), 0o644))
	fw := &UEFIFirmware{VarsTemplatePath: tmpl, VarsPath: dst}
	require.NoError(t, prepareVars(fw))
	b, _ := os.ReadFile(dst)
	assert.Equal(t, "fresh", string(b))
	require.NoError(t, os.WriteFile(dst, []byte("booted"), 0o600))
	require.NoError(t, prepareVars(fw))
	b, _ = os.ReadFile(dst)
	assert.Equal(t, "booted", string(b), "existing NVRAM must never be overwritten")
}

// fakeQMP speaks enough QMP over a unix socket to record commands.
func fakeQMP(t *testing.T) (string, func() []string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "qmp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "q")
	l, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	var mu sync.Mutex
	var got []string
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = c.Write([]byte("{\"QMP\":{}}\n"))
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					mu.Lock()
					got = append(got, strings.TrimSpace(line))
					mu.Unlock()
					resp := "{\"return\":{}}\n"
					if strings.Contains(line, "query-status") {
						resp = "{\"event\":\"X\"}\n{\"return\":{\"status\":\"running\"}}\n"
					}
					if strings.Contains(line, "boom") {
						resp = "{\"error\":{\"class\":\"GenericError\"}}\n"
					}
					_, _ = c.Write([]byte(resp))
				}
			}()
		}
	}()
	return sock, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), got...) }
}

func TestQMPExec_SendKeyStatusAndError(t *testing.T) {
	sock, got := fakeQMP(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	i := &Instance{spec: MachineSpec{QMPSocket: sock}}
	require.NoError(t, i.SendKey(ctx, "spc"))
	st, err := i.Status(ctx)
	require.NoError(t, err)
	assert.Equal(t, "running", st)
	require.NoError(t, i.Screendump(ctx, "/x/shot.png"))
	_, err = i.qmpExec(ctx, "boom", nil)
	assert.ErrorContains(t, err, "GenericError")
	all := strings.Join(got(), "\n")
	assert.Contains(t, all, `"send-key"`)
	assert.Contains(t, all, `"data":"spc"`)
	assert.Contains(t, all, `"format":"png"`)
}

func TestStartMachine_DeadOnArrivalReportsStderr(t *testing.T) {
	spec := MachineSpec{Name: "x", Binary: "sh", Disks: []DiskSpec{{Path: "/nonexistent"}}}
	_, err := StartMachine(context.Background(), spec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exited immediately")
}

func TestInstanceStop_KillsOwnProcessWhenNoQMP(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fakeqemu")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755))
	inst, err := StartMachine(context.Background(), MachineSpec{Name: "x", Binary: bin, Disks: []DiskSpec{{Path: "/d"}}})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.NoError(t, inst.Stop(ctx, 200*time.Millisecond))
	select {
	case <-inst.Done():
	default:
		t.Fatal("process still running after Stop")
	}
}

func TestStartMachine_RefusesControlSocketInUse(t *testing.T) {
	sock, _ := fakeQMP(t)
	spec := MachineSpec{Name: "x", Binary: "true", Disks: []DiskSpec{{Path: "/d"}}, QMPSocket: sock}
	_, err := StartMachine(context.Background(), spec)
	require.ErrorContains(t, err, "in use")
	_, statErr := os.Stat(sock)
	require.NoError(t, statErr, "a live socket must not be removed")
}

func TestRemoveStaleSocket_RemovesOnlyDeadSockets(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	require.Error(t, removeStaleSocket(file), "a regular file is not ours to delete")
	require.NoError(t, removeStaleSocket(filepath.Join(dir, "absent")))
}

func TestMachineSpec_Args_RejectsCommaInTPMPaths(t *testing.T) {
	s := winSpec()
	s.TPM.StateDir = "/s/a,b"
	_, err := s.Args()
	assert.Error(t, err)
}
