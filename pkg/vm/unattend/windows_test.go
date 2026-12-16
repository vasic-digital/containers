package unattend

import (
	"context"
	"encoding/base64"
	"encoding/xml"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func cfg() Windows {
	return Windows{ComputerName: "GUEST1", ImageIndex: 1, AdminPassword: `Ab<&>"9-x`}
}

func wellFormed(t *testing.T, b []byte) {
	t.Helper()
	d := xml.NewDecoder(strings.NewReader(string(b)))
	for {
		_, err := d.Token()
		if err == io.EOF {
			return
		}
		require.NoError(t, err)
	}
}

func TestAutounattend_WellFormedAndHidesPlaintext(t *testing.T) {
	out, err := cfg().Autounattend()
	require.NoError(t, err)
	wellFormed(t, out)
	s := string(out)
	for _, want := range []string{"<Type>EFI</Type>", "<Type>MSR</Type>", "<WillWipeDisk>true</WillWipeDisk>",
		"/IMAGE/INDEX", "<AcceptEula>true</AcceptEula>", "<ComputerName>GUEST1</ComputerName>", `pass="oobeSystem">
    <component name="Microsoft-Windows-International-Core"`, "setup.ps1"} {
		assert.Contains(t, s, want)
	}
	assert.NotContains(t, s, `Ab<&>`)
	assert.NotContains(t, s, "Ab&lt;")
	u := utf16.Encode([]rune(`Ab<&>"9-xAdministratorPassword`))
	raw := make([]byte, 0, 2*len(u))
	for _, v := range u {
		raw = append(raw, byte(v), byte(v>>8))
	}
	assert.Contains(t, s, base64.StdEncoding.EncodeToString(raw))
	for _, line := range strings.Split(s, "\n") {
		if i := strings.Index(line, "<Path>"); i >= 0 {
			assert.LessOrEqual(t, len(line[i:]), 259+len("<Path></Path>")+60, "RunSynchronous Path limit")
		}
	}
}

func TestAutounattend_Validation(t *testing.T) {
	for _, mutate := range []func(*Windows){
		func(c *Windows) { c.AdminPassword = "" },
		func(c *Windows) { c.ImageIndex = 0 },
		func(c *Windows) { c.ComputerName = "has space" },
		func(c *Windows) { c.ComputerName = "ABCDEFGHIJKLMNOPQ" },
	} {
		c := cfg()
		mutate(&c)
		_, err := c.Autounattend()
		assert.Error(t, err)
	}
}

func TestSetupScript_EnablesSSHAndRunsExtra(t *testing.T) {
	c := cfg()
	c.ExtraSetup = "Write-Output extra-step"
	s := c.SetupScript()
	for _, want := range []string{"sshd", "Start-Service -Name sshd", "New-NetFirewallRule", "LocalPort 22", "extra-step"} {
		assert.Contains(t, s, want)
	}
	assert.NotContains(t, s, c.AdminPassword)
}

func TestWriteMedia_ISOIsPrivateAndStagingRemoved(t *testing.T) {
	dir := t.TempDir()
	iso := filepath.Join(dir, "cfg.iso")
	require.NoError(t, cfg().WriteMedia(context.Background(), iso))
	st, err := os.Stat(iso)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "staging directory holding the password must be removed")
}

func TestSetupScript_InstallsHostKeyFromMedia(t *testing.T) {
	c := cfg()
	assert.NotContains(t, c.SetupScript(), "ssh_host_ed25519_key")
	c.HostKey = []byte("PRIVATE-MATERIAL")
	s := c.SetupScript()
	for _, want := range []string{"Join-Path $PSScriptRoot 'ssh_host_ed25519_key'", "/inheritance:r", "*S-1-5-18:F", "*S-1-5-32-544:F"} {
		assert.Contains(t, s, want)
	}
	// The key never enters the script, which PowerShell may log.
	assert.NotContains(t, s, "PRIVATE-MATERIAL")
	assert.Less(t, strings.Index(s, "Copy-Item"), strings.LastIndex(s, "Start-Service -Name sshd"))
	assert.Less(t, strings.LastIndex(s, "Start-Service -Name sshd"), strings.Index(s, "New-NetFirewallRule"))
}

func TestWriteMedia_CarriesHostKey(t *testing.T) {
	c := cfg()
	c.HostKey = []byte("PRIVATE-MATERIAL")
	iso := filepath.Join(t.TempDir(), "cfg.iso")
	require.NoError(t, c.WriteMedia(context.Background(), iso))
	b, err := os.ReadFile(iso)
	require.NoError(t, err)
	assert.Contains(t, string(b), "PRIVATE-MATERIAL")
}
