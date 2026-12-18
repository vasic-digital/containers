#!/usr/bin/env bash
# mutation_vm_winimage.sh - paired mutations for cmd/vm-winimage EXPIRES marker (section 1.1). Each row breaks one
# guarantee in a throwaway copy and requires the package tests to FAIL; the unmutated copy must pass (control).
# Unit rows only (tooling logic); no real Windows install is run here.
# Exit 0 every mutation killed, 1 a survivor, 2 could not determine (never a pass).
set -u
here="$(cd "$(dirname "$0")/.." && pwd)"
command -v go >/dev/null && command -v python3 >/dev/null || { echo "UNDETERMINED: go or python3 missing"; exit 2; }
t="$(mktemp -d)" || exit 2
trap 'rm -rf -- "${t:?}"' EXIT
cp "$here/go.mod" "$here/go.sum" "$t/" || exit 2
mkdir -p "$t/pkg" "$t/cmd" && cp -r "$here/pkg/." "$t/pkg/" && cp -r "$here/cmd/vm-winimage" "$t/cmd/" || exit 2
[ -d "$here/internal" ] && cp -r "$here/internal" "$t/internal"
run() { (cd "$t" && go test -count=1 ./cmd/vm-winimage >/dev/null 2>&1); }
run || { echo "UNDETERMINED: control copy does not pass"; exit 2; }
bad=0
mutate() { # id file old new
  f="$t/cmd/vm-winimage/$2"; cp "$f" "$t/orig"
  python3 -I -c 'import sys;p,o,n=sys.argv[1:4];s=open(p).read();sys.exit(3) if o not in s else open(p,"w").write(s.replace(o,n,1))' \
    "$f" "$3" "$4" || { echo "UNMATCHED $1"; bad=1; return; }
  if ! (cd "$t" && go vet ./cmd/vm-winimage >/dev/null 2>&1); then echo "NOCOMPILE $1"; bad=1
  elif run; then echo "SURVIVED  $1"; bad=1; else echo "killed    $1"; fi
  cp "$t/orig" "$f"
}
mutate days-off-by-one expires.go 'AddDate(0, 0, days)' 'AddDate(0, 0, days+1)'
mutate not-utc expires.go 'start.UTC().AddDate' 'start.AddDate'
mutate rfc3339-written expires.go '"2006-01-02") + "\n"' 'time.RFC3339) + "\n"'
mutate no-trailing-newline expires.go '"2006-01-02") + "\n"' '"2006-01-02")'
mutate date-rounded-up expires.go 'start.UTC().AddDate(0, 0, days).Format' 'start.UTC().AddDate(0, 0, days).Add(23 * time.Hour).Format'
mutate nonpositive-days-accepted expires.go 'if days <= 0 {' 'if days < 0 {'
mutate mode-not-set expires.go 'os.Chmod(name, 0o644)' 'os.Chmod(name, 0o600)'
mutate not-replaced expires.go 'os.Rename(name, filepath.Join(dir, ExpiresFileName))' 'os.Remove(filepath.Join(dir, ExpiresFileName))'
mutate marker-written-before-install main.go 'vm.CreateDisk(ctx, disk, *diskGB); err != nil {' 'vm.CreateDisk(ctx, disk, *diskGB); err != nil || writeExpires(abs, installStart, *evalDays) != nil {'
mutate install-bad-days-unchecked main.go 'if *evalDays <= 0 {' 'if *evalDays < -1000 {'
[ $bad -eq 0 ] && { echo "all mutations killed"; exit 0; }
exit 1
