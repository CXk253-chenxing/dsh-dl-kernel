package engine

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type hlsKey struct {
	method string // AES-128 / NONE
	uri    string
	iv     []byte // nil = use sequence number
	key    []byte // fetched key bytes
}

type hlsSegment struct {
	uri       string
	key       *hlsKey
	byteRange string // "len@off"
	seq       int64
}

type hlsPlaylist struct {
	segments []hlsSegment
	initURI  string
	total    int64
}

func resolveURL(base, ref string) (string, error) {
	bu, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	ru, err := url.Parse(ref)
	if err != nil {
		return "", err
	}
	return bu.ResolveReference(ru).String(), nil
}

// fetchText 用任务 client/headers 拉取文本（m3u8/mpd）。
func (e *Engine) fetchText(ctx context.Context, raws string, opts Options, client *http.Client) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raws, nil)
	if err != nil {
		return "", "", err
	}
	applyHeaders(req, opts)
	resp, err := client.Do(req)
	if err != nil {
		return "", "", retryable("%v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", &httpStatusError{status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", "", retryable("%v", err)
	}
	return string(data), resp.Request.URL.String(), nil
}

// parseHLS 解析 m3u8（媒体清单）。master 由 resolveHLSVariant 处理。
func parseHLS(text string, baseURL string, seqBase int64) (*hlsPlaylist, error) {
	lines := strings.Split(text, "\n")
	pl := &hlsPlaylist{}
	var curKey *hlsKey
	var pendingDurations int
	seq := seqBase
	expectSegment := false
	var pendingByteRange string
	var pendingMap string

	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-KEY:") {
			attrs := parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-KEY:"))
			method := strings.ToUpper(attrs["METHOD"])
			k := &hlsKey{method: method}
			if uri := attrs["URI"]; uri != "" {
				u, err := resolveURL(baseURL, uri)
				if err != nil {
					return nil, fmt.Errorf("bad HLS key URI: %w", err)
				}
				k.uri = u
			}
			if iv := attrs["IV"]; iv != "" {
				iv = strings.TrimPrefix(strings.ToLower(iv), "0x")
				b, err := hex.DecodeString(iv)
				if err != nil || len(b) == 0 {
					return nil, fmt.Errorf("bad HLS IV %q", attrs["IV"])
				}
				if len(b) < 16 {
					pad := make([]byte, 16-len(b))
					b = append(pad, b...)
				}
				k.iv = b
			}
			curKey = k
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-MAP:") {
			attrs := parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			if uri := attrs["URI"]; uri != "" {
				u, err := resolveURL(baseURL, uri)
				if err != nil {
					return nil, fmt.Errorf("bad HLS map URI: %w", err)
				}
				pendingMap = u
			}
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-BYTERANGE:") {
			pendingByteRange = strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-BYTERANGE:"))
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:") {
			v := strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"))
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				seq = n
			}
			continue
		}
		if strings.HasPrefix(line, "#") {
			// 其它标签忽略；注意 EXT-X-STREAM-INF 说明是 master，应由上层处理
			continue
		}
		// 非注释行 = 分片 URI（前面可以有 EXTINF）
		u, err := resolveURL(baseURL, line)
		if err != nil {
			return nil, fmt.Errorf("bad segment URL %q: %w", line, err)
		}
		if pl.initURI == "" && pendingMap != "" {
			pl.initURI = pendingMap
		}
		seg := hlsSegment{uri: u, key: curKey, seq: seq, byteRange: pendingByteRange}
		pl.segments = append(pl.segments, seg)
		seq++
		pendingByteRange = ""
		pendingMap = ""
		expectSegment = false
		_ = pendingDurations
	}
	if len(pl.segments) == 0 {
		return nil, fmt.Errorf("HLS playlist has no segments")
	}
	_ = expectSegment
	return pl, nil
}

func parseHLSAttrs(s string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		i := strings.IndexByte(part, '=')
		if i < 0 {
			continue
		}
		k := strings.TrimSpace(part[:i])
		v := strings.TrimSpace(part[i+1:])
		v = strings.Trim(v, `"`)
		out[k] = v
	}
	return out
}

// resolveHLSVariant 若为 master playlist，选最高 BANDWIDTH 的 variant 并返回其 URL；否则返回空串。
func resolveHLSVariant(text, baseURL string, maxBW int64) (string, bool) {
	lines := strings.Split(text, "\n")
	type variant struct {
		u  string
		bw int64
	}
	var vs []variant
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			continue
		}
		attrs := parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
		bw, _ := strconv.ParseInt(attrs["BANDWIDTH"], 10, 64)
		for j := i + 1; j < len(lines); j++ {
			next := strings.TrimSpace(lines[j])
			if next == "" || strings.HasPrefix(next, "#") {
				continue
			}
			if u, err := resolveURL(baseURL, next); err == nil {
				vs = append(vs, variant{u: u, bw: bw})
			}
			break
		}
	}
	if len(vs) == 0 {
		return "", false
	}
	best := vs[0]
	for _, v := range vs[1:] {
		if maxBW > 0 {
			curOK, newOK := best.bw <= maxBW, v.bw <= maxBW
			switch {
			case newOK && !curOK:
				best = v
			case newOK && curOK && v.bw > best.bw:
				best = v
			case !newOK && !curOK && v.bw < best.bw:
				best = v
			}
		} else if v.bw > best.bw {
			best = v
		}
	}
	return best.u, true
}

