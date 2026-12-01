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
// store gets more names for that image, and compares MANIFEST digests (an image ID covers only the config; the
// annotations live in the manifest). Three variants: unpinned, history omitted only, and history omitted with the
// base.name annotation pinned. The last must not change with the store. A control that shows no difference skips
// the test, because the matching assertion could not have failed. The temporary names are added and removed with
// tag and untag. A base without a name of its own is refused: removing the builds could then remove the base.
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
	if cli("image", "inspect", "--format", "{{len .RepoTags}}", baseID) == "0" {
		t.Skip("SKIP-OK: the base has no tag of its own; this test will not risk removing it")
	}
	epoch := int64(1700000000)
	const (
		unpinned = iota
		omitOnly
		pinned
	)
	build := func(variant int) string {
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
		s.OmitHistory = variant != unpinned
		if variant == pinned {
			s.Annotations = map[string]string{"org.opencontainers.image.base.name": "example.invalid/base:pinned"}
		}
		if _, err := b.Build(ctx, s); err != nil {
			t.Fatal(err)
		}
		digest := cli("image", "inspect", "--format", "{{.Digest}}", tag)
		if variant == pinned {
			got := cli("image", "inspect", "--format", `{{index .Annotations "org.opencontainers.image.base.name"}}`, tag)
			if got != "example.invalid/base:pinned" {
				t.Fatalf("the pinned annotation did not replace the runtime's value: %q", got)
			}
		}
		if err := b.Remove(ctx, tag); err != nil {
			t.Fatal(err)
		}
		return digest
	}
	var seen [3][]string
	buildAll := func() {
		for v := unpinned; v <= pinned; v++ {
			seen[v] = append(seen[v], build(v))
		}
	}
	buildAll()
	for _, name := range []string{"localhost/imagebuild-selftest:base-a", "localhost/imagebuild-selftest:base-b"} {
		cli("tag", baseID, name)
		t.Cleanup(func() { // untag removes the name only, never the image
			_, _, _, _ = (localExecutor{}).ExecuteWithStderr(context.Background(), rt.Name(), "untag", baseID, name)
		})
		buildAll()
	}
	changed := func(v int) bool { return seen[v][1] != seen[v][0] || seen[v][2] != seen[v][0] }
	t.Logf("manifest digests unpinned:     %v", seen[unpinned])
	t.Logf("manifest digests omit history: %v", seen[omitOnly])
	t.Logf("manifest digests pinned:       %v", seen[pinned])
	if changed(pinned) {
		t.Fatalf("manifest depends on the names the store holds for the base: %v", seen[pinned])
	}
	if !changed(unpinned) || !changed(omitOnly) {
		t.Skipf("SKIP-OK: a control showed no name dependence (unpinned changed=%v, omit-history-only changed=%v), "+
			"so not every part of the settings was proved necessary here", changed(unpinned), changed(omitOnly))
	}
}
