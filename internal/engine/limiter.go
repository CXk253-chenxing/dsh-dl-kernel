package engine

import (
	"context"
	"sync"
	"time"
)

// Limiter 是令牌桶限速器；rate<=0 表示不限速。
// 容量取 max(rate/4, 64KiB) 以避免瞬时突发。
type Limiter struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

func NewLimiter(rate int64) *Limiter {
	l := &Limiter{}
	l.SetRate(rate)
	return l
}

func (l *Limiter) SetRate(rate int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rate = float64(rate)
	l.burst = l.rate / 4
	if l.burst < 64*1024 {
		l.burst = 64 * 1024
	}
	l.tokens = l.burst
	l.last = time.Now()
}

// Wait 阻塞直到可以发送 n 字节。
// 采用「预支 + 等待」：令牌允许暂时为负，按欠账时间睡眠，等价于漏桶排队，
// 多 goroutine 并发下不会互相重置令牌导致吞吐塌缩。
func (l *Limiter) Wait(ctx context.Context, n int64) error {
	if n <= 0 {
		return nil
	}
	for n > 0 {
		l.mu.Lock()
		rate := l.rate
		if rate <= 0 {
			l.mu.Unlock()
			return nil
		}
		chunk := n
		if chunk > int64(l.burst) {
			chunk = int64(l.burst)
		}
		now := time.Now()
		if l.last.IsZero() {
			l.last = now
		}
		l.tokens += now.Sub(l.last).Seconds() * rate
		if l.tokens > l.burst {
			l.tokens = l.burst
		}
		l.last = now
		l.tokens -= float64(chunk)
		debt := -l.tokens
		l.mu.Unlock()

		if debt > 0 {
			wait := time.Duration(debt / rate * float64(time.Second))
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		n -= chunk
	}
	return nil
}
