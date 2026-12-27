package supervise

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func goodSpec() Spec {
	return Spec{
		Name:        "jobseeker-api",
		Description: "Job Seeker API (100% rootless)",
		Executable:  "/usr/bin/podman",
		Image:       "localhost/job_seeker:full",
		Command:     []string{"/app/server", "--listen", "0.0.0.0:8080"},
		EnvNames:    []string{"DATABASE_URL", "API_TOKEN"},
		EnvFile:     "/home/u/.config/job_seeker/env",
		Publish:     []string{"127.0.0.1:8080:8080/tcp"},
		Volumes: []Volume{
			{Source: "/srv/js/data", Target: "/data"},
			{Source: "jsconfig", Target: "/etc/js", ReadOnly: true},
		},
		Restart: Restart{Policy: RestartOnFailure, Delay: 5 * time.Second,
			StartLimitBurst: 5, StartLimitInterval: 2 * time.Minute},
		Limits:         Limits{MemoryMax: "512M", CPUPercent: 150, Tasks: 256},
		Health:         &Health{Cmd: []string{"curl", "-f", "http://127.0.0.1:8080/healthz"}, Interval: 30 * time.Second, Timeout: 5 * time.Second, Retries: 3, StartPeriod: 10 * time.Second},
		ReadOnlyRootFS: true,
		StopTimeout:    20 * time.Second,
		After:          []string{"network-online.target"},
		RequiresMounts: []string{"/srv/js/data", "/mnt/luks/js"},
	}
}

// unitInvariants is the oracle for a rendered systemd unit. The mutation
// tests prove each rule fires when the property is removed.
func unitInvariants(s Spec, c string) []string {
	var f []string
	need := func(rule, sub string) {
		if !strings.Contains(c, sub) {
			f = append(f, rule)
		}
	}
	need("restart", "Restart="+string(s.Restart.Policy)+"\n")
	need("memory", "MemoryMax="+s.Limits.MemoryMax+"\n")
	need("cpu", "CPUQuota=150%\n")
	need("tasks", "TasksMax=256\n")
	need("capdrop", `"--cap-drop=all"`)
	need("nonewpriv", `"--security-opt=no-new-privileges"`)
	need("health", `"--health-on-failure=kill"`)
	need("envfile", "EnvironmentFile=-/home/u/.config/job_seeker/env\n")
	need("delegate", "\nNotifyAccess=all\nDelegate=yes\n")
	need("install", "WantedBy=default.target")
	for _, m := range s.RequiresMounts {
		need("requires-mounts-"+m, "RequiresMountsFor="+m+"\n")
	}
	for _, e := range s.EnvNames {
		need("env-name-"+e, `"--env" "`+e+`"`)
	}
	for _, line := range strings.Split(c, "\n") {
		for _, e := range s.EnvNames {
			if strings.Contains(line, e+"=") {
				f = append(f, "env-value-"+e)
			}
		}
	}
	return f
}

func TestRenderUnit_Golden(t *testing.T) {
	r, err := RenderUnit(goodSpec())
	require.NoError(t, err)
	assert.Equal(t, "jobseeker-api.service", r.FileName)
	assert.Empty(t, unitInvariants(goodSpec(), r.Content), r.Content)
	assert.Contains(t, r.Content, "Description=Job Seeker API (100%% rootless)\n")
	assert.Contains(t, r.Content, `"--health-cmd" "'curl' '-f' 'http://127.0.0.1:8080/healthz'"`)
	assert.Contains(t, r.Content, `"--volume" "jsconfig:/etc/js:ro"`)
	assert.Contains(t, r.Content, "RestartSec=5\nMemoryMax")
	assert.Contains(t, r.Content, "StartLimitIntervalSec=120\n")
	assert.Contains(t, r.Content, `"--read-only"`)
	assert.Contains(t, r.Content, `ExecStop="/usr/bin/podman" "stop" "--ignore" "--time" "20" "jobseeker-api"`)
}

func TestRenderUnit_Deterministic(t *testing.T) {
	a, _ := RenderUnit(goodSpec())
	b, _ := RenderUnit(goodSpec())
	assert.Equal(t, a, b)
}

