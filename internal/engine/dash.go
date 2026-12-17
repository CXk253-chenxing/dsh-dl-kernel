package engine

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"os"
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
	Representations []mpdRep        `xml:"Representation"`
}

type mpdRep struct {
	ID              string          `xml:"id,attr"`
	Bandwidth       int64           `xml:"bandwidth,attr"`
	BaseURL         string          `xml:"BaseURL"`
	SegmentTemplate *mpdSegTemplate `xml:"SegmentTemplate"`
	SegmentList     *mpdSegList     `xml:"SegmentList"`
}

type mpdSegTemplate struct {
	Timescale      int64  `xml:"timescale,attr"`
	Duration       int64  `xml:"duration,attr"`
	StartNumber    int64  `xml:"startNumber,attr"`
	Initialization string `xml:"initialization,attr"`
	Media          string `xml:"media,attr"`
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

func dashTemplate(tpl string, rep mpdRep, num int64) (string, error) {
	if strings.Contains(tpl, "$Time$") || strings.Contains(tpl, "$Time%") {
		return "", fmt.Errorf("DASH $Time$ templates are not supported yet")
	}
	out := strings.ReplaceAll(tpl, "$$", "\x00")
	out = strings.ReplaceAll(out, "$RepresentationID$", rep.ID)
	out = strings.ReplaceAll(out, "$Bandwidth$", strconv.FormatInt(rep.Bandwidth, 10))
	// $Number%0Nd$ 或 $Number$
	for {
		i := strings.Index(out, "$Number")
		if i < 0 {
			break
		}
		j := strings.IndexByte(out[i+1:], '$')
		if j < 0 {
			return "", fmt.Errorf("unterminated $Number$ token")
		}
		token := out[i : i+1+j+1]
		fmtSpec := strings.TrimSuffix(strings.TrimPrefix(token, "$Number"), "$")
		val := strconv.FormatInt(num, 10)
		if strings.HasPrefix(fmtSpec, "%") && strings.HasSuffix(fmtSpec, "d") {
			width, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(fmtSpec, "%"), "d"))
			if err != nil {
				width = 0
			}
			for len(val) < width {
				val = "0" + val
			}
		}
		out = out[:i] + val + out[i+1+j+1:]
	}
	return strings.ReplaceAll(out, "\x00", "$"), nil
}

// parseMPD 解析 DASH 的 MPD，选「最高码率的可下载 Representation」（优先 video）。
func parseMPD(text, baseURL string) (*dashPlan, error) {
	var doc mpdDoc
	if err := xml.Unmarshal([]byte(strings.TrimPrefix(text, "\ufeff")), &doc); err != nil {
		return nil, fmt.Errorf("invalid MPD: %w", err)
	}
	base := baseURL
	if doc.BaseURL != "" {
		u, err := resolveURL(baseURL, strings.TrimSpace(doc.BaseURL))
		if err != nil {
			return nil, err
		}
		base = u
	}
	durationSecs, hasDur := isoDurationSeconds(doc.Duration)

	type candidate struct {
		rep       mpdRep
		base      string
		tmpl      *mpdSegTemplate
		list      *mpdSegList
		isVideo   bool
		bandwidth int64
	}
	best := (*candidate)(nil)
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
			isVideo := strings.Contains(strings.ToLower(as.MimeType), "video") || strings.EqualFold(as.ContentType, "video")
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
				if tmpl == nil && list == nil {
					continue
				}
				c := candidate{rep: rep, base: rbase, tmpl: tmpl, list: list, isVideo: isVideo, bandwidth: rep.Bandwidth}
				if best == nil || (c.isVideo && !best.isVideo) || (c.isVideo == best.isVideo && c.bandwidth > best.bandwidth) {
					cc := c
					best = &cc
				}
			}
		}
	}
	if best == nil {
		return nil, fmt.Errorf("MPD has no downloadable representation (need SegmentTemplate or SegmentList)")
	}
	resolve := func(ref string) (string, error) {
		return resolveURL(best.base, ref)
	}
	plan := &dashPlan{}
	switch {
	case best.list != nil:
		if best.list.Init != nil && best.list.Init.SourceURL != "" {
			u, err := resolve(best.list.Init.SourceURL)
			if err != nil {
				return nil, err
			}
			plan.initURI = u
		}
		for _, su := range best.list.URLs {
			if su.Media == "" {
				continue
			}
			u, err := resolve(su.Media)
			if err != nil {
				return nil, err
			}
			plan.segments = append(plan.segments, u)
		}
	case best.tmpl != nil:
		t := best.tmpl
		if t.Initialization != "" {
			initRef, err := dashTemplate(t.Initialization, best.rep, 1)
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
		start := t.StartNumber
		if start == 0 {
			start = 1
		}
		var count int64
		if t.Duration > 0 && hasDur {
			ts := t.Timescale
			if ts == 0 {
				ts = 1
			}
			count = int64(durationSecs*float64(ts)/float64(t.Duration) + 0.999)
		}
		if count <= 0 {
			return nil, fmt.Errorf("cannot determine DASH segment count (need mediaPresentationDuration and SegmentTemplate@duration)")
		}
		for n := int64(0); n < count; n++ {
			ref, err := dashTemplate(t.Media, best.rep, start+n)
			if err != nil {
				return nil, err
			}
			u, err := resolve(ref)
			if err != nil {
				return nil, err
			}
			plan.segments = append(plan.segments, u)
		}
	}
	if len(plan.segments) == 0 {
		return nil, fmt.Errorf("MPD produced no segments")
	}
	return plan, nil
}

// downloadDASH 下载 DASH（单 AdaptationSet 的 VOD）：init + 分片并发下载后拼接。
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
	plan, err := parseMPD(text, finalURL)
	if err != nil {
		return err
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

	uris := make([]string, 0, len(plan.segments)+1)
	if plan.initURI != "" {
		uris = append(uris, plan.initURI)
	}
	uris = append(uris, plan.segments...)

	workDir, err := os.MkdirTemp(dir, ".dash-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workDir)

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

	out, err := os.OpenFile(partPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	var total int64
	for i := 0; i < len(uris); i++ {
		f, oerr := os.Open(filepath.Join(workDir, fmt.Sprintf("%06d.seg", i)))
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
			body, berr := io.ReadAll(io.LimitReader(resp.Body, 512<<20))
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
