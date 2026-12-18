// Package imagebuild builds a container image from a recipe and saves it to an archive file, through the same
// runtime selection every other package of this module uses. It is the module's answer to "a consumer needs an
// image artifact and must not shell out to a container runtime itself".
//
// Reproducibility is explicit and fails closed: a Spec that sets SourceDateEpoch asks for an image whose created
// time and layer file times do not depend on the wall clock. This package implements that for podman (buildah)
// only; every other runtime is refused with ErrReproducibleUnsupported instead of building a time-dependent image.
// A reproducible request does not by itself make a recipe reproducible: a RUN step that writes the clock, the
// network or a random value into a file still changes the bytes. Prove it by building twice.
//
// podman also records the name under which it resolved the base image in the local store, both in the history
// comment and in the org.opencontainers.image.base.name annotation. That name depends on what else the store
// holds (a tag added by another pull, or a digest name moved by a build of another platform), so the same recipe
// can give different bytes on the same host. Spec.OmitHistory together with a pinned base.name entry in
// Spec.Annotations removes that dependence.
// The runtime also writes org.opencontainers.image.base.digest; this package leaves it as written (it did not
// differ between the store states measured here).
package imagebuild

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrInvalidSpec reports a refused Spec or argument; nothing was executed.
	ErrInvalidSpec = errors.New("imagebuild: invalid spec")
	// ErrReproducibleUnsupported reports a runtime without time-independent build flags; nothing was executed.
	ErrReproducibleUnsupported = errors.New("imagebuild: runtime cannot build a reproducible image")
	// ErrPullPolicyUnsupported reports a runtime that cannot be told not to pull; nothing was executed.
	ErrPullPolicyUnsupported = errors.New("imagebuild: runtime cannot be forbidden to pull a base image")
	// ErrUnsupportedRuntime reports a runtime this package has no argv for; nothing was executed.
	ErrUnsupportedRuntime = errors.New("imagebuild: unsupported runtime")
)

// Executor runs one command and returns stdout, stderr and the exit code. A non-nil error means the command
// could not be run at all. runtime.CommandExecutor implementations satisfy it.
type Executor interface {
	ExecuteWithStderr(ctx context.Context, name string, args ...string) ([]byte, []byte, int, error)
}

// ArchiveFormat is an image archive layout accepted by Save.
type ArchiveFormat string

const (
	// FormatOCIArchive is an OCI image layout in a tar file (podman only).
	FormatOCIArchive ArchiveFormat = "oci-archive"
	// FormatDockerArchive is the `docker load` tar layout.
	FormatDockerArchive ArchiveFormat = "docker-archive"
)

// Spec describes one image build.
type Spec struct {
	// ContextDir is the build context (an existing directory).
	ContextDir string
	// Containerfile is the recipe, relative to ContextDir, and must stay inside it.
	Containerfile string
	// Tag names the result, for example localhost/app:1.2.3.
	Tag string
	// Platform is os/arch[/variant]; empty means the host platform.
	Platform string
	// SourceDateEpoch, when set, requests a reproducible build with this creation time (seconds, >= 0).
	SourceDateEpoch *int64
	// PullMissing lets the build fetch a missing base image; pin the base by digest. When it is false the build
	// never pulls, which only podman can be told: docker's --pull is a boolean whose default already fetches a
	// missing base, so a docker build without PullMissing is refused with ErrPullPolicyUnsupported.
	PullMissing bool
	// OmitHistory writes no history entries (all of them, the base image's included). podman only; any other
	// runtime is refused with ErrUnsupportedRuntime.
	OmitHistory bool
	// BuildArgs and Labels are passed through in key order.
	BuildArgs map[string]string
	Labels    map[string]string
	// Annotations sets image manifest annotations, in key order, replacing a value the runtime would write.
	// podman only; any other runtime is refused with ErrUnsupportedRuntime.
	Annotations map[string]string
}

// Builder builds and saves images with one runtime.
type Builder struct {
	runtime string
	exec    Executor
}

// New returns a Builder for the runtime name reported by runtime.ContainerRuntime.Name ("podman" or "docker").
// A nil executor selects the local os/exec one.
func New(runtimeName string, ex Executor) (*Builder, error) {
	if runtimeName != "podman" && runtimeName != "docker" {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedRuntime, runtimeName)
	}
	if ex == nil {
		ex = localExecutor{}
	}
	return &Builder{runtime: runtimeName, exec: ex}, nil
}

