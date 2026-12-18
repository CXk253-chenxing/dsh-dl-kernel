package engine

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type mpdDoc struct {
	XMLName  xml.Name    `xml:"MPD"`
	Duration string      `xml:"mediaPresentationDuration,attr"`
	BaseURL  string      `xml:"BaseURL"`
	Periods  []mpdPeriod `xml:"Period"`
}

type mpdPeriod struct {
	Duration       string             `xml:"duration,attr"`
	BaseURL        string             `xml:"BaseURL"`
	AdaptationSets []mpdAdaptationSet `xml:"AdaptationSet"`
}

type mpdAdaptationSet struct {
	MimeType        string          `xml:"mimeType,attr"`
	ContentType     string          `xml:"contentType,attr"`
	BaseURL         string          `xml:"BaseURL"`
	SegmentTemplate *mpdSegTemplate `xml:"SegmentTemplate"`
	SegmentList     *mpdSegList     `xml:"SegmentList"`
	SegmentBase     *mpdSegmentBase `xml:"SegmentBase"`
	Representations []mpdRep        `xml:"Representation"`
}

type mpdRep struct {
	ID              string          `xml:"id,attr"`
	Bandwidth       int64           `xml:"bandwidth,attr"`
	BaseURL         string          `xml:"BaseURL"`
	SegmentTemplate *mpdSegTemplate `xml:"SegmentTemplate"`
	SegmentList     *mpdSegList     `xml:"SegmentList"`
	SegmentBase     *mpdSegmentBase `xml:"SegmentBase"`
}

type mpdSegmentBase struct {
	IndexRange string  `xml:"indexRange,attr"`
	Timescale  int64   `xml:"timescale,attr"`
	Init       *mpdSBI `xml:"Initialization"`
}

type mpdSBI struct {
	Range string `xml:"range,attr"`
}

type mpdSegTemplate struct {
	Timescale       int64        `xml:"timescale,attr"`
	Duration        int64        `xml:"duration,attr"`
	StartNumber     int64        `xml:"startNumber,attr"`
	Initialization  string       `xml:"initialization,attr"`
	Media           string       `xml:"media,attr"`
	SegmentTimeline *mpdTimeline `xml:"SegmentTimeline"`
}

type mpdTimeline struct {
	S []mpdS `xml:"S"`
}

type mpdS struct {
	T int64 `xml:"t,attr"`
	D int64 `xml:"d,attr"`
	R int64 `xml:"r,attr"`
}

type mpdSegList struct {
	Init *mpdInit    `xml:"Initialization"`
	URLs []mpdSegURL `xml:"SegmentURL"`
}

type mpdInit struct {
	SourceURL string `xml:"sourceURL,attr"`
}

type mpdSegURL struct {
	Media string `xml:"media,attr"`
}

type dashPlan struct {
	initURI  string
	segments []string
}

func isoDurationSeconds(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "PT") {
		return 0, false
	}
	s = strings.TrimPrefix(s, "PT")
	var total float64
	num := ""
	for _, r := range s {
		switch {
		case (r >= '0' && r <= '9') || r == '.':
			num += string(r)
		case r == 'H' || r == 'M' || r == 'S':
			v, err := strconv.ParseFloat(num, 64)
			if err != nil {
				return 0, false
			}
			num = ""
			switch r {
			case 'H':
				total += v * 3600
			case 'M':
				total += v * 60
			case 'S':
				total += v
			}
		default:
			return 0, false
		}
	}
	return total, true
}

