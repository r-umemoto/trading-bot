package storage

import (
	"testing"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/domain/tick"
)

func TestCSVLogger_NonBlockingDropWhenQueueFull(t *testing.T) {
	// 書き込みワーカーを起動せず、容量 2 のキューだけで満杯時の挙動を決定論的に検証する
	l := &CSVLogger{
		tickChan: make(chan tick.Tick, 2),
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 10; i++ {
			l.Log(tick.Tick{Symbol: "7203", Price: float64(2500 + i)})
		}
	}()

	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("CSVLogger.Log blocked when queue was full")
	}

	if got := l.DroppedCount(); got != 8 {
		t.Fatalf("expected DroppedCount == 8 (10 logged - 2 buffered), got %d", got)
	}
}
