package alertmanager

import (
	"sync"
	"testing"
	"time"
)

func TestFlushCounts_summary(t *testing.T) {
	cases := []struct {
		in   flushCounts
		want string
	}{
		{flushCounts{}, ""},
		{flushCounts{posted: 3, resolved: 7}, "AM: 3 held alerts posted, 7 resolved during maintenance"},
		{flushCounts{posted: 1}, "AM: 1 held alert posted, 0 resolved during maintenance"},
		{flushCounts{resolved: 2}, "AM: 0 held alerts posted, 2 resolved during maintenance"},
		{flushCounts{posted: 2, throttled: 4, failed: 1}, "AM: 2 held alerts posted, 0 resolved during maintenance, 4 throttled, 1 failed to post"},
	}
	for _, c := range cases {
		if got := c.in.summary(); got != c.want {
			t.Errorf("%+v: got %q, want %q", c.in, got, c.want)
		}
	}
}

func TestKeyedMutex_serializesOneKeyAndDropsIdleEntries(t *testing.T) {
	var k keyedMutex
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		inside  int
		maxSeen int
	)
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := k.lock("fp")
			mu.Lock()
			inside++
			if inside > maxSeen {
				maxSeen = inside
			}
			mu.Unlock()
			time.Sleep(100 * time.Microsecond)
			mu.Lock()
			inside--
			mu.Unlock()
			unlock()
		}()
	}
	wg.Wait()
	if maxSeen != 1 {
		t.Errorf("max holders of one key: got %d, want 1", maxSeen)
	}
	if len(k.locks) != 0 {
		t.Errorf("idle entries left: %d", len(k.locks))
	}
}

func TestKeyedMutex_distinctKeysDoNotBlock(t *testing.T) {
	var k keyedMutex
	unlockA := k.lock("a")
	done := make(chan struct{})
	go func() {
		unlockB := k.lock("b")
		unlockB()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("lock on key b blocked behind key a")
	}
	unlockA()
}

func TestHandler_heldWithNilGate(t *testing.T) {
	h := &Handler{now: time.Now}
	if h.held() {
		t.Error("nil gate must never hold")
	}
}
