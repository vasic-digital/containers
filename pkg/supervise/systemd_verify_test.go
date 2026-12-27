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

// These tests run the real host tools against the rendered files. They SKIP
// (never pass) when the tool is absent, with the reason in the output.

func needTool(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		// SKIP-OK: host tool/image absent; reason printed in the skip message
		t.Skipf("%s not installed: cannot verify rendered output", name)
	}
	return p
}

func analyze(t *testing.T, unit string) (string, error) {
	t.Helper()
	cmd := exec.Command(needTool(t, "systemd-analyze"), "--user", "verify", unit)
	cmd.Env = append(os.Environ(), "SYSTEMD_LOG_LEVEL=info")
	out, err := cmd.CombinedOutput()
	// Host units unrelated to ours (e.g. vendor files) may warn; keep only
	// diagnostics that name the unit under test.
	var mine []string
	for _, l := range strings.Split(string(out), "\n") {
		if strings.Contains(l, filepath.Base(unit)) {
			mine = append(mine, l)
		}
	}
	return strings.Join(mine, "\n"), err
}

func realSpec(t *testing.T) Spec {
	s := goodSpec()
	// podman must exist so ExecStart's binary check is genuine.
	s.Executable = needTool(t, "podman")
	// The EnvironmentFile and volume paths need not exist (leading '-' and
	// podman resolves volumes at start).
	return s
}

func TestSystemdAnalyzeVerify_Unit(t *testing.T) {
	r, err := RenderUnit(realSpec(t))
	require.NoError(t, err)
	p, err := Write(t.TempDir(), r)
	require.NoError(t, err)
	out, err := analyze(t, p)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "Unknown key", out)
	assert.NotContains(t, out, "Failed to parse", out)
}

// The verifier must reject a broken unit, otherwise the test above is vacuous.
func TestSystemdAnalyzeVerify_RejectsBrokenUnit(t *testing.T) {
	r, err := RenderUnit(realSpec(t))
	require.NoError(t, err)
	for name, mut := range map[string]func(string) string{
		"bad restart": func(c string) string { return strings.Replace(c, "Restart=on-failure", "Restart=bogus", 1) },
		"missing binary": func(c string) string {
			return strings.ReplaceAll(c, `"`+realSpec(t).Executable+`"`, `"/nonexistent/podman"`)
		},
		"unquoted": func(c string) string { return strings.Replace(c, `ExecStart="`, "ExecStart=\x00", 1) },
	} {
		bad := r
		bad.Content = mut(r.Content)
		require.NotEqual(t, r.Content, bad.Content, name)
		p, err := Write(t.TempDir(), bad)
		require.NoError(t, err)
		out, aerr := analyze(t, p)
		assert.True(t, aerr != nil || strings.Contains(out, "Unknown") || strings.Contains(out, "Failed"), "%s: verifier accepted broken unit: %s", name, out)
	}
}

func TestQuadletGeneratorAndVerify(t *testing.T) {
	gen := "/usr/lib/systemd/user-generators/podman-user-generator"
	if _, err := os.Stat(gen); err != nil {
		// SKIP-OK: host tool/image absent; reason printed in the skip message
		t.Skipf("%s missing: cannot expand quadlet", gen)
	}
	needTool(t, "systemd-analyze")
	r, err := RenderQuadlet(realSpec(t))
	require.NoError(t, err)
	src, out := t.TempDir(), t.TempDir()
	_, err = Write(src, r)
	require.NoError(t, err)
	cmd := exec.Command(gen, out, out, out)
	cmd.Env = append(os.Environ(), "QUADLET_UNIT_DIRS="+src)
	b, err := cmd.CombinedOutput()
	require.NoError(t, err, string(b))
	svc := filepath.Join(out, "jobseeker-api.service")
	body, err := os.ReadFile(svc)
	require.NoError(t, err, string(b))
	for _, want := range []string{"--cap-drop all", "no-new-privileges", "--env DATABASE_URL", "--health-on-failure kill", "\nDelegate=yes\n", "Restart=on-failure", "MemoryMax=512M"} {
		assert.Contains(t, string(body), want)
	}
	assert.NotContains(t, string(body), "API_TOKEN=")
	aout, err := analyze(t, svc)
	assert.NoError(t, err, aout)
}

