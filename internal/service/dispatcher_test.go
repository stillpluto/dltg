package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeSender struct {
	mu          sync.Mutex
	status      SenderStatusSnapshot
	sendTextFn  func(context.Context, SendTextRequest) (SendResult, error)
	sendMediaFn func(context.Context, SendMediaRequest) (SendResult, error)
	seq         atomic.Int32
}

func (f *fakeSender) Status() SenderStatusSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *fakeSender) setStatus(s SenderStatusSnapshot) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = s
}

func (f *fakeSender) SendText(ctx context.Context, req SendTextRequest) (SendResult, error) {
	if f.sendTextFn != nil {
		return f.sendTextFn(ctx, req)
	}
	id := int(f.seq.Add(1))
	return SendResult{MessageID: id, Date: 1700000000 + int64(id)}, nil
}

func (f *fakeSender) SendMedia(ctx context.Context, req SendMediaRequest) (SendResult, error) {
	if f.sendMediaFn != nil {
		return f.sendMediaFn(ctx, req)
	}
	id := int(f.seq.Add(1))
	return SendResult{MessageID: id, Date: 1700000000 + int64(id)}, nil
}

func readySnapshot() SenderStatusSnapshot {
	return SenderStatusSnapshot{
		AuthStatus:       AuthStateAuthenticated,
		MTProtoConnected: true,
		Target: TargetSummary{
			UserID:      12345,
			Username:    "alice",
			DisplayName: "Alice",
		},
	}
}