func TestRenderUnit_QuotingNeutralisesInjection(t *testing.T) {
	s := goodSpec()
	s.Command = []string{`a "b" $HOME %h \x`, "two words"}
	r, err := RenderUnit(s)
	require.NoError(t, err)
	assert.Contains(t, r.Content, `"a \"b\" $$HOME %%h \\x" "two words"`)
}

func TestRenderQuadlet_Golden(t *testing.T) {
	r, err := RenderQuadlet(goodSpec())
	require.NoError(t, err)
	assert.Equal(t, "jobseeker-api.container", r.FileName)
	for _, want := range []string{
		"[Container]\n", "ContainerName=jobseeker-api\n", "Image=localhost/job_seeker:full\n",
		"DropCapability=all\n", "NoNewPrivileges=true\n", "ReadOnly=true\n",
		"PodmanArgs=--env DATABASE_URL\n", "PodmanArgs=--env API_TOKEN\n",
		"PublishPort=127.0.0.1:8080:8080/tcp\n", "Volume=jsconfig:/etc/js:ro\n",
		"HealthOnFailure=kill\n", "HealthInterval=30s\n", "HealthRetries=3\n",
		"Restart=on-failure\n", "MemoryMax=512M\n", "CPUQuota=150%\n", "TasksMax=256\n",
		"EnvironmentFile=-/home/u/.config/job_seeker/env\n", "WantedBy=default.target",
	} {
		assert.Contains(t, r.Content, want)
	}
}

func TestSecretValuesNeverRendered(t *testing.T) {
	// A caller trying to smuggle a value through an env name is refused,
	// and a rendered file never contains the process environment's values.
	const secret = "s3cr3t-value-DO-NOT-LEAK"
	t.Setenv("API_TOKEN", secret)
	for _, bad := range []string{"API_TOKEN=" + secret, "API_TOKEN =x", "A B", "", "1ABC", "A-B"} {
		s := goodSpec()
		s.EnvNames = []string{bad}
		_, err := RenderUnit(s)
		assert.ErrorIs(t, err, ErrInvalidSpec, bad)
		_, err = RenderQuadlet(s)
		assert.ErrorIs(t, err, ErrInvalidSpec, bad)
	}
	u, _ := RenderUnit(goodSpec())
	q, _ := RenderQuadlet(goodSpec())
	assert.NotContains(t, u.Content, secret)
	assert.NotContains(t, q.Content, secret)
}

