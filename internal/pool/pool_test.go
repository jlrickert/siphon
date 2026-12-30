package pool

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRunVisitsEveryItemWithinTheWorkerLimit(t *testing.T) {
	t.Parallel()
	items := make([]int, 50)
	for i := range items {
		items[i] = i
	}
	var running, peak, sum atomic.Int64
	Run(context.Background(), 4, items, false, func(_ context.Context, n int) error {
		now := running.Add(1)
		for {
			old := peak.Load()
			if now <= old || peak.CompareAndSwap(old, now) {
				break
			}
		}
		sum.Add(int64(n))
		running.Add(-1)
		return errors.New("ignored when not stopping")
	}, nil)
	require.EqualValues(t, 49*50/2, sum.Load())
	require.LessOrEqual(t, peak.Load(), int64(4))
}

func TestRunStopsAfterAnError(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var ran, skipped []int
	Run(context.Background(), 1, []int{1, 2, 3, 4}, true, func(_ context.Context, n int) error {
		mu.Lock()
		ran = append(ran, n)
		mu.Unlock()
		if n == 2 {
			return errors.New("boom")
		}
		return nil
	}, func(n int) {
		mu.Lock()
		skipped = append(skipped, n)
		mu.Unlock()
	})
	require.Equal(t, []int{1, 2}, ran)
	require.Equal(t, []int{3, 4}, skipped)
}

func TestRunWithNoItems(t *testing.T) {
	t.Parallel()
	Run(context.Background(), 3, nil, true, func(context.Context, int) error {
		t.Fatal("called")
		return nil
	}, nil)
}
