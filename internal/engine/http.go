package engine

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const userAgent = "tts-kernel/0.1 (+https://github.com/CXk253-chenxing/dsh-chunk-download)"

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

const (
	stealThresholdSeconds = 3.0
	stealMinChunk         = int64(512 << 10)
	stealMinElapsed       = 2 * time.Second
)

// DefaultOverseasHosts 是 AutoProxy 模式下默认走代理的境外常见域名后缀。
var DefaultOverseasHosts = []string{
	"github.com", "githubusercontent.com", "githubassets.com", "ghproxy.com",
	"google.com", "googleapis.com", "gstatic.com", "googlevideo.com", "youtube.com",
	"npmjs.org", "npmjs.com", "yarnpkg.com", "pypi.org", "pythonhosted.org",
	"crates.io", "rustup.rs", "docker.io", "docker.com",
	"golang.org", "proxy.golang.org", "sum.golang.org", "goproxy.io",
	"cloudflare.com", "cdnjs.cloudflare.com", "jsdelivr.net", "unpkg.com",
	"huggingface.co", "cdn-lfs.huggingface.co", "openai.com", "anthropic.com",
	"sourceforge.net", "gitlab.com", "bitbucket.org", "stackoverflow.com",
	"wikipedia.org", "telegram.org", "discord.com", "mega.nz",
}

func hostMatchesAny(host string, suffixes []string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	for _, s := range suffixes {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" {
			continue
		}
		if h == s || strings.HasSuffix(h, "."+s) {
			return true
		}
	}
	return false
}

// clientFor 为任务构造 HTTP 客户端（支持代理）；无代理时复用全局客户端。
// AutoProxy=true 时：境外域名走代理、境内/其它直连（按 Config.OverseasHosts，未配置用默认列表）。
func (e *Engine) clientFor(opts Options) *http.Client {
	// HTTPMode: "h2" 强制 HTTP/2，其它（h1 / 空 / auto）走 HTTP/1.1。
	// 空/auto 时 download() 会先做一次 H1/H2 小样本测速再决定（见 pickHTTP2）。
	useH2 := opts.HTTP2
	switch opts.HTTPMode {
	case "h2":
		useH2 = true
	case "h1", "auto":
		useH2 = false
	}
	src := http1Transport
	if useH2 {
		src = httpClient.Transport.(*http.Transport)
	}
	if opts.Proxy == "" {
		if !useH2 {
			return &http.Client{Transport: src}
		}
		return httpClient
	}
	u, err := url.Parse(opts.Proxy)
	if err != nil {
		return &http.Client{Transport: src}
	}
	clone := src.Clone()
	if opts.AutoProxy {
		hosts := e.overseasHosts
		if len(hosts) == 0 {
			hosts = DefaultOverseasHosts
		}
		// 代理本身所在 host 永远直连，避免代理环回
		proxyHost := strings.ToLower(u.Hostname())
		clone.Proxy = func(req *http.Request) (*url.URL, error) {
			if req == nil || req.URL == nil {
				return nil, nil
			}
			host := strings.ToLower(req.URL.Hostname())
			if host == proxyHost || hostMatchesAny(host, []string{"localhost", "127.0.0.1"}) {
				return nil, nil
			}
			if hostMatchesAny(host, hosts) {
				return u, nil
			}
			return nil, nil
		}
	} else {
		clone.Proxy = http.ProxyURL(u)
	}
	return &http.Client{Transport: clone}
}

// applyHeaders 把任务级请求头/UA 应用到请求上；Range / If-Range / Accept-Encoding 由内核控制。
func applyHeaders(req *http.Request, opts Options) {
	ua := opts.UserAgent
	if ua == "" {
		ua = userAgent
	}
	req.Header.Set("User-Agent", ua)
	for k, v := range opts.Headers {
		lk := strings.ToLower(k)
		if lk == "range" || lk == "if-range" || lk == "accept-encoding" {
			continue
		}
		req.Header.Set(k, v)
	}
}

