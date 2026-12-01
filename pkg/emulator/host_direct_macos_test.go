package emulator

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Both cases below were first reproduced live against a real emulator on macOS
// (emulator 37.3.10, adb from the same SDK); the strings are the captured shapes.

// `adb emu <cmd>` is a console command: adb accepts it only for an
// `emulator-<consolePort>` serial. With `-s localhost:<adbPort>` it exits 1,
// even after `adb connect`, and the emulator keeps running.
func TestAndroidEmulator_Teardown_KillsByConsoleSerial(t *testing.T) {
	for name, port := range map[string]int{"adb port from Boot": 5555, "console port": 5554} {
		t.Run(name, func(t *testing.T) {
			exec := &fakeExecutor{
				scripts: map[string]fakeScript{},
				sequencedScripts: map[string][]fakeScript{
					"/sdk/platform-tools/adb devices": {
						{Out: []byte("List of devices attached\nemulator-5554\tdevice\n")},
						{Out: []byte("List of devices attached\n")},
					},
				},
			}
			require.NoError(t, NewAndroidEmulatorWithExecutor("/sdk", exec).Teardown(context.Background(), port))
			require.NotEmpty(t, exec.calls)
			assert.Equal(t, []string{"-s", "emulator-5554", "emu", "kill"}, exec.calls[0].Args)
			// An emulator-5554 line in state "device" means still alive: a second poll is required.
			polls := 0
			for _, c := range exec.calls {
				if strings.Join(c.Args, " ") == "devices" {
					polls++
				}
			}
			assert.GreaterOrEqual(t, polls, 2, "Teardown returned while emulator-5554 was still listed as device")
		})
	}
}

// macOS `ps -A -o pid,comm` prints the full executable path (which may contain
// spaces), not the basename that Linux /proc/<pid>/comm holds. Cleanup matches
// on the "qemu-system-" basename prefix, so the walker must return basenames.
func TestPsWalker_PidComms_ReturnsBasenameOfMacOSPath(t *testing.T) {
	w := psWalker{exec: &fakePsExecutor{commOutput: ("  PID COMM\n" +
		"    1 /sbin/launchd\n" +
		"40117 /opt/android-sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64-headless\n" +
		"40118 /Users/x/Android SDK/emulator/qemu/darwin-aarch64/qemu-system-aarch64\n" +
		"  900 kworker/0:1\n" +
		"  901 bash\n")}}
	got, err := w.PidComms()
	require.NoError(t, err)
	assert.Equal(t, "launchd", got[1])
	assert.Equal(t, "qemu-system-aarch64-headless", got[40117])
	assert.Equal(t, "qemu-system-aarch64", got[40118])
	assert.Equal(t, "kworker/0:1", got[900], "only absolute paths are reduced")
	assert.Equal(t, "bash", got[901])
}
