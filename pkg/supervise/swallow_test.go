package supervise

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// longPath returns a clean absolute path of exactly n bytes.
func longPath(n int) string {
	p := strings.Repeat("/a", n/2)
	if n%2 == 1 {
		p += "b"
	}
	return p
}

// A line ending in a backslash is joined with the next one, so the directive
// after it disappears without an error.
func TestValidate_RefusesLineContinuation(t *testing.T) {
	for name, m := range map[string]func(*Spec){
		"description":             func(s *Spec) { s.Description = `x\` },
		"description, then space": func(s *Spec) { s.Description = "x\\ \t" },
		"env file end":            func(s *Spec) { s.EnvFile = `/etc/env\` },
		"env file middle":         func(s *Spec) { s.EnvFile = `/etc/e\nv` },
	} {
		s := goodSpec()
		m(&s)
		_, err := RenderUnit(s)
		assert.ErrorIs(t, err, ErrInvalidSpec, "unit: "+name)
		_, err = RenderQuadlet(s)
		assert.ErrorIs(t, err, ErrInvalidSpec, "quadlet: "+name)
		c := goodCommandSpec()
		c.Description, c.EnvFile = s.Description, s.EnvFile
		_, err = RenderCommandUnit(c)
		assert.ErrorIs(t, err, ErrInvalidSpec, "command: "+name)
	}
	s := goodSpec()
	s.Volumes = []Volume{{Source: "/s", Target: `/t\`}}
	assert.ErrorIs(t, s.Validate(), ErrInvalidSpec, "volume target")

	s = goodSpec()
	s.Description = `a\b` // not at the end: harmless, stays allowed
	assert.NoError(t, s.Validate())
}

func TestMountPaths_RefuseWhatSystemdIgnores(t *testing.T) {
	for field, put := range map[string]func(*Spec, string){
		"requires":  func(s *Spec, p string) { s.RequiresMounts = []string{p} },
		"condition": func(s *Spec, p string) { s.ConditionMountPoints = []string{p} },
	} {
		for name, p := range map[string]string{
			"component 256":                "/m/" + strings.Repeat("a", 256),
			"component 256 bytes of UTF-8": "/" + strings.Repeat("ж", 128),
			"length 4096":                  longPath(4096),
			"0x01":                         "/m\x01",
			"vertical tab":                 "/m\vx",
			"0x1f":                         "/m\x1fx",
			"delete":                       "/m\x7f",
			"invalid UTF-8":                "/m\xff",
			"truncated UTF-8":              "/m\xd0",
		} {
			s := goodSpec()
			put(&s, p)
			assert.ErrorIs(t, s.Validate(), ErrInvalidSpec, "%s %s", field, name)
		}
		for _, p := range []string{"/m/" + strings.Repeat("a", 255), longPath(4095), "/mnt/ж"} {
			s := goodSpec()
			put(&s, p)
			assert.NoError(t, s.Validate(), "%s %.20q", field, p)
		}
	}
}

// The limits are systemd's own: it accepts the longest allowed paths silently
// and reports the next longer ones.
func TestMountPathLimitsMatchSystemd(t *testing.T) {
	s := goodCommandSpec()
	s.After, s.RequiresMounts, s.ConditionMountPoints = nil, nil, []string{"/PLACEHOLDER"}
	r, err := RenderCommandUnit(s)
	require.NoError(t, err)
	verify := func(p string) string {
		c := strings.Replace(r.Content, "/PLACEHOLDER", p, 1)
		require.Contains(t, c, p)
		f, werr := Write(t.TempDir(), Rendered{FileName: r.FileName, Content: c})
		require.NoError(t, werr)
		out, _ := analyze(t, f)
		return out
	}
	assert.Empty(t, verify("/"+strings.Repeat("a", maxComponent)))
	assert.Empty(t, verify(longPath(maxPath)))
	assert.NotEmpty(t, verify("/"+strings.Repeat("a", maxComponent+1)))
	assert.NotEmpty(t, verify(longPath(maxPath+1)))
}
