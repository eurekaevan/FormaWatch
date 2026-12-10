package httpx

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestWaitHonorsCancelledContextForNonPositiveDelay(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 100 {
		if err := Wait(ctx, 0); !errors.Is(err, context.Canceled) {
			t.Fatalf("Wait(cancelled, 0) = %v, want context.Canceled", err)
		}
		if err := Wait(ctx, -time.Second); !errors.Is(err, context.Canceled) {
			t.Fatalf("Wait(cancelled, -1s) = %v, want context.Canceled", err)
		}
	}
}
