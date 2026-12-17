package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const userAgent = "dsh-dl/0.1 (+https://github.com/CXk253-chenxing/dsh-chunk-download)"

var httpClient = &http.Client{
	Transport: &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   64,
		MaxConnsPerHost:       0,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	},
}

type probeInfo struct {
	Total         int64
	SupportsRange bool
	ETag          string
	LastModified  string
	FileName      string
}

type httpStatusError struct {
	status     int
	retryAfter time.Duration
	msg        string
}

func (e *httpStatusError) Error() string {
	if e.msg != "" {
		return e.msg
	}
	return fmt.Sprintf("http status %d", e.status)
}

func retryable(format string, args ...any) error {
	return &retryableError{fmt.Errorf(format, args...)}
}

type retryableError struct{ err error }

func (e *retryableError) Error() string { return e.err.Error() }
func (e *retryableError) Unwrap() error { return e.err }

func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	var re *retryableError
	if errors.As(err, &re) {
		return true
	}
	var se *httpStatusError
	if errors.As(err, &se) {
		return se.status == 408 || se.status == 429 || se.status >= 500
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	// 网络类错误默认重试；context 取消不重试
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return true
}

func retryAfterOf(err error) time.Duration {
	var se *httpStatusError
	if errors.As(err, &se) {
		return se.retryAfter
	}
	return 0
}

func backoff(attempt int) time.Duration {
	d := 300 * time.Millisecond << attempt
	if d > 8*time.Second {
		d = 8 * time.Second
	}
	return d
}

// ---- probe ----

func (e *Engine) probe(ctx context.Context, rawURL string) (*probeInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", "bytes=0-0")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", userAgent)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	info := &probeInfo{
		ETag:         resp.Header.Get("ETag"),
		LastModified: resp.Header.Get("Last-Modified"),
		FileName:     filenameFromDisposition(resp.Header.Get("Content-Disposition")),
	}
	switch {
	case resp.StatusCode == http.StatusPartialContent:
		_, _, total, perr := ParseContentRange(resp.Header.Get("Content-Range"))
		if perr != nil {
			return nil, perr
		}
		info.SupportsRange = true
		info.Total = total
	case resp.StatusCode == http.StatusOK:
		info.SupportsRange = false
		info.Total = resp.ContentLength
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		// 可能是空文件，走单流
		info.SupportsRange = false
		info.Total = 0
	default:
		return nil, &httpStatusError{status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	return info, nil
}

func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func filenameFromDisposition(v string) string {
	if v == "" {
		return ""
	}
	// filename*=UTF-8''xxx 优先
	for _, part := range strings.Split(v, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(strings.ToLower(part), "filename*=") {
			val := strings.Trim(part[len("filename*="):], `"' `)
			if i := strings.Index(val, "''"); i >= 0 {
				if u, err := url.PathUnescape(val[i+2:]); err == nil {
					return sanitizeName(u)
				}
			}
		}
	}
	for _, part := range strings.Split(v, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(strings.ToLower(part), "filename=") {
			return sanitizeName(strings.Trim(part[len("filename="):], `" `))
		}
	}
	return ""
}

func sanitizeName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.TrimSpace(name)
	if name == "." || name == "/" || name == ".." || name == "" {
		return ""
	}
	return name
}

func nameFromURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err == nil {
		if n := sanitizeName(filepath.Base(u.Path)); n != "" && n != "." && n != "/" {
			return n
		}
	}
	return "download.bin"
}

// uniqueName 避免覆盖已有文件：a.zip → a (1).zip
func uniqueName(dir, name string) string {
	if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
		return name
	}
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 1; i < 1000; i++ {
		candidate := fmt.Sprintf("%s (%d)%s", base, i, ext)
		if _, err := os.Stat(filepath.Join(dir, candidate)); err != nil {
			return candidate
		}
	}
	return name
}

// ---- main download flow ----

