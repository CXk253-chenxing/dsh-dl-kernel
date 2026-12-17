package engine

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// metalinkFile 是一个 Metalink 里的文件条目。
type metalinkFile struct {
	Name   string
	Size   int64
	Hashes map[string]string
	URLs   []string
}

type xmlMetalink struct {
	Files []xmlFile `xml:"file"`
}

type xmlFile struct {
	Name   string    `xml:"name,attr"`
	Size   int64     `xml:"size"`
	Hashes []xmlHash `xml:"hash"`
	URLs   []xmlURL  `xml:"url"`
}

type xmlHash struct {
	Type  string `xml:"type,attr"`
	Value string `xml:",chardata"`
}

type xmlURL struct {
	Priority int    `xml:"priority,attr"`
	Value    string `xml:",chardata"`
}

// ParseMetalink 解析 Metalink 4.0（RFC 5854）XML。
func ParseMetalink(data []byte) ([]metalinkFile, error) {
	var doc xmlMetalink
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("invalid metalink: %w", err)
	}
	files := make([]metalinkFile, 0, len(doc.Files))
	for _, f := range doc.Files {
		mf := metalinkFile{Name: strings.TrimSpace(f.Name), Size: f.Size, Hashes: map[string]string{}}
		for _, h := range f.Hashes {
			kind := strings.ToLower(strings.TrimSpace(h.Type))
			val := strings.TrimSpace(h.Value)
			if kind != "" && val != "" {
				mf.Hashes[kind] = val
			}
		}
		type u struct {
			priority int
			url      string
		}
		var urls []u
		for _, x := range f.URLs {
			val := strings.TrimSpace(x.Value)
			if val == "" {
				continue
			}
			urls = append(urls, u{x.Priority, val})
		}
		sort.SliceStable(urls, func(i, j int) bool { return urls[i].priority < urls[j].priority })
		for _, x := range urls {
			mf.URLs = append(mf.URLs, x.url)
		}
		if len(mf.URLs) == 0 {
			continue
		}
		files = append(files, mf)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("metalink has no usable <file> entries")
	}
	return files, nil
}

// AddMetalink 拉取并解析 Metalink 文档，为其中每个文件建一个任务。
// 第一个 <url> 作主源，其余作镜像；优先使用 sha-256 校验。
func (e *Engine) AddMetalink(ctx context.Context, rawURL string, opts Options) ([]*Task, error) {
	client := e.clientFor(opts)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	applyHeaders(req, opts)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch metalink: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &httpStatusError{status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	files, err := ParseMetalink(data)
	if err != nil {
		return nil, err
	}
	var tasks []*Task
	for _, f := range files {
		o := opts
		if o.Name == "" && len(files) == 1 {
			// 只有一个文件时允许调用方指定名字
		} else if f.Name != "" {
			o.Name = f.Name
		}
		if o.Name == "" && f.Name != "" {
			o.Name = f.Name
		}
		if o.SHA256 == "" {
			o.SHA256 = f.Hashes["sha-256"]
		}
		mirrors := make([]string, 0, len(f.URLs)-1+len(opts.Mirrors))
		mirrors = append(mirrors, f.URLs[1:]...)
		mirrors = append(mirrors, opts.Mirrors...)
		o.Mirrors = mirrors
		t, aerr := e.Add(f.URLs[0], o)
		if aerr != nil {
			return tasks, aerr
		}
		tasks = append(tasks, t)
	}
	return tasks, nil
}

// AddAuto 按协议自动选择创建方式（Metalink 展开为多任务，其它走 Add）。
func (e *Engine) AddAuto(ctx context.Context, rawURL string, opts Options) ([]*Task, error) {
	if DetectProtocol(rawURL) == ProtocolMetalink {
		return e.AddMetalink(ctx, rawURL, opts)
	}
	t, err := e.Add(rawURL, opts)
	if err != nil {
		return nil, err
	}
	return []*Task{t}, nil
}

var _ = time.Second