// Broken quadlet input must make the generator complain, proving the check
// above can fail.
func TestQuadletGeneratorRejectsBroken(t *testing.T) {
	gen := "/usr/lib/systemd/user-generators/podman-user-generator"
	if _, err := os.Stat(gen); err != nil {
		// SKIP-OK: host tool/image absent; reason printed in the skip message
		t.Skipf("%s missing", gen)
	}
	r, _ := RenderQuadlet(realSpec(t))
	r.Content = strings.Replace(r.Content, "Image=localhost/job_seeker:full\n", "", 1)
	src, out := t.TempDir(), t.TempDir()
	_, _ = Write(src, r)
	cmd := exec.Command(gen, out, out, out)
	cmd.Env = append(os.Environ(), "QUADLET_UNIT_DIRS="+src)
	b, _ := cmd.CombinedOutput()
	_, statErr := os.Stat(filepath.Join(out, "jobseeker-api.service"))
	assert.True(t, statErr != nil || strings.Contains(string(b), "image"), "generator accepted quadlet without Image: %s", b)
}

// Live probe: podman must read the rendered health command as CMD-SHELL with
// the words intact (JSON array form is not parsed by podman 5.x). Uses only
// `podman create` against an image already present; skips otherwise.
func TestPodmanParsesHealthCmd(t *testing.T) {
	pm := needTool(t, "podman")
	const img = "localhost/job_seeker:full"
	if exec.Command(pm, "image", "exists", img).Run() != nil {
		// SKIP-OK: host tool/image absent; reason printed in the skip message
		t.Skipf("image %s not present", img)
	}
	name := "supervise-probe-" + filepath.Base(t.TempDir())
	cmd := healthCmd([]string{"curl", "-f", "http://x/a b"})
	require.NoError(t, exec.Command(pm, "create", "--name", name, "--health-cmd", cmd, img).Run())
	defer exec.Command(pm, "rm", "-f", name).Run()
	out, err := exec.Command(pm, "inspect", name, "--format", "{{json .Config.Healthcheck.Test}}").Output()
	require.NoError(t, err)
	assert.Equal(t, `["CMD-SHELL","'curl' '-f' 'http://x/a b'"]`, strings.TrimSpace(string(out)))
}

// Quadlet's Exec= splitter must hand systemd the escapes unchanged: %% and $$
// stay doubled in the generated ExecStart (systemd then yields a literal % and
// $ at run time), and a word with spaces stays one word (quadlet writes the space as \x20).
func TestQuadletExecEscapesSurviveGenerator(t *testing.T) {
	gen := "/usr/lib/systemd/user-generators/podman-user-generator"
	if _, err := os.Stat(gen); err != nil {
		// SKIP-OK: host tool absent; reason printed in the skip message
		t.Skipf("%s missing", gen)
	}
	needTool(t, "systemd-analyze")
	s := realSpec(t)
	s.Command = []string{`a%b`, `$HOME`, `100%`, `two words`, `q"uote`, `back\slash`}
	r, err := RenderQuadlet(s)
	require.NoError(t, err)
	src, out := t.TempDir(), t.TempDir()
	_, err = Write(src, r)
	require.NoError(t, err)
	cmd := exec.Command(gen, out, out, out)
	cmd.Env = append(os.Environ(), "QUADLET_UNIT_DIRS="+src)
	b, err := cmd.CombinedOutput()
	require.NoError(t, err, string(b))
	svc := filepath.Join(out, "jobseeker-api.service")
	body, err := os.ReadFile(svc)
	require.NoError(t, err)
	var exe string
	for _, l := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(l, "ExecStart=") {
			exe = l
		}
	}
	assert.Contains(t, exe, `a%%b $$HOME 100%% "two\x20words" "q\"uote" "back\\slash"`)
	aout, err := analyze(t, svc)
	assert.NoError(t, err, aout)
	// mutation: an unescaped % must be flagged by the same oracle
	assert.NotContains(t, exe, " a%b ")
}
