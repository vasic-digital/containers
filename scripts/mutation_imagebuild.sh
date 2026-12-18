#!/usr/bin/env bash
# mutation_imagebuild.sh - paired mutations for pkg/imagebuild (section 1.1). Each row breaks one guarantee in a
# throwaway copy of the module and requires the package tests to FAIL. The unmutated copy must pass (control).
# All rows are unit rows: the real-runtime test is switched off here (IMAGEBUILD_REAL_BASE is unset); run it
# separately with `IMAGEBUILD_REAL_BASE=<local image> go test -run Real ./pkg/imagebuild`.
# Exit 0 every mutation killed, 1 a survivor, 2 could not determine (never a pass).
set -u
here="$(cd "$(dirname "$0")/.." && pwd)"
command -v go >/dev/null && command -v python3 >/dev/null || { echo "UNDETERMINED: go or python3 missing"; exit 2; }
t="$(mktemp -d)" || exit 2
trap 'rm -rf -- "${t:?}"' EXIT
cp "$here/go.mod" "$here/go.sum" "$t/" || exit 2
mkdir -p "$t/pkg" && cp -r "$here/pkg/." "$t/pkg/" || exit 2
run() { (cd "$t" && env -u IMAGEBUILD_REAL_BASE go test -count=1 ./pkg/imagebuild >/dev/null 2>&1); }
run || { echo "UNDETERMINED: control copy does not pass"; exit 2; }
bad=0
mutate() { # id file old new
  cp "$t/pkg/imagebuild/$2" "$t/orig"
  python3 -I -c 'import sys;p,o,n=sys.argv[1:4];s=open(p).read();sys.exit(3) if o not in s else open(p,"w").write(s.replace(o,n,1))' \
    "$t/pkg/imagebuild/$2" "$3" "$4" || { echo "UNMATCHED $1"; bad=1; return; }
  if ! (cd "$t" && go vet ./pkg/imagebuild >/dev/null 2>&1); then echo "NOCOMPILE $1"; bad=1
  elif run; then echo "SURVIVED  $1"; bad=1; else echo "killed    $1"; fi
  cp "$t/orig" "$t/pkg/imagebuild/$2"
}
mutate omit-history-dropped imagebuild.go 'args = append(args, "--omit-history")' 'args = args[:len(args):len(args)]'
mutate annotations-dropped imagebuild.go ', {"--annotation", s.Annotations}}' '}'
mutate docker-history-flags-allowed imagebuild.go 'if b.runtime != "podman" && (s.OmitHistory || len(s.Annotations) > 0) {' 'if b.runtime == "" && (s.OmitHistory || len(s.Annotations) > 0) {'
mutate no-rewrite-timestamp imagebuild.go ', "--rewrite-timestamp")' ')'
mutate docker-reproducible-allowed imagebuild.go 'if s.SourceDateEpoch != nil && b.runtime != "podman" {' 'if s.SourceDateEpoch != nil && b.runtime == "" {'
mutate docker-pull-allowed imagebuild.go 'case !s.PullMissing:' 'case false:'
mutate recipe-symlink imagebuild.go '!st.Mode().IsRegular() {' '!st.Mode().IsRegular() && false {'
mutate recipe-resolves-outside imagebuild.go 'err != nil || !filepath.IsLocal(rel) {' 'err != nil && !filepath.IsLocal(rel) {'
mutate mode-widened normalize.go 'out.Chmod(st.Mode().Perm())' 'out.Chmod(st.Mode().Perm() | 0o644)'
mutate symlinked-archive normalize.go 'if !st.Mode().IsRegular() {' 'if !st.Mode().IsRegular() && false {'
mutate exit-code-ignored imagebuild.go 'if code != 0 {' 'if code != 0 && false {'
mutate cancel-ignored imagebuild.go 'if cerr := ctx.Err(); cerr != nil {' 'if cerr := ctx.Err(); cerr != nil && false {'
mutate partial-archive-kept imagebuild.go 'os.Remove(dest)
		return err' 'return err'
mutate overwrite-allowed imagebuild.go 'if _, err := os.Lstat(dest); err == nil {' 'if _, err := os.Lstat(dest); err == nil && false {'
mutate no-sort normalize.go 'return entries[i].hdr.Name < entries[j].hdr.Name' 'return false'
mutate wallclock-kept normalize.go 'ModTime: time.Unix(epoch, 0).UTC()}' 'ModTime: e.hdr.ModTime.Add(0 * time.Duration(epoch))}'
mutate duplicate-allowed normalize.go 'if seen[h.Name] {' 'if seen[h.Name] && false {'
mutate content-dropped normalize.go 'io.NewSectionReader(in, e.offset, h.Size)' 'io.NewSectionReader(in, 0, h.Size)'
# BuildLogged log-capture guarantees (pkg/imagebuild/imagebuild_log_test.go).
mutate log-write-error-swallowed imagebuild.go 'logErr = fmt.Errorf("imagebuild: writing the build log: %w", werr)' '_ = werr'
mutate log-stdout-dropped imagebuild.go '[][]byte{stdout, stderr}' '[][]byte{stderr, stdout[:0]}'
mutate log-stderr-dropped imagebuild.go '[][]byte{stdout, stderr}' '[][]byte{stdout, stderr[:0]}'
mutate no-log-on-failure imagebuild.go 'if log != nil {' 'if log != nil && runErr == nil {'
mutate run-error-dropped-from-join imagebuild.go 'errors.Join(runErr, logErr)' 'errors.Join(logErr)'
mutate log-error-dropped-from-join imagebuild.go 'errors.Join(runErr, logErr)' 'errors.Join(runErr)'
mutate nil-log-guard-removed imagebuild.go 'if log != nil {' 'if true {'
mutate success-despite-log-error imagebuild.go 'if runErr != nil || logErr != nil {' 'if runErr != nil {'
[ $bad -eq 0 ] && { echo "all mutations killed"; exit 0; }
exit 1
