# vm-winimage `EXPIRES` marker

`vm-winimage install` writes `<dir>/EXPIRES` after the golden image is built,
verified and shut down cleanly. A failed or interrupted install writes none.

## Format

- One line: an RFC 3339 timestamp in UTC (`Z`), then a single `\n`.
  Example: `2027-06-16T09:30:00Z`
- Value = install **start** time + `-eval-days` days (calendar days, UTC).
- Mode 0644, written atomically (temp file + rename); a stale marker from an
  earlier image is replaced.

## Consumer rule

Treat the image as unusable when `EXPIRES` is missing, not parseable as
RFC 3339, or not in the future.

## Duration source

`-eval-days` defaults to 180: Microsoft's Evaluation Center page for Windows
Server 2025 states "This evaluation edition expires in 180 days"
(https://www.microsoft.com/en-us/evalcenter/evaluate-windows-server-2025,
fetched 2026-12-18). UNCONFIRMED: when the 180-day clock starts (first boot vs
activation); the same page requires online activation within 10 days or the
server shuts down. Using install start is the conservative choice. For a
non-evaluation ISO pass an explicit `-eval-days` matching your licence policy;
zero or negative values are refused.
