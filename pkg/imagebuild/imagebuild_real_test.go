package imagebuild

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"digital.vasic.containers/pkg/runtime"
)

// TestRealReproducibleBuild builds the same RUN-less recipe twice on the real runtime, two seconds apart, and
// requires the same image ID. It needs a base image already present locally and named in
// IMAGEBUILD_REAL_BASE (nothing is pulled).
func TestRealReproducibleBuild(t *testing.T) {
	base := os.Getenv("IMAGEBUILD_REAL_BASE")
	if base == "" {
		t.Skip("SKIP-OK: set IMAGEBUILD_REAL_BASE to a locally present image to run against a real runtime")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	rt, err := runtime.AutoDetect(ctx)
	if err != nil {
		t.Fatalf("no runtime: %v", err)
	}
	b, err := New(rt.Name(), nil)
	if err != nil {
		t.Skipf("SKIP-OK: %v", err)
	}
	epoch := int64(1700000000)
	var ids []string
	var sums, rawSums [][32]byte
	for i := 0; i < 2; i++ {
		d := t.TempDir()
		if err := os.WriteFile(filepath.Join(d, "payload"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		recipe := "FROM " + base + "\nCOPY --chmod=0644 payload /payload\nUSER 10001:10001\n"
		if err := os.WriteFile(filepath.Join(d, "Containerfile"), []byte(recipe), 0o600); err != nil {
			t.Fatal(err)
		}
		// one tag for both runs: the OCI archive records the reference name in index.json
		tag := "localhost/imagebuild-selftest:repro"
		id, err := b.Build(ctx, Spec{ContextDir: d, Containerfile: "Containerfile", Tag: tag, SourceDateEpoch: &epoch})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = b.Remove(context.Background(), tag) }) // best effort when a step below fails
		out := filepath.Join(d, "img.tar")
		if err := b.Save(ctx, tag, FormatOCIArchive, out); err != nil {
			t.Fatal(err)
		}
		unnormalised, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		rawSums = append(rawSums, sha256.Sum256(unnormalised))
		if err := NormalizeArchive(out, epoch); err != nil {
			t.Fatal(err)
		}
		// remove the image so that the second run cannot reuse anything from the first
		if err := b.Remove(ctx, tag); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		ids, sums = append(ids, id), append(sums, sha256.Sum256(raw))
		time.Sleep(2 * time.Second)
	}
	t.Logf("image ids: %v", ids)
	t.Logf("raw archive equal: %v; normalised archive equal: %v (%x / %x)", rawSums[0] == rawSums[1], sums[0] == sums[1], sums[0], sums[1])
	if sums[0] != sums[1] {
		t.Fatal("normalised archives differ between two builds")
	}
	if ids[0] != ids[1] {
		t.Fatalf("image ID differs between two builds: %v", ids)
	}
}

// TestRealBaseNameIndependence builds ONE recipe, naming the base by its image ID, before and after the local
// store gets one more name for that image. podman records one of the store's names for the base in the history
// comment and in the base.name annotation, so an unpinned image changes with the store; with the history omitted
// and the annotation pinned it must not. The temporary tags are created and removed by this test; no existing
// name is touched. If the unpinned control shows no difference the test is skipped: it could not have failed.
func TestRealBaseNameIndependence(t *testing.T) {
	base := os.Getenv("IMAGEBUILD_REAL_BASE")
	if base == "" {
		t.Skip("SKIP-OK: set IMAGEBUILD_REAL_BASE to a locally present image to run against a real runtime")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	rt, err := runtime.AutoDetect(ctx)
	if err != nil {
		t.Fatalf("no runtime: %v", err)
	}
	if rt.Name() != "podman" {
		t.Skipf("SKIP-OK: podman only, got %s", rt.Name())
	}
	b, err := New(rt.Name(), nil)
	if err != nil {
		t.Fatal(err)
	}
	cli := func(args ...string) string {
		stdout, stderr, code, err := (localExecutor{}).ExecuteWithStderr(ctx, rt.Name(), args...)
		if err != nil || code != 0 {
			t.Fatalf("%v: code=%d err=%v %s", args, code, err, stderr)
		}
		return strings.TrimSpace(string(stdout))
	}
	baseID := cli("image", "inspect", "--format", "{{.Id}}", base)
	epoch := int64(1700000000)
	build := func(pinned bool) string {
		d := t.TempDir()
		if err := os.WriteFile(filepath.Join(d, "payload"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		recipe := "FROM " + baseID + "\nCOPY --chmod=0644 payload /payload\n"
		if err := os.WriteFile(filepath.Join(d, "Containerfile"), []byte(recipe), 0o600); err != nil {
			t.Fatal(err)
		}
		tag := "localhost/imagebuild-selftest:basename"
		s := Spec{ContextDir: d, Containerfile: "Containerfile", Tag: tag, SourceDateEpoch: &epoch}
		if pinned {
			s.OmitHistory = true
			s.Annotations = map[string]string{"org.opencontainers.image.base.name": "example.invalid/base:pinned"}
		}
		id, err := b.Build(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		if err := b.Remove(ctx, tag); err != nil {
			t.Fatal(err)
		}
		return id
	}
	plainBefore, pinnedBefore := build(false), build(true)
	var plainAfter, pinnedAfter []string
	for _, name := range []string{"localhost/imagebuild-selftest:base-a", "localhost/imagebuild-selftest:base-b"} {
		cli("tag", baseID, name)
		t.Cleanup(func() { _ = b.Remove(context.Background(), name) })
		plainAfter, pinnedAfter = append(plainAfter, build(false)), append(pinnedAfter, build(true))
	}
	t.Logf("unpinned: %s then %v", plainBefore, plainAfter)
	t.Logf("pinned:   %s then %v", pinnedBefore, pinnedAfter)
	for _, id := range pinnedAfter {
		if id != pinnedBefore {
			t.Fatalf("image ID depends on the names the store holds for the base: %s vs %s", pinnedBefore, id)
		}
	}
	for _, id := range plainAfter {
		if id != plainBefore {
			return // the control changed with the store, so the pinned equality above is evidence
		}
	}
	t.Skip("SKIP-OK: this runtime and base showed no name dependence without the settings, so nothing was proved")
}
