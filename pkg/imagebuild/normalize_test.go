package imagebuild

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type tarEntry struct {
	name, body, link string
	typ              byte
	when             int64
	uid              int
}

func writeTar(t *testing.T, path string, es []tarEntry) {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, e := range es {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Linkname: e.link, Mode: 0o644, Uid: e.uid, Uname: "someone",
			ModTime: time.Unix(e.when, 0), Size: int64(len(e.body))}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestNormalizeMakesEqualContentEqualBytes(t *testing.T) {
	d := t.TempDir()
	a, b := filepath.Join(d, "a.tar"), filepath.Join(d, "b.tar")
	long := string(bytes.Repeat([]byte("n"), 150))
	writeTar(t, a, []tarEntry{{name: "blobs/", typ: tar.TypeDir, when: 100}, {name: "blobs/x", body: "XX", typ: tar.TypeReg, when: 100, uid: 7},
		{name: "index.json", body: "{}", typ: tar.TypeReg, when: 101}, {name: long, body: "L", typ: tar.TypeReg, when: 1},
		{name: "l", link: "blobs/x", typ: tar.TypeSymlink, when: 3}})
	writeTar(t, b, []tarEntry{{name: "l", link: "blobs/x", typ: tar.TypeSymlink, when: 9}, {name: long, body: "L", typ: tar.TypeReg, when: 900},
		{name: "index.json", body: "{}", typ: tar.TypeReg, when: 555}, {name: "blobs/x", body: "XX", typ: tar.TypeReg, when: 556},
		{name: "blobs/", typ: tar.TypeDir, when: 557}})
	for _, p := range []string{a, b} {
		if err := NormalizeArchive(p, 1700000000); err != nil {
			t.Fatal(err)
		}
	}
	ra, _ := os.ReadFile(a)
	rb, _ := os.ReadFile(b)
	if !bytes.Equal(ra, rb) {
		t.Fatal("equal content gave different bytes")
	}
	tr := tar.NewReader(bytes.NewReader(ra))
	got := map[string]string{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.ModTime.Unix() != 1700000000 || h.Uid != 0 || h.Uname != "" {
			t.Fatalf("header not normalised: %+v", h)
		}
		body, _ := io.ReadAll(tr)
		got[h.Name] = string(body) + h.Linkname
	}
	if got["blobs/x"] != "XX" || got["index.json"] != "{}" || got[long] != "L" || got["l"] != "blobs/x" || len(got) != 5 {
		t.Fatalf("content changed: %v", got)
	}
}

func TestNormalizeKeepsDifferentContentDifferent(t *testing.T) {
	d := t.TempDir()
	a, b := filepath.Join(d, "a.tar"), filepath.Join(d, "b.tar")
	writeTar(t, a, []tarEntry{{name: "f", body: "1", typ: tar.TypeReg}})
	writeTar(t, b, []tarEntry{{name: "f", body: "2", typ: tar.TypeReg}})
	_ = NormalizeArchive(a, 1)
	_ = NormalizeArchive(b, 1)
	ra, _ := os.ReadFile(a)
	rb, _ := os.ReadFile(b)
	if bytes.Equal(ra, rb) {
		t.Fatal("different content collapsed")
	}
}

func TestNormalizeRefusals(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "x.tar")
	for name, es := range map[string][]tarEntry{
		"duplicate": {{name: "f", body: "1", typ: tar.TypeReg}, {name: "f", body: "2", typ: tar.TypeReg}},
		"fifo":      {{name: "p", typ: tar.TypeFifo}},
		"empty":     {},
	} {
		writeTar(t, p, es)
		before, _ := os.ReadFile(p)
		if err := NormalizeArchive(p, 1); err == nil {
			t.Errorf("%s accepted", name)
		}
		after, _ := os.ReadFile(p)
		if !bytes.Equal(before, after) {
			t.Errorf("%s: original modified on failure", name)
		}
	}
	if err := os.WriteFile(p, []byte("not a tar archive, long enough to be parsed as a header "+string(make([]byte, 600))), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := NormalizeArchive(p, 1); err == nil {
		t.Error("garbage accepted")
	}
	if err := NormalizeArchive(filepath.Join(d, "missing"), 1); err == nil {
		t.Error("missing file accepted")
	}
	if err := NormalizeArchive(p, -1); !errors.Is(err, ErrInvalidSpec) {
		t.Errorf("negative epoch: %v", err)
	}
	if m, _ := filepath.Glob(filepath.Join(d, ".normalize-*")); len(m) != 0 {
		t.Errorf("temporary files left: %v", m)
	}
}

func TestNormalizeKeepsTheMode(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.tar")
	for _, mode := range []os.FileMode{0o600, 0o640, 0o644} {
		writeTar(t, p, []tarEntry{{name: "f", body: "1", typ: tar.TypeReg}})
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		if err := NormalizeArchive(p, 1); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm() != mode {
			t.Fatalf("mode %o became %v (%v)", mode, fi.Mode().Perm(), err)
		}
	}
}

func TestNormalizeRefusesASymlinkedPath(t *testing.T) {
	d := t.TempDir()
	real, link := filepath.Join(d, "real.tar"), filepath.Join(d, "link.tar")
	writeTar(t, real, []tarEntry{{name: "f", body: "1", typ: tar.TypeReg}})
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := NormalizeArchive(link, 1); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("symlinked path accepted: %v", err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the link was replaced")
	}
}
