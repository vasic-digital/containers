package imagebuild

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeExec is a unit-test double for argv and error mapping only; the real-runtime behaviour is proved by
// imagebuild_real_test.go.
type fakeExec struct {
	calls  [][]string
	code   int
	stdout string
	stderr string
	err    error
	effect func(args []string)
}

func (f *fakeExec) ExecuteWithStderr(_ context.Context, name string, args ...string) ([]byte, []byte, int, error) {
	f.calls = append(f.calls, append([]string{name}, args...))
	if f.effect != nil {
		f.effect(args)
	}
	return []byte(f.stdout), []byte(f.stderr), f.code, f.err
}

func ctxDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := os.WriteFile(filepath.Join(d, "Containerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestNewRefusesUnknownRuntime(t *testing.T) {
	if _, err := New("kubernetes", nil); !errors.Is(err, ErrUnsupportedRuntime) {
		t.Fatalf("got %v", err)
	}
}

func TestBuildArgvReproducible(t *testing.T) {
	b, _ := New("podman", &fakeExec{})
	d, epoch := ctxDir(t), int64(1700000000)
	args, err := b.BuildArgv(Spec{ContextDir: d, Containerfile: "Containerfile", Tag: "localhost/a:1", Platform: "linux/arm64",
		SourceDateEpoch: &epoch, Labels: map[string]string{"b": "2", "a": "1"}, BuildArgs: map[string]string{"V": "x"}})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(args, " ")
	want := "build --file " + filepath.Join(d, "Containerfile") + " --tag localhost/a:1 --platform linux/arm64 --pull=never" +
		" --no-cache --layers=false --identity-label=false --source-date-epoch 1700000000 --rewrite-timestamp" +
		" --build-arg V=x --label a=1 --label b=2 " + d
	if got != want {
		t.Fatalf("argv\n got  %s\n want %s", got, want)
	}
}

func TestBuildArgvPull(t *testing.T) {
	d := ctxDir(t)
	for _, c := range []struct {
		rt      string
		missing bool
		want    string
	}{{"podman", false, "--pull=never"}, {"podman", true, "--pull=missing"}, {"docker", true, "build --file"}} {
		b, _ := New(c.rt, &fakeExec{})
		args, err := b.BuildArgv(Spec{ContextDir: d, Containerfile: "Containerfile", Tag: "a:1", PullMissing: c.missing})
		if err != nil || !strings.Contains(strings.Join(args, " "), c.want) {
			t.Fatalf("%s missing=%v: %v %v", c.rt, c.missing, args, err)
		}
		if strings.Contains(strings.Join(args, " "), "--source-date-epoch") {
			t.Fatal("epoch flag without a reproducible request")
		}
	}
}

func TestBuildRefusals(t *testing.T) {
	d, epoch, neg := ctxDir(t), int64(1), int64(-1)
	// a context nested in d, so that "../Containerfile" and the absolute path name files that really exist
	inner := filepath.Join(d, "inner")
	if err := os.Mkdir(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	ok := Spec{ContextDir: d, Containerfile: "Containerfile", Tag: "a:1"}
	if err := os.Symlink("Containerfile", filepath.Join(d, "link")); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		rt   string
		edit func(*Spec)
		want error
	}{
		"no context":          {"podman", func(s *Spec) { s.ContextDir = "" }, ErrInvalidSpec},
		"context is a file":   {"podman", func(s *Spec) { s.ContextDir = filepath.Join(d, "Containerfile") }, ErrInvalidSpec},
		"recipe escapes":      {"podman", func(s *Spec) { s.ContextDir, s.Containerfile = inner, "../Containerfile" }, ErrInvalidSpec},
		"recipe absolute":     {"podman", func(s *Spec) { s.Containerfile = "/etc/passwd" }, ErrInvalidSpec},
		"recipe missing":      {"podman", func(s *Spec) { s.Containerfile = "nope" }, ErrInvalidSpec},
		"tag is a flag":       {"podman", func(s *Spec) { s.Tag = "--privileged" }, ErrInvalidSpec},
		"bad platform":        {"podman", func(s *Spec) { s.Platform = "arm64;x" }, ErrInvalidSpec},
		"bad label key":       {"podman", func(s *Spec) { s.Labels = map[string]string{"-x": "1"} }, ErrInvalidSpec},
		"docker reproducible": {"docker", func(s *Spec) { s.SourceDateEpoch = &epoch }, ErrReproducibleUnsupported},
		"negative epoch":      {"podman", func(s *Spec) { s.SourceDateEpoch = &neg }, ErrInvalidSpec},
		// docker has no "do not pull" build flag (--pull=false is its default and still fetches a missing base)
		"docker never pull":   {"docker", func(*Spec) {}, ErrPullPolicyUnsupported},
		"recipe is a symlink": {"podman", func(s *Spec) { s.Containerfile = "link" }, ErrInvalidSpec},
	} {
		f := &fakeExec{}
		b, _ := New(c.rt, f)
		s := ok
		c.edit(&s)
		if _, err := b.Build(context.Background(), s); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v want %v", name, err, c.want)
		}
		if len(f.calls) != 0 {
			t.Errorf("%s: executed %v", name, f.calls)
		}
	}
}

