package service

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

type dispatchJob struct {
	ctx  context.Context
	exec func(context.Context) (SendResult, error)
	done chan jobOutcome
	// cleanup 由任务在任意退出路径下清理临时资源（如媒体临时文件）。
	cleanup func()
}

type jobOutcome struct {
	res SendResult
	err error
}

// DispatcherOptions 配置 Dispatcher 行为。
type DispatcherOptions struct {
	IntervalSeconds int
	Burst           int
	QueueCapacity   int
	IdempotencyTTL  time.Duration
	MaxIdempotency  int
	Clock           Clock
}

// Dispatcher 将所有发往 Telegram 的请求串行化，统一执行幂等、限流、冷却与优雅排空。
type Dispatcher struct {
	sender Sender
	pacer  *Pacer
	idem   *IdempotencyStore
	clock  Clock

	mu       sync.Mutex
	closed   bool
	closing  bool
	queueCap int
	pending  atomic.Int64
	jobs     chan *dispatchJob
	wg       sync.WaitGroup
	workerCh chan struct{}
}

// NewDispatcher 创建并校验调度器，需调用 Start(ctx) 启动消费协程。
func NewDispatcher(sender Sender, opts DispatcherOptions) *Dispatcher {
	if opts.IntervalSeconds <= 0 {
		opts.IntervalSeconds = 2
	}
	if opts.Burst <= 0 {
		opts.Burst = 5
	}
	if opts.QueueCapacity <= 0 {
		opts.QueueCapacity = 32
	}
	if opts.IdempotencyTTL <= 0 {
		opts.IdempotencyTTL = 24 * time.Hour
	}
	if opts.MaxIdempotency <= 0 {
		opts.MaxIdempotency = 10000
	}
	if opts.Clock == nil {
		opts.Clock = realClock{}
	}

	return &Dispatcher{
		sender:   sender,
		pacer:    NewPacer(time.Duration(opts.IntervalSeconds)*time.Second, opts.Burst, opts.Clock),
		idem:     NewIdempotencyStore(opts.IdempotencyTTL, opts.MaxIdempotency, opts.Clock),
		clock:    opts.Clock,
		queueCap: opts.QueueCapacity,
		jobs:     make(chan *dispatchJob, opts.QueueCapacity),
		workerCh: make(chan struct{}),
	}
}

// Start 启动单个后台串行消费协程。
func (d *Dispatcher) Start(ctx context.Context) {
	go d.runWorker(ctx)
}

func (d *Dispatcher) runWorker(ctx context.Context) {
	defer close(d.workerCh)
	for {
		var job *dispatchJob
		select {
		case <-ctx.Done():
			d.drainOnCancel()
			return
		case j, ok := <-d.jobs:
			if !ok {
				return
			}
			job = j
		}
		d.processJob(ctx, job)
	}
}

func (d *Dispatcher) drainOnCancel() {
	for {
		select {
		case j, ok := <-d.jobs:
			if !ok || j == nil {
				return
			}
			d.pending.Add(-1)
			if j.cleanup != nil {
				j.cleanup()
			}
			j.done <- jobOutcome{err: NewUnavailableError("service is shutting down", context.Canceled)}
		default:
			return
		}
	}
}

func (d *Dispatcher) processJob(workerCtx context.Context, job *dispatchJob) {
	d.pending.Add(-1)
	runCleanup := func() {}
	if job.cleanup != nil {
		runCleanup = sync.OnceFunc(job.cleanup)
		defer runCleanup()
	}

	// 合并调用方 ctx 与服务关闭 ctx：任一取消即退出等待，但避免孤立泄漏。
	execCtx, cancel := context.WithCancel(workerCtx)
	defer cancel()
	stopWatch := context.AfterFunc(job.ctx, cancel)
	defer stopWatch()

	if execCtx.Err() != nil {
		runCleanup()
		job.done <- jobOutcome{err: mapContextErr(job.ctx, workerCtx)}
		return
	}

	if err := d.pacer.WaitTurn(execCtx); err != nil {
		var de *DomainError
		runCleanup()
		if errors.As(err, &de) {
			job.done <- jobOutcome{err: err}
			return
		}
		job.done <- jobOutcome{err: mapContextErr(job.ctx, workerCtx)}
		return
	}

	res, err := job.exec(execCtx)
	if err != nil {
		var de *DomainError
		if errors.As(err, &de) && de.Code == ErrRateLimited {
			sec := d.pacer.SetFloodWait(time.Duration(de.RetryAfterSeconds) * time.Second)
			de.RetryAfterSeconds = sec
		}
	}
	// 先确保临时文件等资源清理完成，再通知等待方结果已就绪
	runCleanup()
	job.done <- jobOutcome{res: res, err: err}
}