var (
	refRE      = regexp.MustCompile(`^[a-z0-9][a-zA-Z0-9._/:@-]{0,254}$`)
	platformRE = regexp.MustCompile(`^[a-z0-9]+/[a-z0-9_]+(/[a-z0-9.]+)?$`)
	keyRE      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)
)

func checkRef(ref string) error {
	if !refRE.MatchString(ref) {
		return fmt.Errorf("%w: image reference %q", ErrInvalidSpec, ref)
	}
	return nil
}

// BuildArgv returns the argv (without the runtime binary) for s, so that a caller can record the command in a
// build manifest. Build runs this argv plus "--iidfile <temporary file>".
func (b *Builder) BuildArgv(s Spec) ([]string, error) {
	ctxDir, err := filepath.Abs(s.ContextDir)
	if err != nil || s.ContextDir == "" {
		return nil, fmt.Errorf("%w: context directory", ErrInvalidSpec)
	}
	if st, err := os.Stat(ctxDir); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("%w: context %q is not a directory", ErrInvalidSpec, s.ContextDir)
	}
	if s.Containerfile == "" || !filepath.IsLocal(s.Containerfile) {
		return nil, fmt.Errorf("%w: containerfile must be a relative path inside the context", ErrInvalidSpec)
	}
	recipe := filepath.Join(ctxDir, s.Containerfile)
	if st, err := os.Lstat(recipe); err != nil || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: containerfile %q is not a regular file in the context", ErrInvalidSpec, s.Containerfile)
	}
	// a directory on the way to the recipe may be a link too: the resolved file must still be inside the context
	realRecipe, err1 := filepath.EvalSymlinks(recipe)
	realCtx, err2 := filepath.EvalSymlinks(ctxDir)
	if err1 != nil || err2 != nil {
		return nil, fmt.Errorf("%w: containerfile cannot be resolved", ErrInvalidSpec)
	}
	if rel, err := filepath.Rel(realCtx, realRecipe); err != nil || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("%w: containerfile resolves outside the context", ErrInvalidSpec)
	}
	if err := checkRef(s.Tag); err != nil {
		return nil, err
	}
	if s.SourceDateEpoch != nil && b.runtime != "podman" {
		return nil, fmt.Errorf("%w: %s", ErrReproducibleUnsupported, b.runtime)
	}
	args := []string{"build", "--file", recipe, "--tag", s.Tag}
	if s.Platform != "" {
		if !platformRE.MatchString(s.Platform) {
			return nil, fmt.Errorf("%w: platform %q", ErrInvalidSpec, s.Platform)
		}
		args = append(args, "--platform", s.Platform)
	}
	switch {
	case b.runtime == "podman" && s.PullMissing:
		args = append(args, "--pull=missing")
	case b.runtime == "podman":
		args = append(args, "--pull=never")
	case !s.PullMissing:
		return nil, fmt.Errorf("%w: %s", ErrPullPolicyUnsupported, b.runtime)
	}
	if s.SourceDateEpoch != nil {
		if *s.SourceDateEpoch < 0 {
			return nil, fmt.Errorf("%w: negative source date epoch", ErrInvalidSpec)
		}
		// no layer cache: a cached layer keeps the times of the build that created it.
		args = append(args, "--no-cache", "--layers=false", "--identity-label=false",
			"--source-date-epoch", strconv.FormatInt(*s.SourceDateEpoch, 10), "--rewrite-timestamp")
	}
	if b.runtime != "podman" && (s.OmitHistory || len(s.Annotations) > 0) {
		return nil, fmt.Errorf("%w: %s has no argv here for omitted history or annotations", ErrUnsupportedRuntime, b.runtime)
	}
	if s.OmitHistory {
		args = append(args, "--omit-history")
	}
	for _, kv := range []struct {
		flag string
		m    map[string]string
	}{{"--build-arg", s.BuildArgs}, {"--label", s.Labels}, {"--annotation", s.Annotations}} {
		keys := make([]string, 0, len(kv.m))
		for k := range kv.m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if !keyRE.MatchString(k) {
				return nil, fmt.Errorf("%w: %s key %q", ErrInvalidSpec, kv.flag, k)
			}
			args = append(args, kv.flag, k+"="+kv.m[k])
		}
	}
	return append(args, ctxDir), nil
}

// Build builds s and returns the image ID the runtime wrote to its ID file. The build output is discarded; use
// BuildLogged to keep it.
func (b *Builder) Build(ctx context.Context, s Spec) (string, error) {
	return b.BuildLogged(ctx, s, nil)
}