func TestBuildResults(t *testing.T) {
	d := ctxDir(t)
	s := Spec{ContextDir: d, Containerfile: "Containerfile", Tag: "a:1"}
	writeID := func(args []string) {
		for i, a := range args {
			if a == "--iidfile" {
				_ = os.WriteFile(args[i+1], []byte("sha256:abc\n"), 0o600)
			}
		}
	}
	f := &fakeExec{effect: writeID}
	b, _ := New("podman", f)
	if id, err := b.Build(context.Background(), s); err != nil || id != "sha256:abc" {
		t.Fatalf("%q %v", id, err)
	}
	if got := f.calls[0]; got[0] != "podman" || got[len(got)-1] != d {
		t.Fatalf("context must stay the last argument: %v", got)
	}
	for name, fe := range map[string]*fakeExec{
		"non-zero exit": {code: 125, stderr: "boom", effect: writeID},
		"cannot run":    {err: errors.New("no binary"), effect: writeID},
		"no id file":    {},
	} {
		b, _ := New("podman", fe)
		if _, err := b.Build(context.Background(), s); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	b, _ = New("podman", &fakeExec{effect: writeID})
	if _, err := b.Build(cancelled, s); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled build reported %v", err)
	}
}

func TestSave(t *testing.T) {
	d := t.TempDir()
	dest := filepath.Join(d, "img.tar")
	write := func([]string) { _ = os.WriteFile(dest, []byte("x"), 0o600) }
	f := &fakeExec{effect: write}
	b, _ := New("podman", f)
	if err := b.Save(context.Background(), "a:1", FormatOCIArchive, dest); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.calls[0], " "); got != "podman save --format oci-archive --output "+dest+" a:1" {
		t.Fatal(got)
	}
	if err := b.Save(context.Background(), "a:1", FormatOCIArchive, dest); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("existing destination accepted: %v", err)
	}
	docker, _ := New("docker", &fakeExec{})
	if err := docker.Save(context.Background(), "a:1", FormatOCIArchive, filepath.Join(d, "o")); !errors.Is(err, ErrUnsupportedRuntime) {
		t.Fatalf("docker oci-archive: %v", err)
	}
	if err := b.Save(context.Background(), "a:1", "zip", filepath.Join(d, "z")); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("format: %v", err)
	}
	empty, _ := New("podman", &fakeExec{})
	if err := empty.Save(context.Background(), "a:1", FormatDockerArchive, filepath.Join(d, "e")); err == nil {
		t.Fatal("a save that wrote nothing must fail")
	}
	partial := filepath.Join(d, "p")
	bad, _ := New("podman", &fakeExec{code: 1, effect: func([]string) { _ = os.WriteFile(partial, []byte("x"), 0o600) }})
	if err := bad.Save(context.Background(), "a:1", FormatDockerArchive, partial); err == nil {
		t.Fatal("expected error")
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Fatal("partial archive left behind")
	}
}

func TestRemove(t *testing.T) {
	f := &fakeExec{}
	b, _ := New("podman", f)
	if err := b.Remove(context.Background(), "a:1"); err != nil || strings.Join(f.calls[0], " ") != "podman rmi a:1" {
		t.Fatalf("%v %v", f.calls, err)
	}
	if err := b.Remove(context.Background(), "-f"); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("%v", err)
	}
}

func TestBuildRefusesRecipeBehindALinkedDirectory(t *testing.T) {
	d, outside := ctxDir(t), ctxDir(t)
	if err := os.Symlink(outside, filepath.Join(d, "sub")); err != nil {
		t.Fatal(err)
	}
	b, _ := New("podman", &fakeExec{})
	if _, err := b.BuildArgv(Spec{ContextDir: d, Containerfile: "sub/Containerfile", Tag: "a:1"}); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("a recipe outside the context was accepted: %v", err)
	}
}

func TestBuildArgvAnnotationsAndOmitHistory(t *testing.T) {
	b, _ := New("podman", &fakeExec{})
	d := ctxDir(t)
	base := Spec{ContextDir: d, Containerfile: "Containerfile", Tag: "a:1"}
	plain, err := b.BuildArgv(base)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(plain, " "); strings.Contains(got, "--omit-history") || strings.Contains(got, "--annotation") {
		t.Fatalf("flags without a request: %s", got)
	}
	s := base
	s.OmitHistory = true
	s.Annotations = map[string]string{"org.example.b": "2", "org.example.a": "x=y z"}
	args, err := b.BuildArgv(s)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(args, "|")
	want := "|--omit-history|--annotation|org.example.a=x=y z|--annotation|org.example.b=2|" + d
	if !strings.HasSuffix(got, want) {
		t.Fatalf("argv\n got  %s\n want suffix %s", got, want)
	}
}

func TestBuildArgvAnnotationsAndOmitHistoryRefusals(t *testing.T) {
	d := ctxDir(t)
	base := Spec{ContextDir: d, Containerfile: "Containerfile", Tag: "a:1", PullMissing: true}
	omit, ann, badKey := base, base, base
	omit.OmitHistory = true
	ann.Annotations = map[string]string{"k": "v"}
	badKey.Annotations = map[string]string{"-k": "v"}
	podman, _ := New("podman", &fakeExec{})
	docker, _ := New("docker", &fakeExec{})
	if _, err := docker.BuildArgv(base); err != nil {
		t.Fatalf("control: %v", err)
	}
	for _, c := range []struct {
		name string
		b    *Builder
		s    Spec
		want error
	}{
		{"docker omit history", docker, omit, ErrUnsupportedRuntime},
		{"docker annotations", docker, ann, ErrUnsupportedRuntime},
		{"bad annotation key", podman, badKey, ErrInvalidSpec},
	} {
		if args, err := c.b.BuildArgv(c.s); !errors.Is(err, c.want) {
			t.Fatalf("%s: args=%v err=%v", c.name, args, err)
		}
	}
}