func mapContextErr(reqCtx, workerCtx context.Context) error {
	if reqCtx.Err() != nil {
		return NewUnavailableError("request canceled or timed out while waiting in queue", reqCtx.Err())
	}
	return NewUnavailableError("service is shutting down", workerCtx.Err())
}

// Shutdown 停止接收新请求并等待已入队请求在 ctx 超时前处理完毕。
func (d *Dispatcher) Shutdown(ctx context.Context) error {
	d.mu.Lock()
	if !d.closing {
		d.closing = true
		close(d.jobs)
		d.closed = true
	}
	d.mu.Unlock()

	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		<-d.workerCh
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// IsClosing 报告调度器是否已进入关闭状态（不再接收新请求）。
func (d *Dispatcher) IsClosing() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.closing
}

// Status 返回当前代理、锁定目标、队列与冷却状态。
func (d *Dispatcher) Status() StatusResponse {
	snap := d.sender.Status()
	retrySec, cooling := d.pacer.CheckCooldown()
	ok := snap.AuthStatus == AuthStateAuthenticated && snap.MTProtoConnected && !cooling
	return StatusResponse{
		OK:               ok,
		AuthStatus:       snap.AuthStatus,
		MTProtoConnected: snap.MTProtoConnected,
		Target:           snap.Target,
		Queue: QueueStatus{
			Pending:  int(d.pending.Load()),
			Capacity: d.queueCap,
		},
		RateLimit: RateLimitStatus{
			CoolingDown:       cooling,
			RetryAfterSeconds: retrySec,
		},
		LastError: snap.LastError,
	}
}

// SendText 校验状态、去重并入队发送文本消息。
func (d *Dispatcher) SendText(ctx context.Context, req SendTextRequest) (SendResult, error) {
	if err := d.preflight(); err != nil {
		return SendResult{}, err
	}
	return d.idem.Run(ctx, req.IdempotencyKey, func(execCtx context.Context) (SendResult, error) {
		return d.enqueue(execCtx, nil, func(runCtx context.Context) (SendResult, error) {
			return d.sender.SendText(runCtx, req)
		})
	})
}

// SendMedia 校验状态、去重并入队发送媒体文件，同时保证 TempPath 在所有分支下均被删除。
func (d *Dispatcher) SendMedia(ctx context.Context, req SendMediaRequest) (SendResult, error) {
	cleanup := func() {
		if req.TempPath != "" {
			_ = os.Remove(req.TempPath)
		}
	}

	if err := d.preflight(); err != nil {
		cleanup()
		return SendResult{}, err
	}

	var handedOff bool
	defer func() {
		if !handedOff {
			cleanup()
		}
	}()

	return d.idem.Run(ctx, req.IdempotencyKey, func(execCtx context.Context) (SendResult, error) {
		handedOff = true
		return d.enqueue(execCtx, cleanup, func(runCtx context.Context) (SendResult, error) {
			return d.sender.SendMedia(runCtx, req)
		})
	})
}

func (d *Dispatcher) preflight() error {
	snap := d.sender.Status()
	switch snap.AuthStatus {
	case AuthStateAuthRequired:
		return NewAuthRequiredError("telegram session requires re-authentication (run `dltg login`)", nil)
	case AuthStateTargetMismatch:
		return NewAuthRequiredError("pinned target user verification failed", nil)
	}
	if !snap.MTProtoConnected && snap.AuthStatus == AuthStateStarting {
		return NewUnavailableError("telegram client is connecting", nil)
	}
	if sec, cooling := d.pacer.CheckCooldown(); cooling {
		return NewRateLimitedError("telegram flood wait active", sec)
	}
	return nil
}

func (d *Dispatcher) enqueue(ctx context.Context, cleanup func(), exec func(context.Context) (SendResult, error)) (SendResult, error) {
	job := &dispatchJob{
		ctx:     ctx,
		exec:    exec,
		done:    make(chan jobOutcome, 1),
		cleanup: cleanup,
	}

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		if cleanup != nil {
			cleanup()
		}
		return SendResult{}, NewUnavailableError("service is shutting down", nil)
	}
	select {
	case d.jobs <- job:
		d.pending.Add(1)
		d.wg.Add(1)
		d.mu.Unlock()
	default:
		d.mu.Unlock()
		if cleanup != nil {
			cleanup()
		}
		return SendResult{}, NewRateLimitedError("send queue is full", 2)
	}
	defer d.wg.Done()

	select {
	case out := <-job.done:
		return out.res, out.err
	case <-ctx.Done():
		return SendResult{}, &DomainError{
			Code:       ErrTGUnavailable,
			HTTPStatus: http.StatusServiceUnavailable,
			Message:    "request canceled or timed out",
			Err:        ctx.Err(),
		}
	}
}
