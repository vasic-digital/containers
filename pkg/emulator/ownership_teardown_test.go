package emulator

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// consoleStub answers every adb call as if an emulator stayed listed on the
// console port, and records the calls. It starts and signals nothing.
type consoleStub struct{ calls []string }

func (s *consoleStub) Execute(_ context.Context, _ string, args ...string) ([]byte, error) {
	joined := strings.Join(args, " ")
	s.calls = append(s.calls, joined)
	if joined == "devices" {
		return []byte("List of devices attached\nemulator-47218\tdevice\n"), nil
	}
	return []byte("OK"), nil
}

func (s *consoleStub) Start(context.Context, string, ...string) error { return nil }

// Teardown of a port that this instance never booted must neither signal a
// process nor send the console kill command to whatever holds the port.
func TestOwnership_TeardownOfUnlaunchedPortTouchesNothing(t *testing.T) {
	d := startDecoy(t, randomName(t), "47218")
	w := onlyPID{inner: newOSProcWalker(runtime.GOOS), pid: d.pid}
	prevDeps, prevGrace := processDeps, teardownGracePeriod
	processDeps = func() (procWalker, killer) { return w, guardKiller{t, d.pid} }
	teardownGracePeriod = 1500 * time.Millisecond
	defer func() { processDeps, teardownGracePeriod = prevDeps, prevGrace }()
	stub := &consoleStub{}
	em := &AndroidEmulator{executor: stub, androidSdkRoot: "/opt/android-sdk"}

	err := em.Teardown(context.Background(), 47219)

	assert.Error(t, err, "Teardown must report that it refused")
	assert.True(t, d.alive(), "Teardown signalled a process this run did not launch")
	for _, c := range stub.calls {
		assert.NotContains(t, c, "emu kill", "console kill sent to an unproven port")
	}
}
