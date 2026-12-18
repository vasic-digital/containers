package vm

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func uploadSrc(t *testing.T, n int) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), "f")
	require.NoError(t, os.WriteFile(src, make([]byte, n), 0o600))
	return src
}

// The guest-side steps of a Windows upload used fixed 1-minute / 5-minute
// budgets. A slow guest (here: every PowerShell step takes 300ms against a
// 50ms budget, standing in for "slower than a minute") must fail with the
// explicit budget and succeed with a larger one, without waiting real minutes.
func TestGuestUpload_WindowsExplicitTimeoutIsEnforcedAndRaisable(t *testing.T) {
	src := uploadSrc(t, 4096)
	w := &winServer{delay: 300 * time.Millisecond}
	g := winGuest(t, w.start(t))

	err := g.Upload(context.Background(), src, `C:\x\a.bin`, WithUploadTimeout(50*time.Millisecond))
	require.Error(t, err, "a 50ms budget must not outlast a 300ms guest step")
	assert.ErrorContains(t, err, "deadline exceeded")

	require.NoError(t, g.Upload(context.Background(), src, `C:\x\a.bin`, WithUploadTimeout(10*time.Second)),
		"a raised budget must let the same slow guest finish")
}

// Without an option the budget is derived from the payload size.
func TestGuestUpload_WindowsDefaultBudgetDerivedFromSize(t *testing.T) {
	src := uploadSrc(t, 8192)
	w := &winServer{}
	g := winGuest(t, w.start(t))
	var sizes []int64
	g.budgetFor = func(size int64) time.Duration { sizes = append(sizes, size); return 10 * time.Second }
	require.NoError(t, g.Upload(context.Background(), src, `C:\x\b.bin`))
	require.NotEmpty(t, sizes)
	for _, s := range sizes {
		assert.EqualValues(t, 8192, s)
	}
}

func TestUploadBudget_GrowsWithSizeAndNeverShrinksBelowFloor(t *testing.T) {
	floor := UploadBudget(0)
	assert.GreaterOrEqual(t, floor, time.Minute)
	assert.Greater(t, UploadBudget(20<<30), floor, "20 GiB must get more than the floor")
	assert.Greater(t, UploadBudget(20<<30), UploadBudget(1<<30))
}

// A non-positive upload timeout is refused up front with a "positive" error rather than meaning "no budget".
func TestWithUploadTimeout_RejectsNonPositive(t *testing.T) {
	src := uploadSrc(t, 10)
	w := &winServer{}
	g := winGuest(t, w.start(t))
	require.ErrorContains(t, g.Upload(context.Background(), src, `C:\x\c.bin`, WithUploadTimeout(0)), "positive")
}
