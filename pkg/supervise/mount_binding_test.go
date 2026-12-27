package supervise

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	mountPoint = "/run/media/u/jsk-data"
	mountUnit  = `run-media-u-jsk\x2ddata.mount`
)

type deps struct{ after, bindsTo, wantedBy []string }

// renderers renders the same dependencies through all three unit kinds.
var renderers = map[string]func(deps) (Rendered, error){
	"unit":    func(d deps) (Rendered, error) { return RenderUnit(boundSpec(d)) },
	"quadlet": func(d deps) (Rendered, error) { return RenderQuadlet(boundSpec(d)) },
	"command": func(d deps) (Rendered, error) {
		s := goodCommandSpec()
		s.RequiresMounts, s.ConditionMountPoints = nil, []string{mountPoint}
		s.After, s.BindsTo, s.WantedBy = d.after, d.bindsTo, d.wantedBy
		return RenderCommandUnit(s)
	},
}

func boundSpec(d deps) Spec {
	s := goodSpec()
	s.RequiresMounts, s.ConditionMountPoints = nil, []string{mountPoint}
	s.After, s.BindsTo, s.WantedBy = d.after, d.bindsTo, d.wantedBy
	return s
}

var boundToMount = deps{[]string{mountUnit}, []string{mountUnit}, []string{mountUnit}}

func TestMountBinding_Rendered(t *testing.T) {
	for name, render := range renderers {
		r, err := render(deps{})
		require.NoError(t, err, name)
		assert.NotContains(t, r.Content, "BindsTo", name+": unset")
		assert.True(t, strings.HasSuffix(r.Content, "\n\n[Install]\nWantedBy=default.target\n"), name+": unset")

		r, err = render(boundToMount)
		require.NoError(t, err, name)
		_, unit, _ := strings.Cut(r.Content, "[Unit]\n")
		unit, _, _ = strings.Cut(unit, "\n[")
		assert.Contains(t, unit, "\nAfter="+mountUnit+"\nBindsTo="+mountUnit+
			"\nConditionPathIsMountPoint="+mountPoint+"\n", name)
		assert.True(t, strings.HasSuffix(r.Content, "\n\n[Install]\nWantedBy="+mountUnit+"\n"), name)

		r, err = render(deps{bindsTo: []string{"a.service", "b.mount"}, wantedBy: []string{"c.target", "d.mount"}})
		require.NoError(t, err, name)
		assert.Contains(t, r.Content, "\nBindsTo=a.service\nBindsTo=b.mount\n", name)
		assert.Contains(t, r.Content, "\nWantedBy=c.target\nWantedBy=d.mount\n", name)
	}
}

func TestUnitNames_RefuseInjectionAndBadEscapes(t *testing.T) {
	fields := map[string]func(string) deps{
		"after":     func(u string) deps { return deps{after: []string{u}} },
		"binds-to":  func(u string) deps { return deps{bindsTo: []string{u}} },
		"wanted-by": func(u string) deps { return deps{wantedBy: []string{u}} },
	}
	for rname, render := range renderers {
		for fname, set := range fields {
			for _, u := range []string{"", "x", ".mount", "a b.mount", "a%h.mount", `a".mount`, "a'.mount", "a/b.mount",
				"a.mount\nExecStart=/bin/evil", "a.mount\n", "a.mount b.mount", `a.mount\`,
				`a\.mount`, `a\-b.mount`, `a\nb.mount`, `a\x2.mount`, `a\x2g.mount`, `a\x2Db.mount`,
				`a\\x2db.mount`, `a\u002db.mount`} {
				r, err := render(set(u))
				assert.ErrorIs(t, err, ErrInvalidSpec, "%s %s %q", rname, fname, u)
				assert.Empty(t, r, "%s %s %q", rname, fname, u)
			}
		}
	}
}

// The escaped name in the constants is the one systemd derives from the path.
func TestMountUnitConstantMatchesSystemdEscape(t *testing.T) {
	out, err := exec.Command(needTool(t, "systemd-escape"), "--path", "--suffix=mount", mountPoint).Output()
	require.NoError(t, err)
	assert.Equal(t, mountUnit, strings.TrimSpace(string(out)))
}

// systemd loads the rendered unit and resolves BindsTo= to the escaped mount
// unit: verification passes with that unit present and fails without it.
func TestSystemdAnalyzeVerify_MountBinding(t *testing.T) {
	podman := needTool(t, "podman") // ExecStart= of the container unit must exist
	for _, name := range []string{"unit", "command"} {
		r, err := renderers[name](boundToMount)
		require.NoError(t, err)
		r.Content = strings.ReplaceAll(r.Content, `"/usr/bin/podman"`, `"`+podman+`"`)
		dir := t.TempDir()
		p, err := Write(dir, r)
		require.NoError(t, err)
		out, err := analyze(t, p)
		assert.Error(t, err, name+": mount unit is missing")
		assert.Contains(t, out, mountUnit+" not found", name)

		require.NoError(t, os.WriteFile(filepath.Join(dir, mountUnit),
			[]byte("[Mount]\nWhat=tmpfs\nType=tmpfs\nWhere="+mountPoint+"\n"), 0o600))
		out, err = analyze(t, p)
		assert.NoError(t, err, name+": "+out)
		assert.Empty(t, out, name)
	}
}

// Enabling must link the unit under <mount unit>.wants/, which is what starts
// it when the volume is mounted. --root= works on files only, so the live
// manager is not touched.
func TestMountBinding_InstallLinksUnderMountUnit(t *testing.T) {
	systemctl := needTool(t, "systemctl")
	for _, name := range []string{"unit", "command"} {
		r, err := renderers[name](boundToMount)
		require.NoError(t, err)
		root := t.TempDir()
		units := filepath.Join(root, "etc/systemd/system")
		_, err = Write(units, r)
		require.NoError(t, err)
		out, err := exec.Command(systemctl, "--root="+root, "enable", r.FileName).CombinedOutput()
		require.NoError(t, err, string(out))
		links, err := filepath.Glob(filepath.Join(units, "*.wants", "*"))
		require.NoError(t, err)
		assert.Equal(t, []string{filepath.Join(units, mountUnit+".wants", r.FileName)}, links, name)
	}

	gen := "/usr/lib/systemd/user-generators/podman-user-generator"
	if _, err := os.Stat(gen); err != nil {
		// SKIP-OK: host tool absent; reason printed in the skip message
		t.Skipf("%s missing: quadlet half not checked", gen)
	}
	r, err := renderers["quadlet"](boundToMount)
	require.NoError(t, err)
	src, out := t.TempDir(), t.TempDir()
	_, err = Write(src, r)
	require.NoError(t, err)
	cmd := exec.Command(gen, out, out, out)
	cmd.Env = append(os.Environ(), "QUADLET_UNIT_DIRS="+src)
	b, err := cmd.CombinedOutput()
	require.NoError(t, err, string(b))
	_, err = os.Lstat(filepath.Join(out, mountUnit+".wants", "jobseeker-api.service"))
	assert.NoError(t, err)
	body, err := os.ReadFile(filepath.Join(out, "jobseeker-api.service"))
	require.NoError(t, err)
	assert.Contains(t, string(body), "\nBindsTo="+mountUnit+"\n")
}