// BuildLogged is Build plus the runtime's build output: after the runtime exits, whether it succeeded or failed,
// its stdout and then its stderr are written to log (nil discards them). The Executor interface returns both
// streams only when the command ends, so the log is delivered once at the end and the relative order of stdout and
// stderr lines is not preserved. If log cannot be written the build result is not reported as good: the write
// error is returned (joined with the build error, if any) so a missing log is never mistaken for a recorded one.
func (b *Builder) BuildLogged(ctx context.Context, s Spec, log io.Writer) (string, error) {
	args, err := b.BuildArgv(s)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "imagebuild-")
	if err != nil {
		return "", fmt.Errorf("imagebuild: %w", err)
	}
	defer os.RemoveAll(dir)
	idFile := filepath.Join(dir, "iid")
	args = append(args[:len(args)-1], "--iidfile", idFile, args[len(args)-1])
	stdout, stderr, runErr := b.runCapture(ctx, args)
	var logErr error
	if log != nil {
		for _, out := range [][]byte{stdout, stderr} {
			if len(out) == 0 {
				continue
			}
			if _, werr := log.Write(out); werr != nil {
				logErr = fmt.Errorf("imagebuild: writing the build log: %w", werr)
				break
			}
		}
	}
	if runErr != nil || logErr != nil {
		return "", errors.Join(runErr, logErr)
	}
	id, err := os.ReadFile(idFile)
	if err != nil || strings.TrimSpace(string(id)) == "" {
		return "", errors.New("imagebuild: the build succeeded but wrote no image ID")
	}
	return strings.TrimSpace(string(id)), nil
}

// Save writes image ref to the file dest in the given format. dest must not exist.
func (b *Builder) Save(ctx context.Context, ref string, format ArchiveFormat, dest string) error {
	if err := checkRef(ref); err != nil {
		return err
	}
	switch format {
	case FormatDockerArchive:
	case FormatOCIArchive:
		if b.runtime != "podman" {
			return fmt.Errorf("%w: %s cannot write %s", ErrUnsupportedRuntime, b.runtime, format)
		}
	default:
		return fmt.Errorf("%w: archive format %q", ErrInvalidSpec, format)
	}
	if dest == "" {
		return fmt.Errorf("%w: empty destination", ErrInvalidSpec)
	}
	if _, err := os.Lstat(dest); err == nil {
		return fmt.Errorf("%w: destination %q already exists", ErrInvalidSpec, dest)
	}
	args := []string{"save"}
	if b.runtime == "podman" {
		args = append(args, "--format", string(format))
	}
	args = append(args, "--output", dest, ref)
	if err := b.run(ctx, args); err != nil {
		os.Remove(dest)
		return err
	}
	if st, err := os.Stat(dest); err != nil || st.Size() == 0 {
		os.Remove(dest)
		return errors.New("imagebuild: save succeeded but the archive is missing or empty")
	}
	return nil
}

// Remove deletes the image tag ref from local storage.
func (b *Builder) Remove(ctx context.Context, ref string) error {
	if err := checkRef(ref); err != nil {
		return err
	}
	return b.run(ctx, []string{"rmi", ref})
}

func (b *Builder) run(ctx context.Context, args []string) error {
	_, _, err := b.runCapture(ctx, args)
	return err
}

// runCapture runs the runtime and returns its stdout and stderr along with the mapped error.
func (b *Builder) runCapture(ctx context.Context, args []string) ([]byte, []byte, error) {
	stdout, stderr, code, err := b.exec.ExecuteWithStderr(ctx, b.runtime, args...)
	if cerr := ctx.Err(); cerr != nil {
		return stdout, stderr, fmt.Errorf("imagebuild: %s %s: %w", b.runtime, args[0], cerr)
	}
	if err != nil {
		return stdout, stderr, fmt.Errorf("imagebuild: %s %s: %w", b.runtime, args[0], err)
	}
	if code != 0 {
		msg := strings.TrimSpace(string(stderr))
		if len(msg) > 2000 {
			msg = msg[len(msg)-2000:]
		}
		return stdout, stderr, fmt.Errorf("imagebuild: %s %s exited %d: %s", b.runtime, args[0], code, msg)
	}
	return stdout, stderr, nil
}

type localExecutor struct{}

func (localExecutor) ExecuteWithStderr(ctx context.Context, name string, args ...string) ([]byte, []byte, int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return stdout.Bytes(), stderr.Bytes(), ee.ExitCode(), nil
	}
	return stdout.Bytes(), stderr.Bytes(), 0, err
}