func dashTemplate(tpl string, rep mpdRep, num, timeVal int64) (string, error) {
	// 逐 token 处理 $...$；支持 $$ 转义
	var b strings.Builder
	i := 0
	for i < len(tpl) {
		c := tpl[i]
		if c != '$' {
			b.WriteByte(c)
			i++
			continue
		}
		if i+1 < len(tpl) && tpl[i+1] == '$' {
			b.WriteByte('$')
			i += 2
			continue
		}
		j := strings.IndexByte(tpl[i+1:], '$')
		if j < 0 {
			return "", fmt.Errorf("unterminated template token at %q", tpl[i:])
		}
		token := tpl[i+1 : i+1+j]
		i = i + 1 + j + 1
		name := token
		fmtSpec := ""
		if k := strings.IndexByte(token, '%'); k >= 0 {
			name = token[:k]
			fmtSpec = token[k:]
		}
		var val int64
		valid := true
		switch name {
		case "Number":
			val = num
		case "Time":
			val = timeVal
		case "RepresentationID":
			b.WriteString(rep.ID)
			continue
		case "Bandwidth":
			val = rep.Bandwidth
		default:
			valid = false
		}
		if !valid {
			return "", fmt.Errorf("unsupported DASH template token $%s$", token)
		}
		text := strconv.FormatInt(val, 10)
		if strings.HasPrefix(fmtSpec, "%") && strings.HasSuffix(fmtSpec, "d") {
			width, werr := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(fmtSpec, "%"), "d"))
			if werr == nil {
				for len(text) < width {
					text = "0" + text
				}
			}
		}
		b.WriteString(text)
	}
	return b.String(), nil
}

// resolveSegRefs 计算 SegmentTemplate 的 (number, time) 序列（支持 SegmentTimeline / $Time$）。
func resolveSegRefs(t *mpdSegTemplate, hasDur bool, durationSecs float64) (nums []int64, times []int64, err error) {
	start := t.StartNumber
	if start == 0 {
		start = 1
	}
	if t.SegmentTimeline != nil && len(t.SegmentTimeline.S) > 0 {
		ts := t.Timescale
		if ts == 0 {
			ts = 1
		}
		var maxTime int64
		hasMax := hasDur
		if hasMax {
			maxTime = int64(durationSecs * float64(ts))
		}
		var cur int64
		for idx, s := range t.SegmentTimeline.S {
			if s.T != 0 || (idx == 0 && s.T != 0) {
				cur = s.T
			}
			if s.D <= 0 {
				return nil, nil, fmt.Errorf("SegmentTimeline S@d missing")
			}
			if s.R < 0 {
				if !hasMax {
					return nil, nil, fmt.Errorf("SegmentTimeline S@r=-1 requires mediaPresentationDuration")
				}
				for cur < maxTime {
					nums = append(nums, start+int64(len(nums)))
					times = append(times, cur)
					cur += s.D
				}
				continue
			}
			for r := int64(0); r <= s.R; r++ {
				nums = append(nums, start+int64(len(nums)))
				times = append(times, cur)
				cur += s.D
			}
		}
		return nums, times, nil
	}
	if t.Duration <= 0 || !hasDur {
		return nil, nil, fmt.Errorf("cannot determine DASH segment count (need SegmentTimeline, or mediaPresentationDuration + SegmentTemplate@duration)")
	}
	ts := t.Timescale
	if ts == 0 {
		ts = 1
	}
	count := int64(durationSecs*float64(ts)/float64(t.Duration) + 0.999)
	if count <= 0 {
		return nil, nil, fmt.Errorf("DASH segment count is zero")
	}
	for n := int64(0); n < count; n++ {
		nums = append(nums, start+n)
		times = append(times, n*t.Duration)
	}
	return nums, times, nil
}

