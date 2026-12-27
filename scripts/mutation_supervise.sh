#!/usr/bin/env bash
# mutation_supervise.sh - paired mutations for pkg/supervise mounts and command units (section 1.1). Each row breaks one
# guarantee in a throwaway copy and requires the package tests to FAIL; the unmutated copy must pass (control).
# -short leaves out the live unit test (live_stop_test.go).
# Exit 0 every mutation killed, 1 a survivor, 2 could not determine (never a pass).
set -u
here="$(cd "$(dirname "$0")/.." && pwd)"
command -v go >/dev/null && command -v python3 >/dev/null || { echo "UNDETERMINED: go or python3 missing"; exit 2; }
t="$(mktemp -d)" || exit 2
trap 'rm -rf -- "${t:?}"' EXIT
cp "$here/go.mod" "$here/go.sum" "$t/" || exit 2
mkdir -p "$t/pkg" && cp -r "$here/pkg/." "$t/pkg/" || exit 2
run() { (cd "$t" && go test -count=1 -short ./pkg/supervise >/dev/null 2>&1); }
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
	}' ''
mutate mounts-unvalidated spec.go 'if err := validMountPath(m); err != nil {' 'if err := validMountPath("/ok"+m[:0]); err != nil {'
mutate mount-relative-allowed spec.go '!path.IsAbs(m) ||' 'false ||'
mutate mount-unclean-allowed spec.go ' || path.Clean(m) != m {' ' {'
mutate mount-percent-allowed spec.go 'm, ": %' 'm, ": '
mutate mount-space-allowed spec.go 'm, ": %' 'm, ":%'
mutate mount-backslash-allowed spec.go '%\"'"'"'\\") || path.Clean(m)' '%\"'"'"'") || path.Clean(m)'
mutate delegate-dropped render.go 'NotifyAccess=all\nDelegate=yes\n' 'NotifyAccess=all\n'
mutate delegate-off render.go 'all\nDelegate=yes' 'all\nDelegate=no'
mutate condition-not-rendered render.go 'fmt.Fprintf(b, "ConditionPathIsMountPoint=%s\n", m)' '_ = m'
mutate condition-weaker render.go 'ConditionPathIsMountPoint=' 'ConditionPathExists='
mutate condition-ored render.go 'ConditionPathIsMountPoint=' 'ConditionPathIsMountPoint=|'
mutate condition-unvalidated spec.go 'for _, m := range s.ConditionMountPoints {
		if err := validMountPath(m); err != nil {' 'for _, m := range s.ConditionMountPoints {
		if err := validMountPath("/ok"+m[:0]); err != nil {'
mutate condition-root-allowed spec.go 'if m == "/" {' 'if m == "" {'
mutate command-condition-dropped command.go ', ConditionMountPoints: c.ConditionMountPoints}' '}'
mutate command-mounts-dropped command.go 'RequiresMounts: c.RequiresMounts, ' ''
mutate command-common-unvalidated command.go 'if err := c.common().validateCommon(); err != nil {' 'if err := clean("name", c.Name); err != nil {'
mutate command-empty-allowed command.go 'return bad("command needs at least the binary path")' 'return nil'
mutate command-relative-allowed command.go '!path.IsAbs(bin) ||' 'false ||'
mutate command-unclean-allowed command.go 'path.Clean(bin) != bin ||' 'false ||'
mutate command-metachars-allowed command.go 'strings.ContainsAny(bin, " \t%$\"'"'"'\\")' 'strings.ContainsAny(bin, " ")'
mutate command-newline-allowed command.go 'if err := clean("command", a); err != nil {' 'if err := clean("command", a[:0]); err != nil {'
mutate command-unquoted command.go 'quoteAll(c.Command)' 'strings.Join(c.Command, " ")'
mutate command-type-simple command.go 'Type=exec\n' 'Type=simple\n'
mutate command-stop-timeout-dropped command.go 'if c.StopTimeout > 0 {' 'if c.StopTimeout < 0 {'
mutate binds-not-rendered render.go 'fmt.Fprintf(b, "BindsTo=%s\n", u)' '_ = u'
mutate binds-weaker render.go '"BindsTo=%s\n"' '"Wants=%s\n"'
mutate binds-unvalidated spec.go ', {"binds-to", s.BindsTo}' ''
mutate wanted-hardcoded render.go 'fmt.Fprintf(b, "WantedBy=%s\n", u)' 'b.WriteString("WantedBy=default.target\n" + u[:0])'
mutate wanted-default-dropped render.go 'if len(s.WantedBy) == 0 {' 'if false {'
mutate wanted-default-always render.go 'if len(s.WantedBy) == 0 {' 'if true {'
mutate wanted-unvalidated spec.go ', {"wanted-by", s.WantedBy}' ''
mutate after-unvalidated spec.go '{"after", s.After}, ' ''
mutate unit-escape-refused spec.go '|\\x[0-9a-f]{2})+' ')+'
mutate unit-any-escape spec.go '\\x[0-9a-f]{2}' '\\.'
mutate unit-uppercase-escape spec.go '\\x[0-9a-f]{2}' '\\x[0-9a-fA-F]{2}'
mutate unit-short-escape spec.go '\\x[0-9a-f]{2}' '\\x[0-9a-f]{1,2}'
mutate unit-unanchored spec.go '(service|target|socket|mount)$`' '(service|target|socket|mount)`'
mutate command-binds-dropped command.go 'BindsTo: c.BindsTo, ' ''
mutate command-wanted-dropped command.go ' WantedBy: c.WantedBy,' ''
mutate desc-backslash-allowed spec.go 'if continues(s.Description) {' 'if false {'
mutate desc-backslash-space-allowed spec.go 'strings.TrimSpace(v)' 'v'
mutate envfile-backslash-allowed spec.go '"\x00\n\r %\\")' '"\x00\n\r %")'
mutate target-backslash-allowed spec.go 'if continues(v.Target) {' 'if false {'
mutate mount-component-unbounded spec.go 'len(c) > maxComponent' 'len(c) < 0'
mutate mount-component-limit spec.go 'maxComponent = 255' 'maxComponent = 256'
mutate mount-length-unbounded spec.go 'len(m) > maxPath' 'false'
mutate mount-length-limit spec.go 'maxPath      = 4095' 'maxPath      = 4096'
mutate mount-utf8-unchecked spec.go '!utf8.ValidString(m) || ' 'utf8.RuneError == 0 || '
mutate mount-control-allowed spec.go 'r < 0x20 || ' ''
mutate mount-delete-allowed spec.go ' || r == 0x7f' ''
[ $bad -eq 0 ] && { echo "all mutations killed"; exit 0; }
exit 1
