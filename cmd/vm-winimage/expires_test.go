package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// consumerGrammar is copied from the consumer, job_seeker main:
// gates/release_candidate.sh lines 52-56 (probe `evalvalid:`:
// `[[ "$exp" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]]` after `tr -d ' \r\n'`, then
// valid only while today(UTC) < exp) and scripts/rc_smoke_windows.sh lines 28-31.
// An RFC 3339 timestamp is "not a YYYY-MM-DD date" there and blocks forever.
var consumerGrammar = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)

// Dates are computed in UTC and truncated, never rounded up: a late-evening
// non-UTC start must not push the date past the true expiry.
func TestWriteExpires_UTCDateTruncatedNotRoundedUp(t *testing.T) {
	dir := t.TempDir()
	// 2026-12-18T23:59:59-05:00 = 2026-12-19T04:59:59Z; +1 day -> 2026-12-20 UTC.
	start := time.Date(2026, 12, 18, 23, 59, 59, 0, time.FixedZone("x", -5*3600))
	if err := writeExpires(dir, start, 1); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, ExpiresFileName))
	if string(b) != "2026-12-20\n" {
		t.Fatalf("got %q", b)
	}
}

func TestWriteExpires_FormatAndValue(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 12, 18, 10, 30, 0, 0, time.FixedZone("x", 3600))
	if err := writeExpires(dir, start, 180); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, ExpiresFileName))
	if err != nil {
		t.Fatal(err)
	}
	// start 09:30Z + 180 days = 2027-06-16 UTC, one line, LF.
	if got, want := string(b), "2027-06-16\n"; got != want {
		t.Fatalf("EXPIRES = %q, want %q", got, want)
	}
	if !consumerGrammar.MatchString(strings.TrimSpace(string(b))) {
		t.Fatalf("%q does not match the consumer grammar", b)
	}
	st, _ := os.Stat(filepath.Join(dir, ExpiresFileName))
	if st.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
}

func TestWriteExpires_RejectsNonPositiveDays(t *testing.T) {
	for _, d := range []int{0, -1} {
		dir := t.TempDir()
		if err := writeExpires(dir, time.Now(), d); err == nil {
			t.Fatalf("days=%d accepted", d)
		}
		if _, err := os.Stat(filepath.Join(dir, ExpiresFileName)); err == nil {
			t.Fatalf("days=%d left a marker", d)
		}
	}
}

func TestWriteExpires_ReplacesStaleMarkerAtomically(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ExpiresFileName)
	if err := os.WriteFile(p, []byte("2020-01-01T00:00:00Z\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeExpires(dir, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), 1); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if string(b) != "2026-01-02\n" {
		t.Fatalf("got %q", b)
	}
	if m, _ := filepath.Glob(filepath.Join(dir, ".EXPIRES.*")); len(m) != 0 {
		t.Fatalf("temp file left: %v", m)
	}
}

func TestInstall_RejectsBadEvalDaysBeforeAnyWork(t *testing.T) {
	out := t.TempDir()
	code, err := install([]string{"-iso", "x", "-dir", out, "-sock-dir", t.TempDir(), "-eval-days", "0"})
	if code != 2 || err == nil || !strings.Contains(err.Error(), "eval-days") {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if es, _ := os.ReadDir(out); len(es) != 0 {
		t.Fatalf("install did work before validating: %v", es)
	}
}
