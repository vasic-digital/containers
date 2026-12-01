package imagebuild

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// NormalizeArchive rewrites the image archive at path so that its bytes depend only on the entry names, modes,
// link targets and contents: entries are ordered by name, every time is epoch, and owners are numeric 0.
//
// `podman save --format oci-archive` writes the wall clock into the tar headers, so two saves of one image differ
// although every blob in them is identical (measured with podman 5.7.0, whose docker-archive output was already
// time independent). No blob is touched, so image, layer and config digests are unchanged. The file keeps its
// permission bits and is replaced atomically; on any error the original is left as it was. A path that is not a
// regular file (a symbolic link) is refused.
func NormalizeArchive(path string, epoch int64) (err error) {
	if epoch < 0 {
		return fmt.Errorf("%w: negative source date epoch", ErrInvalidSpec)
	}
	st, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("imagebuild: %w", err)
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%w: %q is not a regular file", ErrInvalidSpec, path)
	}
	in, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("imagebuild: %w", err)
	}
	defer in.Close()

	type entry struct {
		hdr    *tar.Header
		offset int64
	}
	var entries []entry
	seen := map[string]bool{}
	tr := tar.NewReader(in)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("imagebuild: read archive: %w", err)
		}
		switch h.Typeflag {
		case tar.TypeReg, tar.TypeDir, tar.TypeSymlink, tar.TypeLink:
		default:
			return fmt.Errorf("imagebuild: archive entry %q has unsupported type %q", h.Name, h.Typeflag)
		}
		if seen[h.Name] {
			return fmt.Errorf("imagebuild: archive entry %q appears twice", h.Name)
		}
		seen[h.Name] = true
		off, err := in.Seek(0, io.SeekCurrent) // archive/tar does not read ahead: this is the data start
		if err != nil {
			return fmt.Errorf("imagebuild: %w", err)
		}
		entries = append(entries, entry{h, off})
	}
	if len(entries) == 0 {
		return errors.New("imagebuild: the archive has no entries")
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].hdr.Name < entries[j].hdr.Name })

	out, err := os.CreateTemp(filepath.Dir(path), ".normalize-*")
	if err != nil {
		return fmt.Errorf("imagebuild: %w", err)
	}
	defer func() {
		if err != nil {
			out.Close()
			os.Remove(out.Name())
		}
	}()
	tw := tar.NewWriter(out)
	for _, e := range entries {
		h := &tar.Header{Typeflag: e.hdr.Typeflag, Name: e.hdr.Name, Linkname: e.hdr.Linkname, Size: e.hdr.Size,
			Mode: e.hdr.Mode & 0o7777, ModTime: time.Unix(epoch, 0).UTC()}
		if h.Typeflag != tar.TypeReg {
			h.Size = 0
		}
		if err = tw.WriteHeader(h); err != nil {
			return fmt.Errorf("imagebuild: write %q: %w", h.Name, err)
		}
		if h.Size > 0 {
			if _, err = io.Copy(tw, io.NewSectionReader(in, e.offset, h.Size)); err != nil {
				return fmt.Errorf("imagebuild: write %q: %w", h.Name, err)
			}
		}
	}
	if err = tw.Close(); err != nil {
		return fmt.Errorf("imagebuild: %w", err)
	}
	if err = out.Chmod(st.Mode().Perm()); err != nil {
		return fmt.Errorf("imagebuild: %w", err)
	}
	if err = out.Close(); err != nil {
		return fmt.Errorf("imagebuild: %w", err)
	}
	if err = os.Rename(out.Name(), path); err != nil {
		return fmt.Errorf("imagebuild: %w", err)
	}
	return nil
}