func TestDispatcherSerialOrderAndRateLimitCooldown(t *testing.T) {
	clk := newFakeClock(time.Unix(1700000000, 0))
	sender := &fakeSender{status: readySnapshot()}

	var mu sync.Mutex
	var texts []string
	var active atomic.Int32
	var maxConcurrent atomic.Int32
	var floodOnce atomic.Bool

	sender.sendTextFn = func(_ context.Context, req SendTextRequest) (SendResult, error) {
		cur := active.Add(1)
		defer active.Add(-1)
		for {
			prev := maxConcurrent.Load()
			if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
				break
			}
		}
		if req.Text == "trigger-flood" && floodOnce.CompareAndSwap(false, true) {
			return SendResult{}, NewRateLimitedError("FLOOD_WAIT_10", 10)
		}
		mu.Lock()
		texts = append(texts, req.Text)
		mu.Unlock()
		return SendResult{MessageID: len(texts), Date: clk.Now().Unix()}, nil
	}

	d := NewDispatcher(sender, DispatcherOptions{
		IntervalSeconds: 2,
		Burst:           2,
		QueueCapacity:   8,
		Clock:           clk,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.Start(ctx)

	// 前 2 条在 burst=2 内立即通过
	if _, err := d.SendText(ctx, SendTextRequest{Text: "m1"}); err != nil {
		t.Fatalf("m1 failed: %v", err)
	}
	if _, err := d.SendText(ctx, SendTextRequest{Text: "m2"}); err != nil {
		t.Fatalf("m2 failed: %v", err)
	}

	// 第 3 条令牌耗尽，需要等待 2s（通过 fakeClock 推进，无需 wall-clock sleep）
	doneM3 := make(chan error, 1)
	go func() {
		_, err := d.SendText(ctx, SendTextRequest{Text: "m3"})
		doneM3 <- err
	}()
	for clk.WaiterCount() == 0 {
		// 等待 pacer 挂到 fakeClock
		runtime.Gosched()
	}
	clk.Advance(2 * time.Second)
	if err := <-doneM3; err != nil {
		t.Fatalf("m3 failed after clock advance: %v", err)
	}

	if maxConcurrent.Load() != 1 {
		t.Fatalf("expected serial execution maxConcurrent=1, got %d", maxConcurrent.Load())
	}

	// 推进 4s 补满令牌后触发 FLOOD_WAIT_10
	clk.Advance(4 * time.Second)
	_, err := d.SendText(ctx, SendTextRequest{Text: "trigger-flood"})
	var de *DomainError
	if !errors.As(err, &de) || de.Code != ErrRateLimited || de.RetryAfterSeconds != 11 {
		t.Fatalf("expected 429 RATE_LIMITED with 11s (10+1), got %v", err)
	}

	// 冷却期内的新请求应立即返回 429，不阻塞也不进入 sender
	_, err = d.SendText(ctx, SendTextRequest{Text: "blocked-during-cooldown"})
	if !errors.As(err, &de) || de.Code != ErrRateLimited {
		t.Fatalf("expected immediate 429 during cooldown, got %v", err)
	}

	// 推进 12s 冷却结束并补充令牌，应恢复发送
	clk.Advance(13 * time.Second)
	if _, err := d.SendText(ctx, SendTextRequest{Text: "after-cooldown"}); err != nil {
		t.Fatalf("send after cooldown failed: %v", err)
	}
}

func TestDispatcherAuthRequiredAndMediaTempCleanup(t *testing.T) {
	clk := newFakeClock(time.Unix(1700000000, 0))
	sender := &fakeSender{status: readySnapshot()}
	d := NewDispatcher(sender, DispatcherOptions{
		IntervalSeconds: 1,
		Burst:           5,
		QueueCapacity:   1,
		Clock:           clk,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.Start(ctx)

	dir := t.TempDir()
	// 1) 成功发送后临时文件应被删除
	f1 := filepath.Join(dir, "ok.png")
	if err := os.WriteFile(f1, []byte("pngdata"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SendMedia(ctx, SendMediaRequest{TempPath: f1, Filename: "ok.png", Kind: MediaKindPhoto}); err != nil {
		t.Fatalf("SendMedia ok failed: %v", err)
	}
	if _, err := os.Stat(f1); !os.IsNotExist(err) {
		t.Fatalf("expected temp file %s to be removed after success", f1)
	}

	// 2) AUTH_REQUIRED 状态时直接拦截并清理临时文件
	sender.setStatus(SenderStatusSnapshot{AuthStatus: AuthStateAuthRequired})
	f2 := filepath.Join(dir, "rejected.png")
	if err := os.WriteFile(f2, []byte("pngdata"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := d.SendMedia(ctx, SendMediaRequest{TempPath: f2, Filename: "rejected.png", Kind: MediaKindPhoto})
	var de *DomainError
	if !errors.As(err, &de) || de.Code != ErrAuthRequired {
		t.Fatalf("expected AUTH_REQUIRED, got %v", err)
	}
	if _, err := os.Stat(f2); !os.IsNotExist(err) {
		t.Fatalf("expected temp file %s to be removed on auth_required", f2)
	}
}

func TestDispatcherGracefulShutdownDrainsInFlight(t *testing.T) {
	clk := newFakeClock(time.Unix(1700000000, 0))
	started := make(chan struct{})
	release := make(chan struct{})
	sender := &fakeSender{
		status: readySnapshot(),
		sendTextFn: func(_ context.Context, req SendTextRequest) (SendResult, error) {
			close(started)
			<-release
			return SendResult{MessageID: 77}, nil
		},
	}

	d := NewDispatcher(sender, DispatcherOptions{IntervalSeconds: 1, Burst: 5, QueueCapacity: 4, Clock: clk})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.Start(ctx)

	resCh := make(chan SendResult, 1)
	errCh := make(chan error, 1)
	go func() {
		r, e := d.SendText(context.Background(), SendTextRequest{Text: "inflight"})
		resCh <- r
		errCh <- e
	}()

	<-started
	shutDone := make(chan error, 1)
	go func() {
		shutDone <- d.Shutdown(context.Background())
	}()

	// 等待 Shutdown 进入关闭状态后，验证新请求被立即拒绝
	for !d.IsClosing() {
		runtime.Gosched()
	}
	if _, err := d.SendText(context.Background(), SendTextRequest{Text: "after-close"}); err == nil {
		t.Fatal("expected error when sending after shutdown started")
	}

	close(release)
	if err := <-shutDone; err != nil {
		t.Fatalf("Shutdown error: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("in-flight send failed: %v", err)
	}
	if res := <-resCh; res.MessageID != 77 {
		t.Fatalf("expected MessageID=77, got %+v", res)
	}
}