func (e *Engine) download(ctx context.Context, ts *taskState) error {
	ts.mu.Lock()
	t := ts.task
	opts := t.Options
	ts.mu.Unlock()

	info, err := e.probe(ctx, t.URL)
	if err != nil {
		return err
	}

	ts.mu.Lock()
	// 校验远端是否变化（恢复场景）
	resumed := len(ts.task.Segments) > 0 && ts.task.Total > 0
	if resumed {
		changed := false
		if info.Total > 0 && ts.task.Total > 0 && info.Total != ts.task.Total {
			changed = true
		}
		if ts.task.ETag != "" && info.ETag != "" && ts.task.ETag != info.ETag {
			changed = true
		}
		if ts.task.LastModified != "" && info.LastModified != "" && ts.task.LastModified != info.LastModified {
			changed = true
		}
		if changed {
			ts.task.Segments = nil
			ts.done = 0
			resumed = false
		}
	}
	if ts.task.Name == "" {
		ts.task.Name = info.FileName
		if ts.task.Name == "" {
			ts.task.Name = nameFromURL(ts.task.URL)
		}
	}
	if !resumed {
		ts.task.Name = uniqueName(ts.task.Dir, ts.task.Name)
	}
	ts.task.Total = info.Total
	ts.task.ETag = info.ETag
	ts.task.LastModified = info.LastModified
	ts.task.SupportsRange = info.SupportsRange
	if info.SupportsRange && info.Total > 0 && len(ts.task.Segments) == 0 {
		ts.task.Segments = PlanSegments(info.Total, opts.Connections, opts.MinSegmentSize)
	}
	finalPath := filepath.Join(ts.task.Dir, ts.task.Name)
	partPath := finalPath + ".part"
	ts.task.Status = StatusDownloading
	ts.mu.Unlock()

	if err := os.MkdirAll(t.Options.Dir, 0o755); err != nil {
		return err
	}
	fh, err := os.OpenFile(partPath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer fh.Close()
	if ts.task.SupportsRange && ts.task.Total > 0 {
		_ = fh.Truncate(ts.task.Total)
	}

	// 进度与状态持久化
	stop := make(chan struct{})
	var tickerWG sync.WaitGroup
	tickerWG.Add(1)
	go func() {
		defer tickerWG.Done()
		tick := time.NewTicker(250 * time.Millisecond)
		save := time.NewTicker(time.Second)
		defer tick.Stop()
		defer save.Stop()
		var lastDone int64
		lastAt := time.Now()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				ts.mu.Lock()
				done := ts.done
				total := ts.task.Total
				ts.mu.Unlock()
				now := time.Now()
				speed := float64(done-lastDone) / now.Sub(lastAt).Seconds()
				lastDone, lastAt = done, now
				e.emitEvent(Event{Type: "progress", ID: ts.task.ID, Total: total, Done: done, Speed: speed})
			case <-save.C:
				e.saveState(ts)
			}
		}
	}()
	defer func() {
		close(stop)
		tickerWG.Wait()
	}()

	var dlErr error
	if ts.task.SupportsRange && ts.task.Total > 0 {
		dlErr = e.downloadSegmented(ctx, ts, fh, opts)
	} else {
		dlErr = e.downloadSingle(ctx, ts, fh)
	}
	if dlErr != nil {
		return dlErr
	}

	// 校验
	ts.mu.Lock()
	done := ts.done
	ts.mu.Unlock()
	_ = done
	if opts.SHA256 != "" {
		got, herr := fileSHA256(partPath)
		if herr != nil {
			return herr
		}
		if !strings.EqualFold(got, opts.SHA256) {
			return fmt.Errorf("sha256 mismatch: got %s want %s", got, opts.SHA256)
		}
		ok := true
		ts.mu.Lock()
		ts.task.Verified = &ok
		ts.mu.Unlock()
	}
	if err := fh.Sync(); err != nil {
		return err
	}
	if err := fh.Close(); err != nil {
		return err
	}
	if err := os.Rename(partPath, finalPath); err != nil {
		return err
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ---- segmented ----

func (e *Engine) downloadSegmented(ctx context.Context, ts *taskState, fh *os.File, opts Options) error {
	ts.mu.Lock()
	n := len(ts.task.Segments)
	url := ts.task.URL
	total := ts.task.Total
	ts.mu.Unlock()

	ctx2, cancel := context.WithCancel(ctx)
	defer cancel()

	var mu sync.Mutex
	var firstErr error
	var next int64 = -1
	var wg sync.WaitGroup

	workers := opts.Connections
	if workers > n {
		workers = n
	}
	if workers < 1 {
		workers = 1
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(atomic.AddInt64(&next, 1))
				if i >= n {
					return
				}
				if ctx2.Err() != nil {
					return
				}
				ts.mu.Lock()
				done := ts.task.Segments[i].Complete || ts.task.Segments[i].Done >= ts.task.Segments[i].End-ts.task.Segments[i].Begin+1
				ts.mu.Unlock()
				if done {
					continue
				}
				if err := e.downloadSegment(ctx2, ts, i, url, total, fh, opts); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
						cancel()
					}
					mu.Unlock()
					return
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// 确认所有段都完成
	ts.mu.Lock()
	for i := range ts.task.Segments {
		s := &ts.task.Segments[i]
		if !s.Complete && s.Done < s.End-s.Begin+1 {
			ts.mu.Unlock()
			return retryable("segment %d incomplete", i)
		}
	}
	ts.mu.Unlock()
	return nil
}

func (e *Engine) downloadSegment(ctx context.Context, ts *taskState, index int, url string, total int64, fh *os.File, opts Options) error {
	attempts := opts.Retries + 1
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := e.segmentOnce(ctx, ts, index, url, total, fh)
		if err == nil {
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isRetryable(err) {
			return err
		}
		wait := backoff(attempt)
		if ra := retryAfterOf(err); ra > wait {
			wait = ra
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	return lastErr
}

func (e *Engine) segmentOnce(ctx context.Context, ts *taskState, index int, rawURL string, total int64, fh *os.File) error {
	ts.mu.Lock()
	seg := ts.task.Segments[index]
	etag := ts.task.ETag
	ts.mu.Unlock()
	start := seg.Begin + seg.Done
	if start > seg.End {
		ts.mu.Lock()
		ts.task.Segments[index].Complete = true
		ts.mu.Unlock()
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, seg.End))
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", userAgent)
	if seg.Done > 0 && etag != "" {
		req.Header.Set("If-Range", etag)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return retryable("%v", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusPartialContent:
		gotStart, gotEnd, gotTotal, perr := ParseContentRange(resp.Header.Get("Content-Range"))
		if perr != nil {
			return retryable("%v", perr)
		}
		if verr := ValidateRange(start, seg.End, gotStart, gotEnd, gotTotal, total); verr != nil {
			// 远端在续传期间变了：丢弃该段进度重来
			if seg.Done > 0 && gotStart == 0 {
				ts.mu.Lock()
				s := &ts.task.Segments[index]
				ts.done -= s.Done
				s.Done = 0
				ts.mu.Unlock()
				return retryable("remote changed, restart segment: %v", verr)
			}
			return retryable("%v", verr)
		}
		return e.readSegment(ctx, ts, index, resp.Body, start, seg.End, fh)
	case http.StatusOK:
		if seg.Done > 0 {
			// If-Range 校验失败，服务器返回了完整内容：丢弃该段进度重来
			ts.mu.Lock()
			s := &ts.task.Segments[index]
			ts.done -= s.Done
			s.Done = 0
			ts.mu.Unlock()
			return retryable("validator mismatch (200), restart segment")
		}
		return retryable("server ignored Range")
	case http.StatusRequestedRangeNotSatisfiable:
		return retryable("range not satisfiable")
	default:
		return &httpStatusError{status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
}

func (e *Engine) readSegment(ctx context.Context, ts *taskState, index int, body io.Reader, pos, end int64, fh *os.File) error {
	buf := make([]byte, 64*1024)
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			if err := e.throttle(ctx, ts, int64(n)); err != nil {
				return err
			}
			if _, werr := fh.WriteAt(buf[:n], pos); werr != nil {
				return werr
			}
			pos += int64(n)
			ts.mu.Lock()
			ts.task.Segments[index].Done += int64(n)
			ts.done += int64(n)
			ts.mu.Unlock()
		}
		if rerr != nil {
			if rerr == io.EOF {
				if pos-1 == end {
					ts.mu.Lock()
					ts.task.Segments[index].Complete = true
					ts.mu.Unlock()
					return nil
				}
				return retryable("short read: got up to %d, want %d", pos-1, end)
			}
			return retryable("%v", rerr)
		}
	}
}

func (e *Engine) throttle(ctx context.Context, ts *taskState, n int64) error {
	if err := e.globalLim.Wait(ctx, n); err != nil {
		return err
	}
	if ts.limiter != nil {
		if err := ts.limiter.Wait(ctx, n); err != nil {
			return err
		}
	}
	return nil
}

// ---- single-stream fallback ----

func (e *Engine) downloadSingle(ctx context.Context, ts *taskState, fh *os.File) error {
	ts.mu.Lock()
	rawURL := ts.task.URL
	ts.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", userAgent)
	resp, err := httpClient.Do(req)
	if err != nil {
		return retryable("%v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &httpStatusError{status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	if resp.ContentLength > 0 {
		ts.mu.Lock()
		ts.task.Total = resp.ContentLength
		ts.mu.Unlock()
	}
	buf := make([]byte, 64*1024)
	pos := int64(0)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if err := e.throttle(ctx, ts, int64(n)); err != nil {
				return err
			}
			if _, werr := fh.WriteAt(buf[:n], pos); werr != nil {
				return werr
			}
			pos += int64(n)
			ts.mu.Lock()
			ts.done += int64(n)
			ts.mu.Unlock()
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return retryable("%v", rerr)
		}
	}
	ts.mu.Lock()
	if ts.task.Total == 0 {
		ts.task.Total = pos
	}
	ts.mu.Unlock()
	if ts.task.Total > 0 && pos != ts.task.Total {
		return retryable("incomplete: got %d want %d", pos, ts.task.Total)
	}
	return nil
}
