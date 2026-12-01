package emulator

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The case below was first reproduced live against a real emulator on macOS
// (emulator 37.3.10); the strings are the captured shapes.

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
