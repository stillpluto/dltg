package service

import (
	"container/list"
	"context"
	"sync"
	"time"
)

type cacheEntry struct {
	key       string
	result    SendResult
	expiresAt time.Time
}

type inFlight struct {
	done chan struct{}
	res  SendResult
	err  error
}

// IdempotencyStore 提供带 TTL、容量上限和并发同 key 合并的内存幂等缓存。
// 注意：仅缓存成功结果；失败结果不缓存，以便调用方在恢复后重试。
type IdempotencyStore struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	clock      Clock

	items    map[string]*list.Element
	order    *list.List
	inFlight map[string]*inFlight
}

// NewIdempotencyStore 创建幂等去重器。
func NewIdempotencyStore(ttl time.Duration, maxEntries int, clock Clock) *IdempotencyStore {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	if maxEntries <= 0 {
		maxEntries = 10000
	}
	if clock == nil {
		clock = realClock{}
	}
	return &IdempotencyStore{
		ttl:        ttl,
		maxEntries: maxEntries,
		clock:      clock,
		items:      make(map[string]*list.Element),
		order:      list.New(),
		inFlight:   make(map[string]*inFlight),
	}
}

// Run 根据 idempotency_key 执行或复用结果；key 为空时直接执行 fn。
func (s *IdempotencyStore) Run(ctx context.Context, key string, fn func(context.Context) (SendResult, error)) (SendResult, error) {
	if key == "" {
		return fn(ctx)
	}

	s.mu.Lock()
	now := s.clock.Now()
	s.evictExpiredLocked(now)

	if elem, ok := s.items[key]; ok {
		entry := elem.Value.(*cacheEntry)
		s.mu.Unlock()
		res := entry.result
		res.Deduplicated = true
		return res, nil
	}

	if flight, ok := s.inFlight[key]; ok {
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return SendResult{}, ctx.Err()
		case <-flight.done:
			if flight.err != nil {
				return SendResult{}, flight.err
			}
			res := flight.res
			res.Deduplicated = true
			return res, nil
		}
	}

	flight := &inFlight{done: make(chan struct{})}
	s.inFlight[key] = flight
	s.mu.Unlock()

	res, err := fn(ctx)

	s.mu.Lock()
	delete(s.inFlight, key)
	if err == nil {
		s.putLocked(key, res, s.clock.Now())
	}
	flight.res = res
	flight.err = err
	close(flight.done)
	s.mu.Unlock()

	return res, err
}

func (s *IdempotencyStore) putLocked(key string, res SendResult, now time.Time) {
	if elem, ok := s.items[key]; ok {
		entry := elem.Value.(*cacheEntry)
		entry.result = res
		entry.expiresAt = now.Add(s.ttl)
		s.order.MoveToBack(elem)
		return
	}
	for s.order.Len() >= s.maxEntries {
		front := s.order.Front()
		if front == nil {
			break
		}
		entry := front.Value.(*cacheEntry)
		delete(s.items, entry.key)
		s.order.Remove(front)
	}
	entry := &cacheEntry{
		key:       key,
		result:    res,
		expiresAt: now.Add(s.ttl),
	}
	elem := s.order.PushBack(entry)
	s.items[key] = elem
}

func (s *IdempotencyStore) evictExpiredLocked(now time.Time) {
	for {
		front := s.order.Front()
		if front == nil {
			return
		}
		entry := front.Value.(*cacheEntry)
		if now.Before(entry.expiresAt) {
			return
		}
		delete(s.items, entry.key)
		s.order.Remove(front)
	}
}
