package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []*fakeWaiter
}

type fakeWaiter struct {
	until time.Time
	ch    chan struct{}
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	remaining := c.waiters[:0]
	var fire []*fakeWaiter
	for _, w := range c.waiters {
		if !now.Before(w.until) {
			fire = append(fire, w)
		} else {
			remaining = append(remaining, w)
		}
	}
	c.waiters = remaining
	c.mu.Unlock()

	for _, w := range fire {
		close(w.ch)
	}
}

func (c *fakeClock) WaiterCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters)
}

func (c *fakeClock) SleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	c.mu.Lock()
	until := c.now.Add(d)
	if !c.now.Before(until) {
		c.mu.Unlock()
		return nil
	}
	w := &fakeWaiter{until: until, ch: make(chan struct{})}
	c.waiters = append(c.waiters, w)
	c.mu.Unlock()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.ch:
		return nil
	}
}

func TestIdempotencyStoreSuccessFailAndTTL(t *testing.T) {
	clk := newFakeClock(time.Unix(1700000000, 0))
	store := NewIdempotencyStore(10*time.Second, 2, clk)

	var calls atomic.Int32
	// 首次失败：不应缓存
	_, err := store.Run(context.Background(), "k1", func(context.Context) (SendResult, error) {
		calls.Add(1)
		return SendResult{}, errors.New("temporary error")
	})
	if err == nil {
		t.Fatal("expected error")
	}

	// 重试相同 key：应重新执行并成功
	res, err := store.Run(context.Background(), "k1", func(context.Context) (SendResult, error) {
		calls.Add(1)
		return SendResult{MessageID: 101, Date: 1000}, nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.MessageID != 101 || res.Deduplicated {
		t.Fatalf("unexpected first success result: %+v", res)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 calls, got %d", calls.Load())
	}

	// TTL 内再次请求：命中缓存且不再调用 fn
	res2, err := store.Run(context.Background(), "k1", func(context.Context) (SendResult, error) {
		calls.Add(1)
		return SendResult{MessageID: 999}, nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res2.Deduplicated || res2.MessageID != 101 || calls.Load() != 2 {
		t.Fatalf("expected deduplicated cached result, got %+v calls=%d", res2, calls.Load())
	}

	// 推进超过 TTL 后失效
	clk.Advance(11 * time.Second)
	res3, err := store.Run(context.Background(), "k1", func(context.Context) (SendResult, error) {
		calls.Add(1)
		return SendResult{MessageID: 202}, nil
	})
	if err != nil || res3.Deduplicated || res3.MessageID != 202 || calls.Load() != 3 {
		t.Fatalf("expected fresh call after TTL, got %+v err=%v calls=%d", res3, err, calls.Load())
	}
}

func TestIdempotencyStoreCoalescesInFlight(t *testing.T) {
	clk := newFakeClock(time.Unix(1700000000, 0))
	store := NewIdempotencyStore(time.Minute, 100, clk)

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	var wg sync.WaitGroup
	wg.Add(2)

	var r1, r2 SendResult
	var e1, e2 error

	go func() {
		defer wg.Done()
		r1, e1 = store.Run(context.Background(), "same-key", func(context.Context) (SendResult, error) {
			calls.Add(1)
			close(started)
			<-release
			return SendResult{MessageID: 55, Date: 1234}, nil
		})
	}()

	<-started
	go func() {
		defer wg.Done()
		r2, e2 = store.Run(context.Background(), "same-key", func(context.Context) (SendResult, error) {
			calls.Add(1)
			return SendResult{MessageID: 66}, nil
		})
	}()

	// 给第二个协程进入等待 inFlight 的机会（用短暂轮询 store.mu 内部状态确定性等待）
	for {
		store.mu.Lock()
		n := len(store.inFlight)
		store.mu.Unlock()
		if n == 1 {
			break
		}
	}
	// 确认第二个调用在阻塞等待（无法用内部字段区分 waiter 数，但只要 release 后两方都收到同一个 55 且 calls==1 即成立）
	close(release)
	wg.Wait()

	if e1 != nil || e2 != nil {
		t.Fatalf("unexpected errors: %v / %v", e1, e2)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected single execution, got %d", calls.Load())
	}
	if r1.MessageID != 55 || r2.MessageID != 55 {
		t.Fatalf("expected both results MessageID=55, got r1=%+v r2=%+v", r1, r2)
	}
	if r1.Deduplicated || !r2.Deduplicated {
		t.Fatalf("expected r1.Deduplicated=false and r2.Deduplicated=true, got r1=%+v r2=%+v", r1, r2)
	}
}
