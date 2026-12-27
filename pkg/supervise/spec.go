// Package supervise renders rootless systemd user units and Podman quadlet
// .container files that supervise one container workload with a restart
// policy, resource limits, environment passed BY NAME and a health check, and
// plain user units for one host command (CommandSpec).
//
// It only renders text (and writes it atomically on request). It never starts,
// enables or talks to systemd; the caller does that. No secret value can enter
// a rendered file: environment variables are names, resolved at start time
// from the supervisor's environment or from an EnvironmentFile path that is
// referenced but never read here.
package supervise

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// RestartPolicy is the systemd Restart= value.
type RestartPolicy string

// Supported restart policies.
const (
	RestartNo         RestartPolicy = "no"
	RestartOnFailure  RestartPolicy = "on-failure"
	RestartAlways     RestartPolicy = "always"
	RestartOnAbnormal RestartPolicy = "on-abnormal"
)

// Restart describes the supervision restart behaviour.
type Restart struct {
	Policy RestartPolicy
	// Delay is RestartSec (>= 0; 0 = systemd default).
	Delay time.Duration
	// StartLimitBurst / StartLimitInterval bound restart storms. Zero values
	// keep the systemd defaults.
	StartLimitBurst    int
	StartLimitInterval time.Duration
}

// Limits are cgroup limits applied through systemd (the unit's cgroup holds
// the container because the generated command uses --cgroups=split / quadlet).
type Limits struct {
	// MemoryMax is a systemd size such as "512M" or "2G".
	MemoryMax string
	// CPUPercent is CPUQuota in percent of one CPU (100 = one CPU); 0 = none.
	CPUPercent int
	// Tasks is TasksMax; 0 = none.
	Tasks int
}

// Health is a container health check. Cmd is an argv executed inside the
// container; a failing check kills the container so Restart applies.
type Health struct {
	Cmd         []string
	Interval    time.Duration
	Timeout     time.Duration
	Retries     int
	StartPeriod time.Duration
}

// Volume is a typed mount. Source is an absolute host path or a named volume.
type Volume struct {
	Source   string
	Target   string
	ReadOnly bool
}

// Spec describes one supervised container.
type Spec struct {
	// Name is the unit/container name: [a-z0-9][a-z0-9_.-]{0,62}.
	Name        string
	Description string
	// Executable is the absolute path of the container engine binary (resolve
	// it with the runtime package; it is never defaulted here). Used by the
	// systemd unit only; quadlet ignores it.
	Executable string
	Image      string
	Command    []string
	// EnvNames are environment variable NAMES. Values are never accepted.
	EnvNames []string
	// EnvFile is an optional absolute path rendered as EnvironmentFile=-<path>
	// (the file is read by systemd at start, never by this package).
	EnvFile string
	// Publish entries are "[ip:]host:container[/proto]".
	Publish []string
	Volumes []Volume
	Restart Restart
	Limits  Limits
	Health  *Health
	// ReadOnlyRootFS adds --read-only.
	ReadOnlyRootFS bool
	// StopTimeout is the grace period before SIGKILL (0 = engine default).
	StopTimeout time.Duration
	// After lists extra unit names to order after (e.g. network-online.target).
	// Unit names here, in BindsTo and in WantedBy may carry systemd escapes
	// as printed by systemd-escape, e.g. `run-media-u-my\x2ddata.mount`.
	After []string
	// BindsTo lists units this one cannot run without: it stops when one of
	// them stops, and a start fails if one does not exist. List the same unit
	// in After too, so that it must be active before this unit starts.
	BindsTo []string
	// WantedBy lists the units that start this one once it is enabled; empty
	// means default.target. For a service on a volume mounted by hand or by
	// udisks at M, whose mount unit is MU, use ConditionMountPoints M and
	// After, BindsTo and WantedBy MU: mounting starts the service and
	// unmounting stops it. A start while the volume is not mounted does not
	// run the service and is not retried.
	WantedBy []string
	// RequiresMounts are absolute host paths rendered as RequiresMountsFor=
	// in [Unit]: systemd then orders the service after, and requires, the
	// mount units covering each path, so it starts only once e.g. a LUKS or
	// external volume is mounted (and stops with it). The requirement holds
	// only for mounts that have a unit file (e.g. from fstab); for a volume
	// mounted by hand or by udisks use ConditionMountPoints. Source paths of
	// Volumes are NOT added automatically; list them here when they live on
	// such a mount.
	RequiresMounts []string
	// ConditionMountPoints are absolute host paths rendered as
	// ConditionPathIsMountPoint= in [Unit]. Each must be the mount point
	// itself, not a directory below it. systemd checks them at every start,
	// however the volume was mounted. If one is not mounted the start is
	// SKIPPED, not failed: Restart= does not retry it, so whatever mounts the
	// volume must start the unit afterwards (see WantedBy). Unlike
	// RequiresMounts, a later unmount does not stop the service (see BindsTo).
	ConditionMountPoints []string
}