// http1Transport 与默认 transport 相同，但禁用 HTTP/2（用于对照/兼容某些 CDN）。
var http1Transport = func() *http.Transport {
	tr := httpClient.Transport.(*http.Transport).Clone()
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{}
	} else {
		tr.TLSClientConfig = tr.TLSClientConfig.Clone()
	}
	tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
	return tr
}()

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

func (e *Engine) probe(ctx context.Context, rawURL string, opts Options, client *http.Client) (*probeInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", "bytes=0-0")
	req.Header.Set("Accept-Encoding", "identity")
	applyHeaders(req, opts)
	resp, err := client.Do(req)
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
	name = strings.TrimRight(name, ". ")
	if name == "." || name == "/" || name == ".." || name == "" {
		return ""
	}
	for _, r := range name {
		if r < 32 || strings.ContainsRune(`<>:"|?*`, r) {
			return ""
		}
	}
	// Windows 保留设备名（含带扩展名的 CON.txt 等）
	stem := strings.ToUpper(name)
	if i := strings.IndexByte(stem, '.'); i >= 0 {
		stem = stem[:i]
	}
	switch stem {
	case "CON", "PRN", "AUX", "NUL":
		return ""
	}
	if len(stem) == 4 && (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) {
		if c := stem[3]; c >= '1' && c <= '9' {
			return ""
		}
	}
	if len(name) > 255 {
		name = name[len(name)-255:]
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

	switch proto := DetectProtocol(t.URL); proto {
	case ProtocolFTP, ProtocolFTPS:
		return e.downloadFTP(ctx, ts, opts)
	case ProtocolSFTP:
		return e.downloadSFTP(ctx, ts, opts)
	case ProtocolHLS:
		return e.downloadHLS(ctx, ts, opts)
	case ProtocolDASH:
		return e.downloadDASH(ctx, ts, opts)
	case ProtocolTorrent, ProtocolMagnet:
		return e.downloadTorrent(ctx, ts, opts)
	case ProtocolED2K:
		return e.downloadED2K(ctx, ts, opts)
	}

	client := e.clientFor(opts)
	ts.mu.Lock()
	ts.client = client
	ts.mu.Unlock()
	proto := DetectProtocol(t.URL)
	ts.mu.Lock()
	ts.task.Protocol = string(proto)
	ts.mu.Unlock()
	primaryURL := t.URL
	info, err := e.ProbeURL(ctx, primaryURL, opts, client)
	if err != nil {
		// 主源不可用（例如 Metalink 里排第一的链接已失效）：从镜像里挑一个能用的
		for _, m := range opts.Mirrors {
			if mi, merr := e.probe(ctx, m, opts, client); merr == nil {
				info, err, primaryURL = mi, nil, m
				break
			}
		}
		if err != nil {
			return err
		}
	}

	// 多源镜像：只保留「支持 Range 且总长一致」的；AutoMirror 时按前缀生成候选
	candidates := append([]string{}, opts.Mirrors...)
	if opts.AutoMirror {
		for _, prefix := range e.mirrorPrefixes {
			candidates = append(candidates, strings.TrimRight(prefix, "/")+"/"+primaryURL)
		}
	}
	type mirrorProbe struct {
		url string
		lat time.Duration
	}
	var validMirrors []mirrorProbe
	for _, m := range candidates {
		m = strings.TrimSpace(m)
		if m == "" || m == primaryURL {
			continue
		}
		start := time.Now()
		mi, merr := e.probe(ctx, m, opts, client)
		lat := time.Since(start)
		if merr != nil {
			continue
		}
		if !mi.SupportsRange {
			continue
		}
		if info.Total > 0 && mi.Total > 0 && mi.Total != info.Total {
			continue
		}
		validMirrors = append(validMirrors, mirrorProbe{url: m, lat: lat})
	}
	// 实测延迟排序，快的镜像优先
	sort.SliceStable(validMirrors, func(i, j int) bool { return validMirrors[i].lat < validMirrors[j].lat })
	mirrors := make([]string, 0, len(validMirrors))
	for _, v := range validMirrors {
		mirrors = append(mirrors, v.url)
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
		ts.task.Segments = nil
		ts.done = 0
		ts.task.Name = e.reserveName(ts)
	}
	ts.task.Total = info.Total
	ts.task.ETag = info.ETag
	ts.task.LastModified = info.LastModified
	ts.task.SupportsRange = info.SupportsRange
	ts.task.URL = primaryURL
	ts.task.Mirrors = mirrors
	if info.SupportsRange && info.Total > 0 && len(ts.task.Segments) == 0 {
		ts.task.Segments = PlanSegments(info.Total, opts.Connections, opts.MinSegmentSize)
	}
	finalPath := filepath.Join(ts.task.Dir, ts.task.Name)
	partPath := finalPath + ".part"
	ts.task.Status = StatusDownloading
	ts.mu.Unlock()

	// HTTP(S)：未显式指定协议时，用对端小样本测速在 HTTP/1.1 与 HTTP/2 之间自动选。
	// 不同 CDN 的限速策略差异极大（例如 Aliyun 对 H1 限到 ~100KB/s、npmmirror 对 H2 限速）。
	if (proto == ProtocolHTTP || proto == ProtocolHTTPS) && opts.HTTPMode == "" && !opts.HTTP2 && ts.task.Total >= 1<<20 {
		chosen := "h1"
		if e.pickHTTP2(ctx, ts, opts, ts.task.Total) {
			chosen = "h2"
		}
		opts.HTTPMode = chosen
		client = e.clientFor(opts)
		ts.mu.Lock()
		ts.client = client
		ts.task.Options.HTTPMode = chosen
		ts.mu.Unlock()
	}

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
	ts.mu.Lock()
	wasResumed := len(ts.task.Segments) > 0 && ts.task.Total > 0
	ts.mu.Unlock()
	if wasResumed {
		e.validateResume(ts, fh, opts)
	}

	stopProgress := e.startProgressTicker(ts)
	defer stopProgress()

	var dlErr error
	if ts.task.SupportsRange && ts.task.Total > 0 {
		dlErr = e.downloadSegmented(ctx, ts, fh, opts)
	} else {
		dlErr = e.downloadSingle(ctx, ts, fh)
	}
	if dlErr != nil {
		return dlErr
	}

	return e.finalizeFile(ts, fh, opts, partPath, finalPath)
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

// pickHTTP2 用同一 URL 的最后一段小样本分别走 HTTP/1.1 与 HTTP/2 测速，决定下载用哪个协议。
// 只有 H2 明显更快（>1.1x）才选 H2；两只都失败时回退 H1。
func (e *Engine) pickHTTP2(ctx context.Context, ts *taskState, opts Options, total int64) bool {
	sample := int64(256 << 10)
	if total/8 < sample {
		sample = total / 8
	}
	if sample < 64<<10 {
		sample = 64 << 10
	}
	if sample > total {
		sample = total
	}
	start := total - sample
	try := func(mode string) (float64, bool) {
		o := opts
		o.HTTPMode = mode
		c := e.clientFor(o)
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		req, rerr := http.NewRequestWithContext(rctx, http.MethodGet, ts.task.URL, nil)
		if rerr != nil {
			return 0, false
		}
		applyHeaders(req, o)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, total-1))
		t0 := time.Now()
		resp, derr := c.Do(req)
		if derr != nil {
			return 0, false
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
			return 0, false
		}
		n, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, sample))
		el := time.Since(t0).Seconds()
		if int64(n) < sample*3/4 || el <= 0 {
			return 0, false
		}
		return float64(n) / el, true
	}
	var wg sync.WaitGroup
	var s1, s2 float64
	var ok1, ok2 bool
	wg.Add(2)
	go func() { defer wg.Done(); s1, ok1 = try("h1") }()
	go func() { defer wg.Done(); s2, ok2 = try("h2") }()
	wg.Wait()
	if os.Getenv("TTS_DEBUG") != "" || os.Getenv("DSH_DL_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "[pickHTTP2] h1 ok=%v %.1f B/s | h2 ok=%v %.1f B/s\n", ok1, s1, ok2, s2)
	}
	switch {
	case ok1 && ok2:
		return s2 > s1*1.1
	case ok2:
		return true
	default:
		return false
	}
}

