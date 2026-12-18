package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ExpiresFileName is the marker written next to the golden image. Its format
// is specified in docs/vm-winimage-expires.md.
const ExpiresFileName = "EXPIRES"

// defaultEvalDays is the Windows Server 2025 Evaluation period published by
// Microsoft ("This evaluation edition expires in 180 days", Evaluation Center
// page for Windows Server 2025). Residual uncertainty: the page does not say
// when the clock starts; install uses the install START time, the earliest
// plausible start, so the marker never overstates the remaining life.
const defaultEvalDays = 180

// writeExpires atomically writes the UTC calendar date of start+days as one
// YYYY-MM-DD line (the only grammar the consumer accepts; the time of day is
// truncated, never rounded up, so the date is never later than the true expiry).
func writeExpires(dir string, start time.Time, days int) error {
	if days <= 0 {
		return fmt.Errorf("eval-days must be positive, got %d", days)
	}
	body := start.UTC().AddDate(0, 0, days).Format("2006-01-02") + "\n"
	tmp, err := os.CreateTemp(dir, ".EXPIRES.*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, werr := tmp.WriteString(body)
	cerr := tmp.Close()
	if err := firstErr(werr, cerr, os.Chmod(name, 0o644)); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("writing %s: %w", ExpiresFileName, err)
	}
	if err := os.Rename(name, filepath.Join(dir, ExpiresFileName)); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}