func aesDecryptCBC(data, key, iv []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("AES-128 ciphertext length %d not a multiple of 16", len(data))
	}
	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, data)
	// PKCS#7 去填充
	if n := int(out[len(out)-1]); n > 0 && n <= aes.BlockSize && n <= len(out) {
		out = out[:len(out)-n]
	}
	return out, nil
}

func ivForSegment(k *hlsKey, seq int64) []byte {
	if len(k.iv) == 16 {
		return k.iv
	}
	iv := make([]byte, 16)
	binary.BigEndian.PutUint64(iv[8:], uint64(seq))
	return iv
}

// downloadHLS 下载 HLS 流（VOD）：选最高码率变体、AES-128 解密、分片并发、拼接成单文件。
func (e *Engine) downloadHLS(ctx context.Context, ts *taskState, opts Options) error {
	ts.mu.Lock()
	rawURL := ts.task.URL
	dir := ts.task.Dir
	name := ts.task.Name
	ts.mu.Unlock()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	client := e.clientFor(opts)
	ts.mu.Lock()
	ts.client = client
	ts.mu.Unlock()

	text, finalURL, err := e.fetchText(ctx, rawURL, opts, client)
	if err != nil {
		return err
	}
	if variant, isMaster := resolveHLSVariant(text, finalURL, opts.MaxBandwidth); isMaster {
		text, finalURL, err = e.fetchText(ctx, variant, opts, client)
		if err != nil {
			return err
		}
	}
	pl, err := parseHLS(text, finalURL, 0)
	if err != nil {
		return err
	}
	if name == "" {
		base := path.Base(finalURL)
		base = strings.TrimSuffix(base, path.Ext(base))
		if base == "" || base == "." || base == "/" {
			base = "video"
		}
		name = base + ".ts"
	}
	if !strings.Contains(text, "#EXT-X-ENDLIST") {
		// 直播：没有 ENDLIST → 轮询 playlist 增量下载
		return e.downloadHLSLive(ctx, ts, opts, client, text, finalURL, pl, dir, name)
	}
	finalPath := filepath.Join(dir, name)
	partPath := finalPath + ".part"
	ts.mu.Lock()
	ts.task.Name = name
	ts.task.Protocol = string(ProtocolHLS)
	ts.done = 0
	ts.mu.Unlock()

	keyCache := map[string][]byte{}

	// 并发下载到临时分片文件，再顺序拼接
	workDir, err := os.MkdirTemp(dir, ".hls-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workDir)

	entries := make([]struct {
		uri, key, rangeStr string
		keyRef             *hlsKey
		seq                int64
	}, 0, len(pl.segments)+1)
	segIdx := 0
	if pl.initURI != "" {
		entries = append(entries, struct {
			uri, key, rangeStr string
			keyRef             *hlsKey
			seq                int64
		}{uri: pl.initURI, keyRef: nil, seq: 0})
	}
	for _, s := range pl.segments {
		entries = append(entries, struct {
			uri, key, rangeStr string
			keyRef             *hlsKey
			seq                int64
		}{uri: s.uri, keyRef: s.key, rangeStr: s.byteRange, seq: s.seq})
	}

	stopProgress := e.startProgressTicker(ts)
	defer stopProgress()

	var next int64 = -1
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	conns := opts.Connections
	if conns < 1 {
		conns = 1
	}
	if conns > len(entries) {
		conns = len(entries)
	}
	for w := 0; w < conns; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(atomic.AddInt64(&next, 1))
				if i >= len(entries) {
					return
				}
				ent := entries[i]
				data, derr := e.hlsSegmentBytes(ctx, opts, client, keyCache, ent.uri, ent.keyRef, ent.seq, ent.rangeStr)
				if derr != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = derr
					}
					mu.Unlock()
					return
				}
				if terr := e.throttle(ctx, ts, int64(len(data))); terr != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = terr
					}
					mu.Unlock()
					return
				}
				if werr := os.WriteFile(filepath.Join(workDir, fmt.Sprintf("%06d.seg", i)), data, 0o644); werr != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = werr
					}
					mu.Unlock()
					return
				}
				ts.mu.Lock()
				ts.done += int64(len(data))
				ts.mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	_ = segIdx

	// 顺序拼接
	out, err := os.OpenFile(partPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	var total int64
	for i := 0; i < len(entries); i++ {
		segPath := filepath.Join(workDir, fmt.Sprintf("%06d.seg", i))
		f, oerr := os.Open(segPath)
		if oerr != nil {
			_ = out.Close()
			return oerr
		}
		n, cerr := io.Copy(out, f)
		_ = f.Close()
		if cerr != nil {
			_ = out.Close()
			return cerr
		}
		total += n
	}
	ts.mu.Lock()
	ts.task.Total = total
	ts.done = total
	ts.mu.Unlock()
	return e.finalizeFile(ts, out, opts, partPath, finalPath)
}

