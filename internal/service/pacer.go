package service

import (
	"context"
	"math"
	"sync"
	"time"
)

// Pacer 管理令牌桶发送速率与 Telegram FLOOD_WAIT 冷却保护。
type Pacer struct {
	mu            sync.Mutex
	clock         Clock
	interval      time.Duration
	burst         int
	tokens        float64
	lastRefill    time.Time
	cooldownUntil time.Time
}

// NewPacer 创建速率与冷却控制器。
func NewPacer(interval time.Duration, burst int, clock Clock) *Pacer {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	if burst <= 0 {
		burst = 1
	}
	if clock == nil {
		clock = realClock{}
	}
	now := clock.Now()
	return &Pacer{
		clock:      clock,
		interval:   interval,
		burst:      burst,
		tokens:     float64(burst),
		lastRefill: now,
	}
}

// CheckCooldown 检查当前是否处于 Telegram FLOOD_WAIT 冷却期。
func (p *Pacer) CheckCooldown() (int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.clock.Now()
	if !now.Before(p.cooldownUntil) {
		return 0, false
	}
	rem := p.cooldownUntil.Sub(now)
	sec := int(math.Ceil(rem.Seconds()))
	if sec < 1 {
		sec = 1
	}
	return sec, true
}

// SetFloodWait 记录来自 Telegram 的 FLOOD_WAIT 冷却时间，并附带 1 秒安全余量。
func (p *Pacer) SetFloodWait(wait time.Duration) int {
	if wait < time.Second {
		wait = time.Second
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.clock.Now()
	target := now.Add(wait + time.Second)
	if target.After(p.cooldownUntil) {
		p.cooldownUntil = target
	}
	// 清空已攒令牌，冷却结束后平稳恢复而非瞬间突发
	p.tokens = 0
	p.lastRefill = p.cooldownUntil
	sec := int(math.Ceil(p.cooldownUntil.Sub(now).Seconds()))
	if sec < 1 {
		sec = 1
	}
	return sec
}

// WaitTurn 在执行一次发送前遵守令牌桶与冷却期；冷却期间直接拒绝，避免无效排队等待。
func (p *Pacer) WaitTurn(ctx context.Context) error {
	for {
		p.mu.Lock()
		now := p.clock.Now()
		if now.Before(p.cooldownUntil) {
			sec := int(math.Ceil(p.cooldownUntil.Sub(now).Seconds()))
			if sec < 1 {
				sec = 1
			}
			p.mu.Unlock()
			return NewRateLimitedError("telegram flood wait active", sec)
		}

		p.refillLocked(now)
		if p.tokens >= 1.0 {
			p.tokens -= 1.0
			p.mu.Unlock()
			return nil
		}

		needed := 1.0 - p.tokens
		wait := time.Duration(needed * float64(p.interval))
		if wait <= 0 {
			wait = time.Millisecond
		}
		p.mu.Unlock()

		if err := p.clock.SleepContext(ctx, wait); err != nil {
			return err
		}
	}
}

func (p *Pacer) refillLocked(now time.Time) {
	if !now.After(p.lastRefill) {
		return
	}
	elapsed := now.Sub(p.lastRefill)
	added := float64(elapsed) / float64(p.interval)
	p.tokens += added
	if p.tokens > float64(p.burst) {
		p.tokens = float64(p.burst)
	}
	p.lastRefill = now
}
