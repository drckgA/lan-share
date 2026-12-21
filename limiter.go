package main

import (
	"io"
	"sync"
	"time"
)

// Limiter 令牌桶限速器：rate 为每秒允许的字节数，0 表示不限速。
type Limiter struct {
	mu     sync.Mutex
	rate   int64
	tokens float64
	last   time.Time
}

func NewLimiter(rate int64) *Limiter {
	return &Limiter{rate: rate, tokens: float64(rate), last: time.Now()}
}

// Set 调整限速（字节/秒），0 表示不限速。
func (l *Limiter) Set(rate int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rate = rate
	l.tokens = float64(rate)
	l.last = time.Now()
}

// Take 在读取 n 字节后按桶余量睡眠，保证平均速率不超过上限。
func (l *Limiter) Take(n int) {
	if l == nil || l.rate <= 0 {
		return
	}
	l.mu.Lock()
	now := time.Now()
	elapsed := now.Sub(l.last).Seconds()
	l.tokens += elapsed * float64(l.rate)
	l.last = now
	if l.tokens > float64(l.rate) {
		l.tokens = float64(l.rate)
	}
	need := float64(n)
	if l.tokens < need {
		wait := (need - l.tokens) / float64(l.rate)
		l.mu.Unlock()
		time.Sleep(time.Duration(wait * float64(time.Second)))
		l.mu.Lock()
		now = time.Now()
		l.tokens += now.Sub(l.last).Seconds() * float64(l.rate)
		l.last = now
	}
	l.tokens -= need
	l.mu.Unlock()
}

// throttleReader 在读出数据时经过限速器节流。
type throttleReader struct {
	r io.Reader
	l *Limiter
}

func (t *throttleReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 && t.l != nil {
		t.l.Take(n)
	}
	return n, err
}

// limitedCopy 把 src 拷贝到 dst，读侧经过限速。
func limitedCopy(dst io.Writer, src io.Reader, l *Limiter) (int64, error) {
	return io.Copy(dst, &throttleReader{r: src, l: l})
}