// Rendered is a generated file ready to write.
type Rendered struct {
	// FileName is "<name>.service" or "<name>.container".
	FileName string
	Content  string
}

var (
	nameRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)
	envRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	sizeRe   = regexp.MustCompile(`^[1-9][0-9]*[KMGT]?$`)
	unitRe   = regexp.MustCompile(`^([A-Za-z0-9:_.@-]|\\x[0-9a-f]{2})+\.(service|target|socket|mount)$`)
	portRe   = regexp.MustCompile(`^(([0-9]{1,3}(\.[0-9]{1,3}){3}|\[[0-9a-fA-F:]+\]):)?[0-9]{1,5}:[0-9]{1,5}(/(tcp|udp))?$`)
	imageRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@+-]*$`)
	volNameR = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
)

// ErrInvalidSpec wraps every validation failure.
var ErrInvalidSpec = errors.New("supervise: invalid spec")

func bad(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidSpec, fmt.Sprintf(format, a...))
}

func clean(field, v string) error {
	if strings.ContainsAny(v, "\x00\n\r") {
		return bad("%s contains a control character", field)
	}
	return nil
}

// continues reports whether a line ending in v would be joined with the next
// one, which silently swallows that directive (e.g. a mount guard). systemd
// joins on a final backslash; quadlet also when whitespace follows it.
func continues(v string) bool { return strings.HasSuffix(strings.TrimSpace(v), `\`) }

// Validate checks the spec without rendering.
func (s Spec) Validate() error { return s.validate(true) }

func (s Spec) validate(needExec bool) error {
	if err := s.validateCommon(); err != nil {
		return err
	}
	if needExec && (!path.IsAbs(s.Executable) || clean("executable", s.Executable) != nil ||
		strings.ContainsAny(s.Executable, " \t")) {
		return bad("executable must be an absolute path without whitespace")
	}
	if !imageRe.MatchString(s.Image) {
		return bad("image %q is not a valid reference", s.Image)
	}
	for _, c := range s.Command {
		if err := clean("command", c); err != nil {
			return err
		}
	}
	for _, e := range s.EnvNames {
		if !envRe.MatchString(e) {
			return bad("env %q is not a bare variable name (values are refused)", e)
		}
	}
	for _, p := range s.Publish {
		if !portRe.MatchString(p) {
			return bad("publish %q is not [ip:]host:container[/proto]", p)
		}
	}
	for _, v := range s.Volumes {
		if err := validVolume(v); err != nil {
			return err
		}
	}
	if h := s.Health; h != nil {
		if len(h.Cmd) == 0 {
			return bad("health needs a command")
		}
		for _, c := range h.Cmd {
			if err := clean("health command", c); err != nil {
				return err
			}
		}
		if h.Interval < 0 || h.Timeout < 0 || h.Retries < 0 || h.StartPeriod < 0 {
			return bad("negative health value")
		}
	}
	return nil
}

// validateCommon checks the fields that container and command units share.
func (s Spec) validateCommon() error {
	if !nameRe.MatchString(s.Name) {
		return bad("name %q does not match %s", s.Name, nameRe)
	}
	if err := clean("description", s.Description); err != nil {
		return err
	}
	if continues(s.Description) {
		return bad("description must not end in a backslash")
	}
	if s.EnvFile != "" && (!path.IsAbs(s.EnvFile) || strings.ContainsAny(s.EnvFile, "\x00\n\r %\\")) {
		return bad("env file must be an absolute path without spaces, %% or backslash")
	}
	switch s.Restart.Policy {
	case RestartNo, RestartOnFailure, RestartAlways, RestartOnAbnormal:
	default:
		return bad("restart policy %q unsupported", s.Restart.Policy)
	}
	if s.Restart.Delay < 0 || s.Restart.StartLimitBurst < 0 || s.Restart.StartLimitInterval < 0 ||
		s.StopTimeout < 0 {
		return bad("negative duration or count")
	}
	if s.Limits.MemoryMax != "" && !sizeRe.MatchString(s.Limits.MemoryMax) {
		return bad("memory %q is not a size like 512M", s.Limits.MemoryMax)
	}
	if s.Limits.CPUPercent < 0 || s.Limits.CPUPercent > 6400 || s.Limits.Tasks < 0 {
		return bad("cpu percent or tasks out of range")
	}
	for _, m := range s.RequiresMounts {
		if err := validMountPath(m); err != nil {
			return err
		}
	}
	for _, m := range s.ConditionMountPoints {
		if err := validMountPath(m); err != nil {
			return err
		}
		if m == "/" {
			return bad("condition mount point / is always mounted and guards nothing")
		}
	}
	for _, d := range []struct {
		field string
		units []string
	}{{"after", s.After}, {"binds-to", s.BindsTo}, {"wanted-by", s.WantedBy}} {
		for _, u := range d.units {
			if !unitRe.MatchString(u) {
				return bad("%s %q is not a unit name", d.field, u)
			}
		}
	}
	return nil
}

// Longest path (PATH_MAX without its NUL) and path component systemd accepts.
const (
	maxPath      = 4095
	maxComponent = 255
)

func validMountPath(m string) error {
	if !path.IsAbs(m) || strings.ContainsAny(m, ": %\"'\\") || path.Clean(m) != m {
		return bad("mount path %q must be a clean absolute path without whitespace : %% quotes or backslash", m)
	}
	if !utf8.ValidString(m) || strings.ContainsFunc(m, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return bad("mount path %q contains a control character or invalid UTF-8", m)
	}
	// systemd ignores a longer path with only a warning, which drops the guard.
	if len(m) > maxPath {
		return bad("mount path is longer than %d bytes", maxPath)
	}
	for _, c := range strings.Split(m, "/") {
		if len(c) > maxComponent {
			return bad("mount path has a component longer than %d bytes", maxComponent)
		}
	}
	return nil
}

func validVolume(v Volume) error {
	if !path.IsAbs(v.Target) || strings.ContainsAny(v.Target, ":\x00\n\r %\"' \t") {
		return bad("volume target %q must be an absolute path without : %% quotes or whitespace", v.Target)
	}
	if continues(v.Target) {
		return bad("volume target %q must not end in a backslash", v.Target)
	}
	if path.IsAbs(v.Source) {
		if strings.ContainsAny(v.Source, ":\x00\n\r %\"' \t") || path.Clean(v.Source) != v.Source {
			return bad("volume source %q must be a clean path without : %% quotes or whitespace", v.Source)
		}
		return nil
	}
	if !volNameR.MatchString(v.Source) {
		return bad("volume source %q is neither an absolute path nor a volume name", v.Source)
	}
	return nil
}

func secs(d time.Duration) string { return fmt.Sprintf("%d", int64((d+time.Second-1)/time.Second)) }