func TestValidate_RejectsMutatedSpecs(t *testing.T) {
	muts := map[string]func(*Spec){
		"name upper":        func(s *Spec) { s.Name = "Bad" },
		"name slash":        func(s *Spec) { s.Name = "a/b" },
		"name empty":        func(s *Spec) { s.Name = "" },
		"exec relative":     func(s *Spec) { s.Executable = "podman" },
		"exec space":        func(s *Spec) { s.Executable = "/usr/bin/pod man" },
		"image empty":       func(s *Spec) { s.Image = "" },
		"image injection":   func(s *Spec) { s.Image = "x --privileged" },
		"command newline":   func(s *Spec) { s.Command = []string{"a\nExecStartPre=/bin/evil"} },
		"desc newline":      func(s *Spec) { s.Description = "x\n[Service]\nExecStart=/bin/evil" },
		"envfile relative":  func(s *Spec) { s.EnvFile = "env" },
		"envfile percent":   func(s *Spec) { s.EnvFile = "/a/%h/env" },
		"publish garbage":   func(s *Spec) { s.Publish = []string{"8080"} },
		"publish injection": func(s *Spec) { s.Publish = []string{"80:80 --privileged"} },
		"vol target rel":    func(s *Spec) { s.Volumes[0].Target = "data" },
		"vol colon":         func(s *Spec) { s.Volumes[0].Source = "/a:/b" },
		"vol dotdot":        func(s *Spec) { s.Volumes[0].Source = "/a/../etc" },
		"vol badname":       func(s *Spec) { s.Volumes[1].Source = "-x" },
		"restart bogus":     func(s *Spec) { s.Restart.Policy = "sometimes" },
		"restart empty":     func(s *Spec) { s.Restart.Policy = "" },
		"neg delay":         func(s *Spec) { s.Restart.Delay = -1 },
		"mem bogus":         func(s *Spec) { s.Limits.MemoryMax = "lots" },
		"mem zero":          func(s *Spec) { s.Limits.MemoryMax = "0" },
		"cpu neg":           func(s *Spec) { s.Limits.CPUPercent = -1 },
		"tasks neg":         func(s *Spec) { s.Limits.Tasks = -1 },
		"health empty":      func(s *Spec) { s.Health.Cmd = nil },
		"health neg":        func(s *Spec) { s.Health.Retries = -1 },
		"after bogus":       func(s *Spec) { s.After = []string{"x\nExecStart=/bin/evil"} },
		"stop neg":          func(s *Spec) { s.StopTimeout = -1 },
		"mount relative":    func(s *Spec) { s.RequiresMounts = []string{"mnt/x"} },
		"mount empty":       func(s *Spec) { s.RequiresMounts = []string{""} },
		"mount space":       func(s *Spec) { s.RequiresMounts = []string{"/mnt/a b"} },
		"mount tab":         func(s *Spec) { s.RequiresMounts = []string{"/mnt/a\tb"} },
		"mount backslash":   func(s *Spec) { s.RequiresMounts = []string{"/mnt/a\\b"} },
		"mount percent":     func(s *Spec) { s.RequiresMounts = []string{"/mnt/%h"} },
		"mount newline":     func(s *Spec) { s.RequiresMounts = []string{"/mnt/x\nExecStart=/bin/evil"} },
		"mount dotdot":      func(s *Spec) { s.RequiresMounts = []string{"/mnt/../etc"} },
		"mount trailing /":  func(s *Spec) { s.RequiresMounts = []string{"/mnt/x/"} },
	}
	require.NoError(t, goodSpec().Validate(), "control must be valid")
	for name, m := range muts {
		s := goodSpec()
		s.Volumes = append([]Volume(nil), s.Volumes...)
		h := *s.Health
		s.Health = &h
		m(&s)
		err := s.Validate()
		require.Error(t, err, name)
		assert.True(t, errors.Is(err, ErrInvalidSpec), name)
		_, err = RenderUnit(s)
		assert.Error(t, err, name)
		if name != "exec relative" && name != "exec space" {
			_, err = RenderQuadlet(s)
			assert.Error(t, err, name)
		}
	}
}

// TestInvariantsCatchMutatedOutput is the paired mutation proof: every
// invariant in the oracle must fire when its property is stripped from a
// correct rendering, so a renderer regression cannot pass unnoticed.
func TestInvariantsCatchMutatedOutput(t *testing.T) {
	good, _ := RenderUnit(goodSpec())
	require.Empty(t, unitInvariants(goodSpec(), good.Content))
	muts := map[string]struct{ old, new, rule string }{
		"restart dropped":  {"Restart=on-failure\n", "", "restart"},
		"memory dropped":   {"MemoryMax=512M\n", "", "memory"},
		"cpu dropped":      {"CPUQuota=150%\n", "", "cpu"},
		"tasks dropped":    {"TasksMax=256\n", "", "tasks"},
		"capdrop dropped":  {`"--cap-drop=all" `, "", "capdrop"},
		"nnp dropped":      {`"--security-opt=no-new-privileges" `, "", "nonewpriv"},
		"health dropped":   {`"--health-on-failure=kill" `, "", "health"},
		"envfile dropped":  {"EnvironmentFile=-/home/u/.config/job_seeker/env\n", "", "envfile"},
		"delegate dropped": {"Delegate=yes\n", "", "delegate"},
		"install dropped":  {"WantedBy=default.target", "", "install"},
		"env name dropped": {`"--env" "API_TOKEN" `, "", "env-name-API_TOKEN"},
		"env value leaked": {`"--env" "API_TOKEN"`, `"--env" "API_TOKEN=hunter2"`, "env-value-API_TOKEN"},
	}
	for name, m := range muts {
		require.Contains(t, good.Content, m.old, name)
		bad := strings.Replace(good.Content, m.old, m.new, 1)
		assert.Contains(t, unitInvariants(goodSpec(), bad), m.rule, name)
	}
}