// ---- segmented ----

func (e *Engine) downloadSegmented(ctx context.Context, ts *taskState, fh *os.File, opts Options) error {
	ts.mu.Lock()
	n := len(ts.task.Segments)
	url := ts.task.URL
	total := ts.task.Total
	sources := []string{url}
	for _, m := range ts.task.Mirrors {
		if m != "" && m != url {
			sources = append(sources, m)
		}
	}
	for i := range ts.task.Segments {
		ts.task.Segments[i].worker = -1
	}
	ts.mu.Unlock()
	if n == 0 {
		return nil
	}

	ctx2, cancel := context.WithCancel(ctx)
	defer cancel()

	expCh := make(chan struct{}, 1)
	ts.mu.Lock()
	ts.expand = expCh
	ts.mu.Unlock()

	var mu sync.Mutex
	var firstErr error
	fail := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		mu.Unlock()
	}

	target := opts.Connections
	if target < 1 {
		target = 1
	}
	if e.hostLimit > 0 && target > e.hostLimit {
		target = e.hostLimit
	}

	var workerSeq int64
	var wg sync.WaitGroup

	worker := func() {
		defer wg.Done()
		id := int(atomic.AddInt64(&workerSeq, 1))
		for {
			if ctx2.Err() != nil {
				return
			}
			idx, ok := e.claimSegment(ts, id)
			if !ok {
				idx, ok = e.stealSegment(ts, id)
				if !ok {
					return
				}
			}
			err := e.downloadSegment(ctx2, ts, idx, sources, total, fh, opts)
			ts.mu.Lock()
			ts.task.Segments[idx].worker = -1
			ts.mu.Unlock()
			if err != nil {
				if ctx2.Err() != nil {
					return
				}
				fail(err)
				return
			}
		}
	}

	// 慢启动：min(target,4) 个起步；收到首包立即翻倍，另有 300ms 兜底翻倍；上限 target；429 后暂停扩张 10s。
	var launched int32
	spawn := func() {
		atomic.AddInt32(&launched, 1)
		wg.Add(1)
		go worker()
	}
	for i := 0; i < target; i++ {
		spawn()
	}
	stopExpand := make(chan struct{})
	go func() {
		ticker := time.NewTicker(300 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx2.Done():
				return
			case <-stopExpand:
				return
			case <-expCh:
			case <-ticker.C:
			}
			cur := int(atomic.LoadInt32(&launched))
			if cur >= target {
				return
			}
			ts.mu.Lock()
			until := ts.expandUntil
			ts.mu.Unlock()
			if time.Now().Before(until) {
				continue
			}
			batch := cur
			if batch < 1 {
				batch = 1
			}
			if cur+batch > target {
				batch = target - cur
			}
			for i := 0; i < batch; i++ {
				spawn()
			}
		}
	}()

	wg.Wait()
	close(stopExpand)

	if err := ctx.Err(); err != nil {
		return err
	}
	mu.Lock()
	ferr := firstErr
	mu.Unlock()
	if ferr != nil {
		return ferr
	}

	ts.mu.Lock()
	defer ts.mu.Unlock()
	for i := range ts.task.Segments {
		seg := &ts.task.Segments[i]
		if !seg.Complete && seg.Done < seg.SegmentTotal() {
			return retryable("segment %d incomplete", i)
		}
	}
	return nil
}

