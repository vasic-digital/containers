// Package unattend builds answer media for unattended guest installation.
package unattend

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"
	"unicode/utf16"
)

// Windows describes an unattended Windows install (UEFI/GPT) that ends with
// the in-box OpenSSH Server listening.
type Windows struct {
	ComputerName string // 1-15 letters, digits or '-'
	Locale       string // default "en-US"
	TimeZone     string // default "UTC"
	ImageIndex   int    // index inside install.wim
	// AdminPassword is written only into the answer media (obfuscated, not
	// encrypted): treat that media as a secret and delete it after install.
	AdminPassword string
	// HostKey, when set, is the private ed25519 SSH host key (OpenSSH format)
	// that setup.ps1 installs, so the host can pin its public half. It is
	// carried in the answer media only; treat that media as a secret.
	HostKey []byte
	// ExtraSetup is PowerShell appended to setup.ps1; it runs as SYSTEM in
	// the specialize pass, before the first logon.
	ExtraSetup string
}

var computerName = regexp.MustCompile(`^[A-Za-z0-9-]{1,15}$`)

func (w Windows) validate() error {
	if !computerName.MatchString(w.ComputerName) {
		return fmt.Errorf("unattend: invalid computer name %q", w.ComputerName)
	}
	if w.ImageIndex < 1 {
		return fmt.Errorf("unattend: ImageIndex must be >= 1")
	}
	if w.AdminPassword == "" {
		return fmt.Errorf("unattend: AdminPassword is required")
	}
	return nil
}

