package imagebuild

import (
	"bytes"
	"context"
	"digital.vasic.containers/pkg/runtime"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeIDEffect(args []string) {
	for i, a := range args {
		if a == "--iidfile" {
			_ = os.WriteFile(args[i+1], []byte("sha256:abc\n"), 0o600)
		}
	}
}

func TestBuildLoggedCapturesOutputOnSuccess(t *testing.T) {
	s := Spec{ContextDir: ctxDir(t), Containerfile: "Containerfile", Tag: "a:1"}
	b, _ := New("podman", &fakeExec{stdout: "STEP 1/1: FROM scratch\n", stderr: "warn: x\n", effect: writeIDEffect})
	var log bytes.Buffer
	id, err := b.BuildLogged(context.Background(), s, &log)
	if err != nil || id != "sha256:abc" {
		t.Fatalf("%q %v", id, err)
	}
	if !strings.Contains(log.String(), "STEP 1/1: FROM scratch") || !strings.Contains(log.String(), "warn: x") {
		t.Fatalf("build output not captured: %q", log.String())
	}
}

func TestBuildLoggedCapturesOutputOnFailure(t *testing.T) {
	s := Spec{ContextDir: ctxDir(t), Containerfile: "Containerfile", Tag: "a:1"}
	b, _ := New("podman", &fakeExec{code: 125, stdout: "STEP 2/3: RUN false\n", stderr: "boom\n", effect: writeIDEffect})
	var log bytes.Buffer
	id, err := b.BuildLogged(context.Background(), s, &log)
	if err == nil || id != "" {
		t.Fatalf("expected failure, got %q %v", id, err)
	}
	if !strings.Contains(log.String(), "RUN false") || !strings.Contains(log.String(), "boom") {
		t.Fatalf("failed-build output not captured: %q", log.String())
	}
}

func TestBuildLoggedNilWriterBehavesLikeBuild(t *testing.T) {
	s := Spec{ContextDir: ctxDir(t), Containerfile: "Containerfile", Tag: "a:1"}
	b, _ := New("podman", &fakeExec{stdout: "x", effect: writeIDEffect})
	if id, err := b.BuildLogged(context.Background(), s, nil); err != nil || id != "sha256:abc" {
		t.Fatalf("%q %v", id, err)
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

// Evidence that could not be recorded must not be reported as recorded.
func TestBuildLoggedReportsLogWriteFailure(t *testing.T) {
	s := Spec{ContextDir: ctxDir(t), Containerfile: "Containerfile", Tag: "a:1"}
	b, _ := New("podman", &fakeExec{stdout: "x", effect: writeIDEffect})
	if _, err := b.BuildLogged(context.Background(), s, failWriter{}); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("log write failure swallowed: %v", err)
	}
}

// Build keeps its signature and does not need a log.
func TestBuildStillReturnsIDOnly(t *testing.T) {
	s := Spec{ContextDir: ctxDir(t), Containerfile: "Containerfile", Tag: "a:1"}
	b, _ := New("podman", &fakeExec{stdout: "x", effect: writeIDEffect})
	var f func(context.Context, Spec) (string, error) = b.Build
	if id, err := f(context.Background(), s); err != nil || id != "sha256:abc" {
		t.Fatalf("%q %v", id, err)
	}
}

// TestRealBuildLoggedCapturesLog runs a real runtime build (FROM scratch, no pull) and a real failing build and
// requires the captured log to hold what the runtime printed. The success arm needs the runtime only.
func TestRealBuildLoggedCapturesLog(t *testing.T) {
	if os.Getenv("IMAGEBUILD_REAL_LOG") == "" {
		t.Skip("SKIP-OK: set IMAGEBUILD_REAL_LOG=1 to build FROM scratch on the real runtime")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	rt, err := runtime.AutoDetect(ctx)
	if err != nil {
		t.Fatalf("no runtime: %v", err)
	}
	b, err := New(rt.Name(), nil)
	if err != nil {
		t.Skipf("SKIP-OK: %v", err)
	}
	build := func(recipe, tag string) (string, string, error) {
		d := t.TempDir()
		if err := os.WriteFile(filepath.Join(d, "Containerfile"), []byte(recipe), 0o600); err != nil {
			t.Fatal(err)
		}
		var log bytes.Buffer
		id, err := b.BuildLogged(ctx, Spec{ContextDir: d, Containerfile: "Containerfile", Tag: tag, PullMissing: true}, &log)
		return id, log.String(), err
	}
	id, log, err := build("FROM scratch\nLABEL imagebuild.test=log\n", "localhost/imagebuild-logtest:ok")
	if err != nil || id == "" {
		t.Fatalf("real build: %q %v\n%s", id, err, log)
	}
	t.Cleanup(func() { _ = b.Remove(context.Background(), "localhost/imagebuild-logtest:ok") })
	if !strings.Contains(log, "FROM scratch") && !strings.Contains(log, "STEP") {
		t.Fatalf("no build steps in captured log: %q", log)
	}
	_, log, err = build("FROM scratch\nBOGUSINSTRUCTION nope\n", "localhost/imagebuild-logtest:bad")
	if err == nil {
		t.Fatal("a bogus Containerfile must fail")
	}
	if !strings.Contains(strings.ToUpper(log), "BOGUSINSTRUCTION") {
		t.Fatalf("failure log does not name the bad instruction: %q", log)
	}
}