func TestNoRestartPolicies(t *testing.T) {
	for _, p := range []RestartPolicy{RestartNo, RestartOnFailure, RestartAlways, RestartOnAbnormal} {
		s := goodSpec()
		s.Restart.Policy = p
		r, err := RenderUnit(s)
		require.NoError(t, err, p)
		assert.Contains(t, r.Content, "Restart="+string(p)+"\n")
	}
}

func TestMinimalSpec(t *testing.T) {
	s := Spec{Name: "x", Executable: "/usr/bin/podman", Image: "img", Restart: Restart{Policy: RestartNo}}
	r, err := RenderUnit(s)
	require.NoError(t, err)
	for _, absent := range []string{"MemoryMax", "CPUQuota", "TasksMax", "EnvironmentFile", "health", "RestartSec", "StartLimit"} {
		assert.NotContains(t, r.Content, absent)
	}
}

func TestWrite(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sub", "systemd", "user")
	r, _ := RenderUnit(goodSpec())
	p, err := Write(dir, r)
	require.NoError(t, err)
	b, err := os.ReadFile(p)
	require.NoError(t, err)
	assert.Equal(t, r.Content, string(b))
	st, _ := os.Stat(p)
	assert.Equal(t, os.FileMode(0o644), st.Mode().Perm())
	// symlink at destination is replaced, target untouched
	victim := filepath.Join(t.TempDir(), "victim")
	require.NoError(t, os.WriteFile(victim, []byte("keep"), 0o600))
	require.NoError(t, os.Remove(p))
	require.NoError(t, os.Symlink(victim, p))
	_, err = Write(dir, r)
	require.NoError(t, err)
	v, _ := os.ReadFile(victim)
	assert.Equal(t, "keep", string(v))
	for _, n := range []string{"", "../x.service", "a/b.service", ".hidden"} {
		_, err = Write(dir, Rendered{FileName: n, Content: "x"})
		assert.Error(t, err, n)
	}
	left, _ := filepath.Glob(filepath.Join(dir, ".supervise-*"))
	assert.Empty(t, left)
}

func TestUserDirs(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/x/cfg")
	u, err := UserUnitDir()
	require.NoError(t, err)
	assert.Equal(t, "/x/cfg/systemd/user", u)
	q, _ := QuadletDir()
	assert.Equal(t, "/x/cfg/containers/systemd", q)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "/h")
	u, _ = UserUnitDir()
	assert.Equal(t, "/h/.config/systemd/user", u)
	t.Setenv("HOME", "rel")
	_, err = UserUnitDir()
	assert.Error(t, err)
}

func TestHealthCmdQuoting(t *testing.T) {
	assert.Equal(t, `'a b' 'it'\''s'`, healthCmd([]string{"a b", "it's"}))
}

func TestRequiresMounts_RenderedInUnitSectionOfBothFormats(t *testing.T) {
	cases := map[string]struct {
		render func(Spec) (Rendered, error)
		next   string // first section after [Unit]
	}{
		"unit":    {RenderUnit, "\n[Service]"},
		"quadlet": {RenderQuadlet, "\n[Container]"},
	}
	for name, c := range cases {
		r, err := c.render(goodSpec())
		require.NoError(t, err, name)
		end := strings.Index(r.Content, c.next)
		require.Greater(t, end, 0, name)
		assert.Contains(t, r.Content[:end],
			"RequiresMountsFor=/srv/js/data\nRequiresMountsFor=/mnt/luks/js\n", name+": must be in [Unit]")
	}
}

func TestRequiresMounts_AbsentWhenUnset(t *testing.T) {
	s := goodSpec()
	s.RequiresMounts = nil
	r, err := RenderUnit(s)
	require.NoError(t, err)
	assert.NotContains(t, r.Content, "RequiresMountsFor")
}