// encodedPassword is the answer-file form of a hidden password value.
func encodedPassword(pw, element string) string {
	u := utf16.Encode([]rune(pw + element))
	raw := make([]byte, 0, 2*len(u))
	for _, v := range u {
		raw = append(raw, byte(v), byte(v>>8))
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

const component = `processorArchitecture="amd64" publicKeyToken="31bf3856ad364e35" language="neutral" versionScope="nonSxS"`

var answerTemplate = template.Must(template.New("autounattend").Funcs(template.FuncMap{"x": xmlEscape}).Parse(`<?xml version="1.0" encoding="utf-8"?>
<unattend xmlns="urn:schemas-microsoft-com:unattend" xmlns:wcm="http://schemas.microsoft.com/WMIConfig/2002/State">
  <settings pass="windowsPE">
    <component name="Microsoft-Windows-International-Core-WinPE" {{.Attr}}>
      <SetupUILanguage><UILanguage>{{x .Locale}}</UILanguage></SetupUILanguage>
      <InputLocale>{{x .Locale}}</InputLocale><SystemLocale>{{x .Locale}}</SystemLocale>
      <UILanguage>{{x .Locale}}</UILanguage><UserLocale>{{x .Locale}}</UserLocale>
    </component>
    <component name="Microsoft-Windows-Setup" {{.Attr}}>
      <DiskConfiguration>
        <Disk wcm:action="add">
          <DiskID>0</DiskID>
          <WillWipeDisk>true</WillWipeDisk>
          <CreatePartitions>
            <CreatePartition wcm:action="add"><Order>1</Order><Type>EFI</Type><Size>300</Size></CreatePartition>
            <CreatePartition wcm:action="add"><Order>2</Order><Type>MSR</Type><Size>16</Size></CreatePartition>
            <CreatePartition wcm:action="add"><Order>3</Order><Type>Primary</Type><Extend>true</Extend></CreatePartition>
          </CreatePartitions>
          <ModifyPartitions>
            <ModifyPartition wcm:action="add"><Order>1</Order><PartitionID>1</PartitionID><Format>FAT32</Format><Label>System</Label></ModifyPartition>
            <ModifyPartition wcm:action="add"><Order>2</Order><PartitionID>2</PartitionID></ModifyPartition>
            <ModifyPartition wcm:action="add"><Order>3</Order><PartitionID>3</PartitionID><Format>NTFS</Format><Label>Windows</Label><Letter>C</Letter></ModifyPartition>
          </ModifyPartitions>
        </Disk>
      </DiskConfiguration>
      <ImageInstall>
        <OSImage>
          <InstallFrom><MetaData wcm:action="add"><Key>/IMAGE/INDEX</Key><Value>{{.ImageIndex}}</Value></MetaData></InstallFrom>
          <InstallTo><DiskID>0</DiskID><PartitionID>3</PartitionID></InstallTo>
        </OSImage>
      </ImageInstall>
      <UserData><AcceptEula>true</AcceptEula><FullName>unattended</FullName><Organization>unattended</Organization></UserData>
    </component>
  </settings>
  <settings pass="specialize">
    <component name="Microsoft-Windows-Shell-Setup" {{.Attr}}>
      <ComputerName>{{x .ComputerName}}</ComputerName>
      <TimeZone>{{x .TimeZone}}</TimeZone>
    </component>
    <component name="Microsoft-Windows-Deployment" {{.Attr}}>
      <RunSynchronous>
        <RunSynchronousCommand wcm:action="add">
          <Order>1</Order>
          <Path>{{x .SetupLauncher}}</Path>
        </RunSynchronousCommand>
      </RunSynchronous>
    </component>
  </settings>
  <settings pass="oobeSystem">
    <component name="Microsoft-Windows-International-Core" {{.Attr}}>
      <InputLocale>{{x .Locale}}</InputLocale><SystemLocale>{{x .Locale}}</SystemLocale>
      <UILanguage>{{x .Locale}}</UILanguage><UserLocale>{{x .Locale}}</UserLocale>
    </component>
    <component name="Microsoft-Windows-Shell-Setup" {{.Attr}}>
      <OOBE>
        <HideEULAPage>true</HideEULAPage>
        <HideOEMRegistrationScreen>true</HideOEMRegistrationScreen>
        <HideOnlineAccountScreens>true</HideOnlineAccountScreens>
        <HideWirelessSetupInOOBE>true</HideWirelessSetupInOOBE>
        <ProtectYourPC>3</ProtectYourPC>
      </OOBE>
      <UserAccounts>
        <AdministratorPassword><Value>{{.Password}}</Value><PlainText>false</PlainText></AdministratorPassword>
      </UserAccounts>
    </component>
  </settings>
</unattend>
`))

// setupLauncher finds setup.ps1 on whichever drive the answer media got. It
// must stay within the 259 character RunSynchronous Path limit.
const setupLauncher = `powershell -NoProfile -ExecutionPolicy Bypass -Command "Get-PSDrive -PSProvider FileSystem|%{$p=$_.Root+'setup.ps1';if(Test-Path $p){& $p}}"`

// Autounattend renders autounattend.xml.
func (w Windows) Autounattend() ([]byte, error) {
	if err := w.validate(); err != nil {
		return nil, err
	}
	if w.Locale == "" {
		w.Locale = "en-US"
	}
	if w.TimeZone == "" {
		w.TimeZone = "UTC"
	}
	var out bytes.Buffer
	err := answerTemplate.Execute(&out, struct {
		Windows
		Attr, Password, SetupLauncher string
	}{w, component, encodedPassword(w.AdminPassword, "AdministratorPassword"), setupLauncher})
	if err != nil {
		return nil, fmt.Errorf("unattend: render: %w", err)
	}
	return out.Bytes(), nil
}

// hostKeyMediaName is the host key's file name on the media and in the guest.
const hostKeyMediaName = "ssh_host_ed25519_key"

// hostKeySetup replaces the generated ed25519 host key. The first start makes
// sshd create ProgramData\ssh with the ACL it insists on; the key file must be
// readable by SYSTEM and Administrators only. If a step fails the guest keeps
// another key and the host refuses to log in.
var hostKeySetup = []string{
	"Start-Service -Name sshd",
	"Stop-Service -Name sshd",
	"$k=Join-Path $env:ProgramData 'ssh\\" + hostKeyMediaName + "'",
	"Copy-Item -LiteralPath (Join-Path $PSScriptRoot '" + hostKeyMediaName + "') -Destination $k -Force",
	"attrib.exe -R $k",
	"icacls.exe $k /inheritance:r /grant '*S-1-5-18:F' '*S-1-5-32-544:F'",
	"Remove-Item -LiteralPath \"$k.pub\" -Force -ErrorAction SilentlyContinue",
}

// SetupScript renders setup.ps1.
func (w Windows) SetupScript() string {
	lines := []string{
		"$ErrorActionPreference='Continue'",
		"Start-Transcript -Path C:\\unattend-setup.log",
		"Set-Service -Name sshd -StartupType Automatic",
	}
	if len(w.HostKey) > 0 {
		lines = append(lines, hostKeySetup...)
	}
	lines = append(lines,
		"Start-Service -Name sshd",
		"New-NetFirewallRule -Name unattend-sshd -DisplayName 'OpenSSH (unattended)' -Direction Inbound -Protocol TCP -LocalPort 22 -Action Allow -Profile Any",
		w.ExtraSetup,
		"Stop-Transcript",
	)
	return strings.Join(lines, "\r\n") + "\r\n"
}

// WriteMedia writes the answer ISO (mode 0600) with xorriso. The staging
// directory, which holds the answer file, is private and removed.
func (w Windows) WriteMedia(ctx context.Context, isoPath string) error {
	answer, err := w.Autounattend()
	if err != nil {
		return err
	}
	staging, err := os.MkdirTemp(filepath.Dir(isoPath), ".unattend-*")
	if err != nil {
		return fmt.Errorf("unattend: staging: %w", err)
	}
	defer func() { _ = os.RemoveAll(staging) }()
	files := map[string][]byte{"autounattend.xml": answer, "setup.ps1": []byte(w.SetupScript())}
	if len(w.HostKey) > 0 {
		files[hostKeyMediaName] = w.HostKey
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(staging, name), data, 0o600); err != nil {
			return fmt.Errorf("unattend: staging: %w", err)
		}
	}
	// Pre-create the output 0600 so it is never readable by others.
	f, err := os.OpenFile(isoPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("unattend: output: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("unattend: output: %w", err)
	}
	cmd := exec.CommandContext(ctx, "xorriso", "-as", "mkisofs", "-quiet", "-J", "-r", "-V", "UNATTEND", "-o", isoPath, staging)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(isoPath)
		return fmt.Errorf("unattend: xorriso: %w: %s", err, out)
	}
	return os.Chmod(isoPath, 0o600)
}
