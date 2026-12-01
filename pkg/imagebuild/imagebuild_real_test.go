package imagebuild

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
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
