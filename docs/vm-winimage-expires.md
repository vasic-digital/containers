# vm-winimage `EXPIRES` marker

`vm-winimage install` writes `<dir>/EXPIRES` after the golden image is built,
verified and shut down cleanly. A failed or interrupted install writes none.

## Format

- One line: a UTC date `YYYY-MM-DD`, then a single `\n`. Example: `2027-06-16`.
  This is the only grammar the consumer (job_seeker `gates/release_candidate.sh`
  probe `evalvalid:`, `scripts/rc_smoke_windows.sh`) accepts; a timestamp is
  "not a YYYY-MM-DD date" and blocks forever.
- Value = UTC date of install **start** time + `-eval-days` days. The time of
  day is truncated, never rounded up.
- Mode 0644, written atomically (temp file + rename); a stale marker from an
  earlier image is replaced.

## Consumer rule

The image is usable only while today (UTC) is strictly before the `EXPIRES`
date; missing, malformed or past => blocked.

## Duration source

`-eval-days` defaults to 180: Microsoft's Evaluation Center page for Windows
Server 2025 states "This evaluation edition expires in 180 days"
(https://www.microsoft.com/en-us/evalcenter/evaluate-windows-server-2025,
fetched 2026-12-18). UNCONFIRMED: when the 180-day clock starts (first boot vs
activation); the same page requires online activation within 10 days or the
server shuts down. Using install start is the conservative choice. For a
non-evaluation ISO pass an explicit `-eval-days` matching your licence policy;
zero or negative values are refused.