// hlsKeyBytes 取 AES-128 key（缓存）。
func (e *Engine) hlsKeyBytes(ctx context.Context, opts Options, client *http.Client, cache map[string][]byte, k *hlsKey) ([]byte, error) {
	if k == nil || k.method == "" || k.method == "NONE" {
		return nil, nil
	}
	if k.method != "AES-128" {
		return nil, fmt.Errorf("unsupported HLS key method %q", k.method)
	}
	if k.uri == "" {
		return nil, fmt.Errorf("HLS AES-128 key missing URI")
	}
	if b, ok := cache[k.uri]; ok {
		return b, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.uri, nil)
	if err != nil {
		return nil, err
	}
	applyHeaders(req, opts)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch HLS key: HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return nil, err
	}
	if len(b) != 16 {
		return nil, fmt.Errorf("HLS key length %d (want 16)", len(b))
	}
	cache[k.uri] = b
	return b, nil
}

// hlsSegmentBytes 下载并（如需要）解密一个 HLS 分片，带重试。
func (e *Engine) hlsSegmentBytes(ctx context.Context, opts Options, client *http.Client, keyCache map[string][]byte, uri string, key *hlsKey, seq int64, byteRange string) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt <= opts.Retries; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
		if rerr != nil {
			return nil, rerr
		}
		applyHeaders(req, opts)
		if byteRange != "" {
			parts := strings.SplitN(byteRange, "@", 2)
			ln, lerr := strconv.ParseInt(parts[0], 10, 64)
			if lerr == nil {
				start := int64(0)
				if len(parts) == 2 {
					if v, perr := strconv.ParseInt(parts[1], 10, 64); perr == nil {
						start = v
					}
				}
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, start+ln-1))
			}
		}
		resp, derr := client.Do(req)
		if derr != nil {
			lastErr = retryable("%v", derr)
		} else {
			body, berr := io.ReadAll(io.LimitReader(newIdleTimeoutReader(resp.Body, DefaultIdleTimeout), 512<<20))
			_ = resp.Body.Close()
			if berr != nil {
				lastErr = retryable("%v", berr)
			} else if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
				lastErr = &httpStatusError{status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
			} else {
				if key != nil && key.method == "AES-128" {
					kb, kerr := e.hlsKeyBytes(ctx, opts, client, keyCache, key)
					if kerr != nil {
						return nil, kerr
					}
					plain, aerr := aesDecryptCBC(body, kb, ivForSegment(key, seq))
					if aerr != nil {
						lastErr = retryable("%v", aerr)
					} else {
						return plain, nil
					}
				} else {
					return body, nil
				}
			}
		}
		if !isRetryable(lastErr) {
			return nil, lastErr
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff(attempt)):
		}
	}
	return nil, lastErr
}

// downloadHLSLive 处理没有 #EXT-X-ENDLIST 的直播流：轮询 playlist 增量下载（顺序写）。
func (e *Engine) downloadHLSLive(ctx context.Context, ts *taskState, opts Options, client *http.Client, text, playlistURL string, pl *hlsPlaylist, dir, name string) error {
	finalPath := filepath.Join(dir, name)
	partPath := finalPath + ".part"
	ts.mu.Lock()
	ts.task.Name = name
	ts.task.Protocol = string(ProtocolHLS)
	ts.done = 0
	ts.mu.Unlock()

	fh, err := os.OpenFile(partPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer fh.Close()

	stop := e.startProgressTicker(ts)
	defer stop()

	keyCache := map[string][]byte{}
	nextSeq := int64(0)
	if len(pl.segments) > 0 {
		nextSeq = pl.segments[0].seq
	}
	pos := int64(0)
	lastNew := time.Now()

	for {
		for _, seg := range pl.segments {
			if seg.seq < nextSeq {
				continue
			}
			data, derr := e.hlsSegmentBytes(ctx, opts, client, keyCache, seg.uri, seg.key, seg.seq, seg.byteRange)
			if derr != nil {
				return derr
			}
			if _, werr := fh.WriteAt(data, pos); werr != nil {
				return werr
			}
			pos += int64(len(data))
			ts.mu.Lock()
			ts.done = pos
			ts.mu.Unlock()
			nextSeq = seg.seq + 1
			lastNew = time.Now()
		}
		if strings.Contains(text, "#EXT-X-ENDLIST") {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(1500 * time.Millisecond):
		}
		nextText, nextURL, ferr := e.fetchText(ctx, playlistURL, opts, client)
		if ferr != nil {
			if time.Since(lastNew) > 60*time.Second {
				return ferr
			}
			continue
		}
		text = nextText
		newPl, perr := parseHLS(text, nextURL, 0)
		if perr != nil {
			if time.Since(lastNew) > 60*time.Second {
				return perr
			}
			continue
		}
		pl = newPl
		if time.Since(lastNew) > 120*time.Second {
			return fmt.Errorf("HLS live: no new segments for 120s")
		}
	}
	ts.mu.Lock()
	ts.task.Total = pos
	ts.done = pos
	ts.mu.Unlock()
	return e.finalizeFile(ts, fh, opts, partPath, finalPath)
}