// parseMPD 返回 (video, audio) 两个 plan（各自可能为 nil），选最高码率的 video/audio。
func parseMPD(text, baseURL string, maxBW int64) (*dashPlan, *dashPlan, error) {
	var doc mpdDoc
	if err := xml.Unmarshal([]byte(strings.TrimPrefix(text, "\ufeff")), &doc); err != nil {
		return nil, nil, fmt.Errorf("invalid MPD: %w", err)
	}
	base := baseURL
	if doc.BaseURL != "" {
		if u, err := resolveURL(baseURL, strings.TrimSpace(doc.BaseURL)); err == nil {
			base = u
		}
	}
	durationSecs, hasDur := isoDurationSeconds(doc.Duration)

	type cand struct {
		rep    mpdRep
		base   string
		tmpl   *mpdSegTemplate
		list   *mpdSegList
		kind   string
		bw     int64
		single bool // SegmentBase：整个 BaseURL 就是一个文件
	}
	var all []cand
	for _, p := range doc.Periods {
		pbase := base
		if p.BaseURL != "" {
			if u, err := resolveURL(pbase, strings.TrimSpace(p.BaseURL)); err == nil {
				pbase = u
			}
		}
		for _, as := range p.AdaptationSets {
			abase := pbase
			if as.BaseURL != "" {
				if u, err := resolveURL(abase, strings.TrimSpace(as.BaseURL)); err == nil {
					abase = u
				}
			}
			kind := "other"
			mt := strings.ToLower(as.MimeType)
			ct := strings.ToLower(as.ContentType)
			switch {
			case strings.Contains(mt, "video") || ct == "video":
				kind = "video"
			case strings.Contains(mt, "audio") || ct == "audio":
				kind = "audio"
			}
			for _, rep := range as.Representations {
				rbase := abase
				if rep.BaseURL != "" {
					if u, err := resolveURL(rbase, strings.TrimSpace(rep.BaseURL)); err == nil {
						rbase = u
					}
				}
				tmpl := rep.SegmentTemplate
				if tmpl == nil {
					tmpl = as.SegmentTemplate
				}
				list := rep.SegmentList
				if list == nil {
					list = as.SegmentList
				}
				single := false
				if tmpl == nil && list == nil {
					sb := rep.SegmentBase
					if sb == nil {
						sb = as.SegmentBase
					}
					if sb == nil || rep.BaseURL == "" {
						continue
					}
					single = true
				}
				all = append(all, cand{rep: rep, base: rbase, tmpl: tmpl, list: list, kind: kind, bw: rep.Bandwidth, single: single})
			}
		}
	}
	if len(all) == 0 {
		return nil, nil, fmt.Errorf("MPD has no downloadable representation (need SegmentTemplate or SegmentList)")
	}
	// better 在候选里选一个：默认取最高带宽；设了上限则取 ≤ 上限中最高的，都超限取最低的
	better := func(cur, c *cand) bool {
		if cur == nil {
			return true
		}
		if maxBW <= 0 {
			return c.bw > cur.bw
		}
		curOK, cOK := cur.bw <= maxBW, c.bw <= maxBW
		switch {
		case cOK && !curOK:
			return true
		case cOK && curOK:
			return c.bw > cur.bw
		case !cOK && !curOK:
			return c.bw < cur.bw
		}
		return false
	}
	var bestVideo, bestAudio, bestAny *cand
	for i := range all {
		c := &all[i]
		switch c.kind {
		case "video":
			if better(bestVideo, c) {
				bestVideo = c
			}
		case "audio":
			if better(bestAudio, c) {
				bestAudio = c
			}
		}
		if better(bestAny, c) {
			bestAny = c
		}
	}
	build := func(c *cand) (*dashPlan, error) {
		if c == nil {
			return nil, nil
		}
		resolve := func(ref string) (string, error) { return resolveURL(c.base, ref) }
		plan := &dashPlan{}
		switch {
		case c.single:
			plan.segments = append(plan.segments, c.base)
		case c.list != nil:
			if c.list.Init != nil && c.list.Init.SourceURL != "" {
				u, err := resolve(c.list.Init.SourceURL)
				if err != nil {
					return nil, err
				}
				plan.initURI = u
			}
			for _, su := range c.list.URLs {
				if su.Media == "" {
					continue
				}
				u, err := resolve(su.Media)
				if err != nil {
					return nil, err
				}
				plan.segments = append(plan.segments, u)
			}
		case c.tmpl != nil:
			t := c.tmpl
			if t.Initialization != "" {
				initRef, err := dashTemplate(t.Initialization, c.rep, 1, 0)
				if err != nil {
					return nil, err
				}
				u, err := resolve(initRef)
				if err != nil {
					return nil, err
				}
				plan.initURI = u
			}
			if t.Media == "" {
				return nil, fmt.Errorf("SegmentTemplate missing media attribute")
			}
			nums, times, rerr := resolveSegRefs(t, hasDur, durationSecs)
			if rerr != nil {
				return nil, rerr
			}
			for i := range nums {
				ref, derr := dashTemplate(t.Media, c.rep, nums[i], times[i])
				if derr != nil {
					return nil, derr
				}
				u, uerr := resolve(ref)
				if uerr != nil {
					return nil, uerr
				}
				plan.segments = append(plan.segments, u)
			}
		}
		if len(plan.segments) == 0 {
			return nil, fmt.Errorf("MPD produced no segments")
		}
		return plan, nil
	}
	var vp, ap *dashPlan
	var err error
	if bestVideo != nil {
		if vp, err = build(bestVideo); err != nil {
			return nil, nil, err
		}
	}
	if bestAudio != nil {
		if ap, err = build(bestAudio); err != nil {
			return nil, nil, err
		}
	}
	if vp == nil && ap == nil {
		// 只有 other 类型的 AdaptationSet：用码率最高的一条
		if vp, err = build(bestAny); err != nil {
			return nil, nil, err
		}
	}
	return vp, ap, nil
}