// claimSegment 领取一个尚未被任何 worker 认领的分片。
func (e *Engine) claimSegment(ts *taskState, id int) (int, bool) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for i := range ts.task.Segments {
		seg := &ts.task.Segments[i]
		if seg.Complete || seg.worker >= 0 || seg.Done >= seg.SegmentTotal() {
			continue
		}
		seg.worker = id
		seg.startedAt = time.Now()
		seg.startDone = seg.Done
		return i, true
	}
	return -1, false
}

// stealSegment 工作窃取：从「预计还要下载 > 3s」的最慢连接手里抢走一半剩余量。
func (e *Engine) stealSegment(ts *taskState, helper int) (int, bool) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	now := time.Now()
	best := -1
	var bestRemain int64
	for i := range ts.task.Segments {
		seg := &ts.task.Segments[i]
		if seg.Complete || seg.worker < 0 {
			continue
		}
		remain := seg.Remain()
		if remain < stealMinChunk {
			continue
		}
		elapsed := now.Sub(seg.startedAt)
		if elapsed < stealMinElapsed || seg.startedAt.IsZero() {
			continue
		}
		got := float64(seg.Done - seg.startDone)
		rate := got / elapsed.Seconds()
		est := math.Inf(1)
		if rate > 0 {
			est = float64(remain) / rate
		}
		if est > stealThresholdSeconds && remain > bestRemain {
			best = i
			bestRemain = remain
		}
	}
	if best < 0 {
		return -1, false
	}
	seg := &ts.task.Segments[best]
	oldEnd := seg.End
	steal := bestRemain / 2
	split := oldEnd - steal + 1
	seg.End = split - 1
	ts.task.Segments = append(ts.task.Segments, Segment{
		Begin: split, End: oldEnd, worker: helper, startedAt: now, startDone: 0,
	})
	return len(ts.task.Segments) - 1, true
}

