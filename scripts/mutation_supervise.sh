#!/usr/bin/env bash
# mutation_supervise.sh - paired mutations for pkg/supervise RequiresMounts (section 1.1). Each row breaks one
# guarantee in a throwaway copy and requires the package tests to FAIL; the unmutated copy must pass (control).
# Exit 0 every mutation killed, 1 a survivor, 2 could not determine (never a pass).
set -u
here="$(cd "$(dirname "$0")/.." && pwd)"
command -v go >/dev/null && command -v python3 >/dev/null || { echo "UNDETERMINED: go or python3 missing"; exit 2; }
t="$(mktemp -d)" || exit 2
trap 'rm -rf -- "${t:?}"' EXIT
cp "$here/go.mod" "$here/go.sum" "$t/" || exit 2
mkdir -p "$t/pkg" && cp -r "$here/pkg/." "$t/pkg/" || exit 2
run() { (cd "$t" && go test -count=1 ./pkg/supervise >/dev/null 2>&1); }
run || { echo "UNDETERMINED: control copy does not pass"; exit 2; }
bad=0
mutate() { # id file old new
  f="$t/pkg/supervise/$2"; cp "$f" "$t/orig"
  python3 -I -c 'import sys;p,o,n=sys.argv[1:4];s=open(p).read();sys.exit(3) if o not in s else open(p,"w").write(s.replace(o,n,1))' \
    "$f" "$3" "$4" || { echo "UNMATCHED $1"; bad=1; return; }
  if ! (cd "$t" && go vet ./pkg/supervise >/dev/null 2>&1); then echo "NOCOMPILE $1"; bad=1
  elif run; then echo "SURVIVED  $1"; bad=1; else echo "killed    $1"; fi
  cp "$t/orig" "$f"
}
mutate mounts-not-rendered render.go 'fmt.Fprintf(b, "RequiresMountsFor=%s\n", m)' '_ = m'
mutate mounts-wrong-directive render.go '"RequiresMountsFor=%s\n"' '"RequiresMountsFor=%s \n"'
mutate mounts-in-service-section render.go 'for _, m := range s.RequiresMounts {
		fmt.Fprintf(b, "RequiresMountsFor=%s\n", m)
	}
	if s.Restart.StartLimitBurst > 0 {' 'if s.Restart.StartLimitBurst > 0 {'
mutate mounts-unvalidated spec.go 'if err := validMountPath(m); err != nil {' 'if err := validMountPath("/ok"+m[:0]); err != nil {'
mutate mount-relative-allowed spec.go '!path.IsAbs(m) ||' 'false ||'
mutate mount-unclean-allowed spec.go ' || path.Clean(m) != m {' ' {'
mutate mount-percent-allowed spec.go ':\x00\n\r %\"'"'"' \t\\' ':\x00\n\r \"'"'"' \t\\'
mutate mount-space-allowed spec.go ':\x00\n\r %\"'"'"' \t\\' ':\x00\n\r%\"'"'"'\t\\'
mutate mount-tab-allowed spec.go ':\x00\n\r %\"'"'"' \t\\' ':\x00\n\r %\"'"'"' \\'
mutate mount-backslash-allowed spec.go ':\x00\n\r %\"'"'"' \t\\' ':\x00\n\r %\"'"'"' \t'
[ $bad -eq 0 ] && { echo "all mutations killed"; exit 0; }
exit 1