// downloadDASH 下载 DASH（VOD）：单轨走原流程；有 audio+video 两条 AdaptationSet 时
// 两轨都下，优先用 ffmpeg 合成一个 mp4，否则保留 <base>.video.mp4 / <base>.audio.m4a。
func (e *Engine) downloadDASH(ctx context.Context, ts *taskState, opts Options) error {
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
	video, audio, err := parseMPD(text, finalURL, opts.MaxBandwidth)
	if err != nil {
		return err
	}

	// 单轨：原有流程
	if video == nil || audio == nil {
		plan := video
		if plan == nil {
			plan = audio
		}
		if name == "" {
			base := path.Base(finalURL)
			base = strings.TrimSuffix(base, path.Ext(base))
			if base == "" || base == "." || base == "/" {
				base = "video"
			}
			name = base + ".mp4"
		}
		finalPath := filepath.Join(dir, name)
		partPath := finalPath + ".part"
		ts.mu.Lock()
		ts.task.Name = name
		ts.task.Protocol = string(ProtocolDASH)
		ts.done = 0
		ts.mu.Unlock()

		workDir, err := os.MkdirTemp(dir, ".dash-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(workDir)
		stop := e.startProgressTicker(ts)
		defer stop()
		total, err := e.dashPlanToFile(ctx, ts, opts, client, plan, workDir, partPath)
		if err != nil {
			return err
		}
		ts.mu.Lock()
		ts.task.Total = total
		ts.done = total
		ts.mu.Unlock()
		return e.finalizeFile(ts, mustOpenW(partPath), opts, partPath, finalPath)
	}

	// 双轨（video + audio）
	base := name
	if base == "" {
		b := path.Base(finalURL)
		base = strings.TrimSuffix(b, path.Ext(b))
		if base == "" || base == "." || base == "/" {
			base = "video"
		}
	}
	baseNoExt := strings.TrimSuffix(base, filepath.Ext(base))
	workDir, err := os.MkdirTemp(dir, ".dash-av-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workDir)

	ts.mu.Lock()
	ts.task.Protocol = string(ProtocolDASH)
	ts.done = 0
	ts.mu.Unlock()
	stop := e.startProgressTicker(ts)
	defer stop()

	vPath := filepath.Join(workDir, "video.tmp")
	aPath := filepath.Join(workDir, "audio.tmp")
	vBytes, err := e.dashPlanToFile(ctx, ts, opts, client, video, workDir, vPath)
	if err != nil {
		return err
	}
	aBytes, err := e.dashPlanToFile(ctx, ts, opts, client, audio, workDir, aPath)
	if err != nil {
		return err
	}
	totalBytes := vBytes + aBytes
	ts.mu.Lock()
	ts.task.Total = totalBytes
	ts.done = totalBytes
	ts.mu.Unlock()

	// 优先 ffmpeg 合成
	if ffmpeg, lerr := exec.LookPath("ffmpeg"); lerr == nil {
		intro := filepath.Join(dir, baseNoExt+".mp4")
		cmd := exec.CommandContext(ctx, ffmpeg, "-y", "-i", vPath, "-i", aPath, "-c", "copy", "-movflags", "+faststart", intro)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if cerr := cmd.Run(); cerr == nil {
			if st, serr := os.Stat(intro); serr == nil {
				ts.mu.Lock()
				ts.task.Name = baseNoExt + ".mp4"
				ts.task.Total = st.Size()
				ts.done = st.Size()
				ts.task.Files = nil
				ts.mu.Unlock()
				if raw := opts.Checksum; raw != "" {
					if spec, perr := parseChecksum(raw); perr == nil {
						if verr := verifyChecksum(intro, spec); verr != nil {
							return verr
						}
						ok := true
						ts.mu.Lock()
						ts.task.Verified = &ok
						ts.mu.Unlock()
					}
				}
				return nil
			}
		}
	}

	// 没有 ffmpeg（或合成失败）：保留分离的两条轨
	vFinal := filepath.Join(dir, baseNoExt+".video.mp4")
	aFinal := filepath.Join(dir, baseNoExt+".audio.m4a")
	if err := os.Rename(vPath, vFinal); err != nil {
		return err
	}
	if err := os.Rename(aPath, aFinal); err != nil {
		return err
	}
	ts.mu.Lock()
	ts.task.Name = baseNoExt + ".video.mp4"
	ts.task.Files = []string{vFinal, aFinal}
	ts.mu.Unlock()
	return nil
}

func mustOpenW(path string) *os.File {
	f, err := os.OpenFile(path, os.O_RDWR, 0o644)
	if err != nil {
		// 返回一个空文件对象，让上层 finalize 失败时给出明确错误
		f, _ = os.OpenFile(os.DevNull, os.O_RDWR, 0o644)
	}
	return f
}

// dashPlanToFile 下载一个 DASH plan 的所有分片并拼接到 outPath，返回字节数（同时累加 ts.done）。
func (e *Engine) dashPlanToFile(ctx context.Context, ts *taskState, opts Options, client *http.Client, plan *dashPlan, workDir, outPath string) (int64, error) {
	uris := make([]string, 0, len(plan.segments)+1)
	if plan.initURI != "" {
		uris = append(uris, plan.initURI)
	}
	uris = append(uris, plan.segments...)
	if len(uris) == 0 {
		return 0, fmt.Errorf("empty DASH plan")
	}
	partDir, err := os.MkdirTemp(workDir, "segs-*")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(partDir)

	var next int64 = -1
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	conns := opts.Connections
	if conns < 1 {
		conns = 1
	}
	if conns > len(uris) {
		conns = len(uris)
	}
	for w := 0; w < conns; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(atomic.AddInt64(&next, 1))
				if i >= len(uris) {
					return
				}
				data, derr := e.fetchSmall(ctx, uris[i], opts, client)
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
				if werr := os.WriteFile(filepath.Join(partDir, fmt.Sprintf("%06d.seg", i)), data, 0o644); werr != nil {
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
		return 0, firstErr
	}
	out, err := os.OpenFile(outPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, err
	}
	defer out.Close()
	var total int64
	for i := 0; i < len(uris); i++ {
		f, oerr := os.Open(filepath.Join(partDir, fmt.Sprintf("%06d.seg", i)))
		if oerr != nil {
			return 0, oerr
		}
		n, cerr := io.Copy(out, f)
		_ = f.Close()
		if cerr != nil {
			return 0, cerr
		}
		total += n
	}
	if err := out.Sync(); err != nil {
		return 0, err
	}
	return total, nil
}

// fetchSmall 带重试的整段 GET。
func (e *Engine) fetchSmall(ctx context.Context, rawURL string, opts Options, client *http.Client) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt <= opts.Retries; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if rerr != nil {
			return nil, rerr
		}
		applyHeaders(req, opts)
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
				return body, nil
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