func (e *Engine) downloadSegment(ctx context.Context, ts *taskState, index int, sources []string, total int64, fh *os.File, opts Options) error {
	if len(sources) == 0 {
		return fmt.Errorf("no sources")
	}
	attempts := opts.Retries + 1
	if attempts < len(sources) {
		attempts = len(sources)
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		src := sources[attempt%len(sources)]
		primary := attempt%len(sources) == 0
		err := e.segmentOnce(ctx, ts, index, src, total, fh, primary)
		if err == nil {
			if opts.VerifyResume {
				e.recordSegmentHash(ts, index, fh)
			}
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

func (e *Engine) segmentOnce(ctx context.Context, ts *taskState, index int, rawURL string, total int64, fh *os.File, primary bool) error {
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
	ts.mu.Lock()
	opts := ts.task.Options
	client := ts.client
	if client == nil {
		client = httpClient
	}
	ts.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, seg.End))
	req.Header.Set("Accept-Encoding", "identity")
	applyHeaders(req, opts)
	if primary && seg.Done > 0 && etag != "" {
		req.Header.Set("If-Range", etag)
	}
	release := e.acquireHostSlot(req.URL.Host)
	defer release()
	resp, err := client.Do(req)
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
		return e.readSegment(ctx, ts, index, newIdleTimeoutReader(resp.Body, DefaultIdleTimeout), start, seg.End, fh)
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
	case http.StatusTooManyRequests:
		ts.mu.Lock()
		ts.expandUntil = time.Now().Add(10 * time.Second)
		ts.mu.Unlock()
		return &httpStatusError{status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	default:
		return &httpStatusError{status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
}

func (e *Engine) readSegment(ctx context.Context, ts *taskState, index int, body io.Reader, pos, end int64, fh *os.File) error {
	buf := make([]byte, 64*1024)
	notified := false
	for {
		ts.mu.Lock()
		curEnd := ts.task.Segments[index].End
		ts.mu.Unlock()
		if pos-1 >= curEnd {
			ts.mu.Lock()
			ts.task.Segments[index].Complete = true
			ts.mu.Unlock()
			return nil
		}
		n, rerr := body.Read(buf)
		if n > 0 {
			// 可能已被窃取：只写到当前 End 为止
			limit := curEnd - pos + 1
			if limit <= 0 {
				ts.mu.Lock()
				ts.task.Segments[index].Complete = true
				ts.mu.Unlock()
				return nil
			}
			if int64(n) > limit {
				n = int(limit)
			}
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
			if !notified && ts.expand != nil {
				notified = true
				select {
				case ts.expand <- struct{}{}:
				default:
				}
			}
			ts.mu.Unlock()
			if pos-1 >= curEnd {
				ts.mu.Lock()
				ts.task.Segments[index].Complete = true
				ts.mu.Unlock()
				return nil
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				ts.mu.Lock()
				ce := ts.task.Segments[index].End
				ts.mu.Unlock()
				if pos-1 == ce {
					ts.mu.Lock()
					ts.task.Segments[index].Complete = true
					ts.mu.Unlock()
					return nil
				}
				return retryable("short read: got up to %d, want %d", pos-1, ce)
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
	ts.mu.Lock()
	opts := ts.task.Options
	client := ts.client
	if client == nil {
		client = httpClient
	}
	ts.mu.Unlock()
	ts.mu.Lock()
	ts.done = 0
	ts.mu.Unlock()
	_ = fh.Truncate(0)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept-Encoding", "identity")
	applyHeaders(req, opts)
	resp, err := client.Do(req)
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

// hashRange 对 fh 的 [begin, end] 区间做 SHA-256。
func hashRange(fh *os.File, begin, end int64) (string, error) {
	if end < begin {
		return "", nil
	}
	h := sha256.New()
	sr := io.NewSectionReader(fh, begin, end-begin+1)
	if _, err := io.Copy(h, sr); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// validateResume 续传前校验：part 文件完整性、分段边界、可选的逐段 hash 校验。
func (e *Engine) validateResume(ts *taskState, fh *os.File, opts Options) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if len(ts.task.Segments) == 0 {
		return
	}
	if fi, err := fh.Stat(); err == nil && ts.task.Total > 0 && fi.Size() < ts.task.Total {
		// .part 被截断/丢失：旧进度不可信，整体重下
		ts.task.Segments = PlanSegments(ts.task.Total, ts.task.Options.Connections, ts.task.Options.MinSegmentSize)
		ts.done = 0
		return
	}
	var sum int64
	for i := range ts.task.Segments {
		seg := &ts.task.Segments[i]
		if seg.Done < 0 {
			seg.Done = 0
		}
		if seg.Done > seg.SegmentTotal() {
			seg.Done = seg.SegmentTotal()
		}
		if seg.Done == seg.SegmentTotal() {
			seg.Complete = true
		}
		sum += seg.Done
	}
	ts.done = sum
	if !opts.VerifyResume {
		return
	}
	for i := range ts.task.Segments {
		seg := &ts.task.Segments[i]
		if !seg.Complete || seg.Hash == "" {
			continue
		}
		got, err := hashRange(fh, seg.Begin, seg.End)
		if err != nil || !strings.EqualFold(got, seg.Hash) {
			// 段数据被破坏：只重下这一段
			ts.done -= seg.Done
			seg.Done = 0
			seg.Complete = false
			seg.Hash = ""
		}
	}
}

// recordSegmentHash 在段下载完成后记录其 SHA-256（VerifyResume 开启时）。
func (e *Engine) recordSegmentHash(ts *taskState, index int, fh *os.File) {
	ts.mu.Lock()
	seg := ts.task.Segments[index]
	ts.mu.Unlock()
	h, err := hashRange(fh, seg.Begin, seg.End)
	if err != nil {
		return
	}
	ts.mu.Lock()
	ts.task.Segments[index].Hash = h
	ts.mu.Unlock()
}

// startProgressTicker 启动进度事件与状态持久化节拍；返回停止函数（会等待 goroutine 退出）。
func (e *Engine) startProgressTicker(ts *taskState) func() {
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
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
	var once sync.Once
	return func() { once.Do(func() { close(stop); wg.Wait() }) }
}

// finalizeFile 校验（可选）→ fsync → 关闭 → 原子改名。
func (e *Engine) finalizeFile(ts *taskState, fh *os.File, opts Options, partPath, finalPath string) error {
	rawChecksum := strings.TrimSpace(opts.Checksum)
	if rawChecksum == "" && opts.SHA256 != "" {
		rawChecksum = "sha256:" + opts.SHA256
	}
	if rawChecksum != "" {
		spec, perr := parseChecksum(rawChecksum)
		if perr != nil {
			return perr
		}
		if verr := verifyChecksum(partPath, spec); verr != nil {
			return verr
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
	return os.Rename(partPath, finalPath)
}
