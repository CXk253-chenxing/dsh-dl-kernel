package engine

import (
	"io"
	"time"
)

// DefaultIdleTimeout 是数据流"空闲"上限：超过这么久没读到任何数据就主动关掉连接，
// 让 Read 返回错误（随后由重试逻辑处理）。仅按"无数据"计时，不限制总传输时长。
const DefaultIdleTimeout = 45 * time.Second

// idleTimeoutReader 包装一个 ReadCloser，读数据时重置空闲计时器。
type idleTimeoutReader struct {
	r     io.ReadCloser
	idle  time.Duration
	timer *time.Timer
}

func newIdleTimeoutReader(r io.ReadCloser, idle time.Duration) *idleTimeoutReader {
	it := &idleTimeoutReader{r: r, idle: idle}
	it.timer = time.AfterFunc(idle, func() { _ = r.Close() })
	return it
}

func (it *idleTimeoutReader) Read(p []byte) (int, error) {
	n, err := it.r.Read(p)
	if n > 0 {
		it.timer.Reset(it.idle)
	}
	return n, err
}

func (it *idleTimeoutReader) Close() error {
	it.timer.Stop()
	return it.r.Close()
}
