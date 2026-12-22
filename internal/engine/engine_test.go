package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPlanSegments(t *testing.T) {
	segs := PlanSegments(10<<20, 16, 1<<20)
	if len(segs) != 10 {
		t.Fatalf("want 10 segments, got %d", len(segs))
	}
	if segs[0].Begin != 0 || segs[9].End != 10<<20-1 {
		t.Fatalf("bad bounds: %+v ... %+v", segs[0], segs[9])
	}
	for i := 1; i < len(segs); i++ {
		if segs[i].Begin != segs[i-1].End+1 {
			t.Fatalf("not contiguous at %d", i)
		}
	}
	if got := PlanSegments(100, 4, 1<<20); len(got) != 1 {
		t.Fatalf("small file should be 1 segment, got %d", len(got))
	}
	if got := PlanSegments(0, 4, 1<<20); got != nil {
		t.Fatalf("zero size should be nil")
	}
}

func TestParseContentRange(t *testing.T) {
	s, e, tot, err := ParseContentRange("bytes 0-99/1000")
	if err != nil || s != 0 || e != 99 || tot != 1000 {
		t.Fatalf("parse: %v %d %d %d", err, s, e, tot)
	}
	if _, _, _, err := ParseContentRange("bogus"); err == nil {
		t.Fatal("expected error")
	}
	if err := ValidateRange(0, 99, 0, 99, 1000, 1000); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if err := ValidateRange(100, 199, 0, 99, 1000, 1000); err == nil {
		t.Fatal("start mismatch must fail")
	}
	if err := ValidateRange(0, 99, 0, 99, 1000, 999); err == nil {
		t.Fatal("size change must fail")
	}
}

func makePayload(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// rangeServer 支持 Range + ETag 的本地测试服务器。
func rangeServer(content []byte, etag string, supportsRange bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		rng := r.Header.Get("Range")
		if supportsRange && rng != "" {
			if ir := r.Header.Get("If-Range"); ir != "" && ir != etag {
				w.Header().Set("Content-Length", strconv.Itoa(len(content)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(content)
				return
			}
			if !strings.HasPrefix(rng, "bytes=") {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
			start, _ := strconv.Atoi(parts[0])
			end := len(content) - 1
			if len(parts) == 2 && parts[1] != "" {
				end, _ = strconv.Atoi(parts[1])
			}
			if start > end || end >= len(content) {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(content)))
			w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(content[start : end+1])
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(content)
	}))
}

func shaOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestDownloadSegmentedWithSHA(t *testing.T) {
	payload := makePayload(3 << 20)
	srv := rangeServer(payload, `"v1"`, true)
	defer srv.Close()

	dir := t.TempDir()
	state := t.TempDir()
	eng := New(state, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	task, err := eng.Add(srv.URL+"/file.bin", Options{
		Connections: 4, MinSegmentSize: 256 << 10, Retries: 2, Dir: dir, SHA256: shaOf(payload),
	})
	if err != nil {
		t.Fatal(err)
	}
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if done.Total != int64(len(payload)) {
		t.Fatalf("total=%d", done.Total)
	}
	if done.Verified == nil || !*done.Verified {
		t.Fatal("expected verified=true")
	}
	got, err := os.ReadFile(filepath.Join(dir, done.Name))
	if err != nil {
		t.Fatal(err)
	}
	if shaOf(got) != shaOf(payload) {
		t.Fatal("content mismatch")
	}
}

func TestSingleStreamFallback(t *testing.T) {
	payload := makePayload(200 << 10)
	srv := rangeServer(payload, `""`, false)
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/x", Options{Connections: 4, MinSegmentSize: 64 << 10, Retries: 1, Dir: dir})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if shaOf(got) != shaOf(payload) {
		t.Fatal("content mismatch")
	}
}

func TestPauseResume(t *testing.T) {
	payload := makePayload(1 << 20)
	srv := rangeServer(payload, `"v2"`, true)
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	task, err := eng.Add(srv.URL+"/big.bin", Options{
		Connections: 4, MinSegmentSize: 256 << 10, Retries: 2, Dir: dir, SpeedLimit: 200 << 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if err := eng.Pause(task.ID); err != nil {
		t.Fatal(err)
	}
	// 等状态变成 paused
	deadline := time.Now().Add(10 * time.Second)
	var paused *Task
	for time.Now().Before(deadline) {
		list := eng.List()
		if len(list) == 1 && list[0].Status == StatusPaused {
			paused = &list[0]
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if paused == nil {
		t.Fatalf("task did not pause; list=%+v", eng.List())
	}
	if paused.Total == 0 {
		t.Fatal("expected probe total")
	}
	if err := eng.Resume(task.ID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if shaOf(got) != shaOf(payload) {
		t.Fatal("content mismatch after resume")
	}
}

var _ atomic.Int64

func TestCustomHeadersReachServer(t *testing.T) {
	payload := makePayload(64 << 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test") != "1" || r.Header.Get("Cookie") != "a=b" || r.Header.Get("User-Agent") != "custom-ua" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.ServeContent(w, r, "f.bin", time.Time{}, strings.NewReader(string(payload)))
	}))
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	task, err := eng.Add(srv.URL+"/f.bin", Options{
		Connections: 2, MinSegmentSize: 16 << 10, Dir: dir, Retries: 1,
		Headers: map[string]string{"X-Test": "1", "Cookie": "a=b"}, UserAgent: "custom-ua",
	})
	if err != nil {
		t.Fatal(err)
	}
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
}

func TestQueueConcurrencyAndPriority(t *testing.T) {
	payload := makePayload(64 << 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		http.ServeContent(w, r, "f.bin", time.Time{}, strings.NewReader(string(payload)))
	}))
	defer srv.Close()
	dir := t.TempDir()
	eng := NewWithConfig(t.TempDir(), Config{MaxConcurrent: 1}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	mk := func(name string, prio int) *Task {
		tk, err := eng.Add(srv.URL+"/"+name, Options{Connections: 1, MinSegmentSize: 16 << 10, Dir: dir, Name: name, Priority: prio, Retries: 1})
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	t0 := mk("a.bin", 0)
	t1 := mk("b.bin", 0)
	t2 := mk("c.bin", 5)

	// 立即检查：只应有 1 个在跑，其余 queued
	time.Sleep(20 * time.Millisecond)
	running, queued := 0, 0
	for _, tk := range eng.List() {
		switch tk.Status {
		case StatusDownloading:
			running++
		case StatusQueued:
			queued++
		}
	}
	if running != 1 || queued != 2 {
		t.Fatalf("running=%d queued=%d", running, queued)
	}
	for _, id := range []string{t0.ID, t1.ID, t2.ID} {
		if _, err := eng.Wait(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	list := eng.List()
	byID := map[string]Task{}
	for _, tk := range list {
		byID[tk.ID] = tk
	}
	if byID[t2.ID].StartedAt == nil || byID[t1.ID].StartedAt == nil {
		t.Fatal("missing StartedAt")
	}
	if byID[t2.ID].StartedAt.After(*byID[t1.ID].StartedAt) {
		t.Fatalf("priority task should start before normal task")
	}
}

func TestStealSegment(t *testing.T) {
	ts := &taskState{task: Task{Segments: []Segment{{
		Begin: 0, End: 100<<20 - 1, Done: 10 << 20,
		worker: 1, startedAt: time.Now().Add(-10 * time.Second),
	}}}}
	e := &Engine{hostLimit: 16, hostSems: map[string]chan struct{}{}}
	idx, ok := e.stealSegment(ts, 2)
	if !ok {
		t.Fatal("expected steal")
	}
	if len(ts.task.Segments) != 2 {
		t.Fatalf("want 2 segments, got %d", len(ts.task.Segments))
	}
	helper := ts.task.Segments[idx]
	victim := ts.task.Segments[0]
	if victim.End >= 100<<20-1 {
		t.Fatal("victim end should shrink")
	}
	if helper.Begin != victim.End+1 || helper.End != 100<<20-1 {
		t.Fatalf("helper range wrong: %+v victim=%+v", helper, victim)
	}
}

func TestDetectProtocol(t *testing.T) {
	cases := map[string]Protocol{
		"https://x/y":             ProtocolHTTPS,
		"http://x/y":              ProtocolHTTP,
		"http://x/video.m3u8?t=1": ProtocolHLS,
		"https://x/a.mpd":         ProtocolDASH,
		"https://x/a.torrent":     ProtocolTorrent,
		"ftp://x/y":               ProtocolFTP,
		"ftps://x/y":              ProtocolFTPS,
		"sftp://x/y":              ProtocolSFTP,
		"magnet:?xt=urn:btih:abc": ProtocolMagnet,
		"ed2k://|file|a|1|abc|/":  ProtocolED2K,
		"https://x/a.meta4":       ProtocolMetalink,
		"file:///tmp/a":           ProtocolFile,
	}
	for in, want := range cases {
		if got := DetectProtocol(in); got != want {
			t.Errorf("DetectProtocol(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUnsupportedProtocolFailsCleanly(t *testing.T) {
	eng := New(t.TempDir(), nil)
	task, err := eng.Add("file:///tmp/nope.bin", Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusFailed {
		t.Fatalf("status=%s", done.Status)
	}
	if !strings.Contains(done.Error, "not implemented") {
		t.Fatalf("error=%q", done.Error)
	}
	if done.Protocol != "file" {
		t.Fatalf("protocol=%q", done.Protocol)
	}
}

func TestResumeVerifyDetectsCorruption(t *testing.T) {
	payload := makePayload(1 << 20)
	srv := rangeServer(payload, `"v3"`, true)
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	task, err := eng.Add(srv.URL+"/v.bin", Options{
		Connections: 4, MinSegmentSize: 256 << 10, Retries: 2, Dir: dir,
		SpeedLimit: 400 << 10, VerifyResume: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1300 * time.Millisecond)
	if err := eng.Pause(task.ID); err != nil {
		t.Fatal(err)
	}
	// 等 paused
	deadline := time.Now().Add(10 * time.Second)
	var paused *Task
	for time.Now().Before(deadline) {
		list := eng.List()
		if len(list) == 1 && list[0].Status == StatusPaused {
			p := list[0]
			paused = &p
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if paused == nil {
		t.Fatalf("not paused: %+v", eng.List())
	}
	// 找一个已完成段并破坏它的一个字节
	partPath := filepath.Join(dir, paused.Name+".part")
	f, err := os.OpenFile(partPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	hit := false
	for _, seg := range paused.Segments {
		if seg.Complete && seg.SegmentTotal() > 10 {
			off := seg.Begin + 5
			var b [1]byte
			if _, err := f.ReadAt(b[:], off); err != nil {
				t.Fatal(err)
			}
			b[0] ^= 0xff
			if _, err := f.WriteAt(b[:], off); err != nil {
				t.Fatal(err)
			}
			hit = true
			break
		}
	}
	f.Close()
	if !hit {
		t.Skip("no completed segment at pause point")
	}
	if err := eng.Resume(task.ID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if shaOf(got) != shaOf(payload) {
		t.Fatal("corrupted byte was not repaired by VerifyResume")
	}
}

func TestMirrorFailover(t *testing.T) {
	payload := makePayload(1 << 20)
	// 主源：探测能过（bytes=0-0），但真正的分段请求一律 500
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-0" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", len(payload)))
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[:1])
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer bad.Close()
	good := rangeServer(payload, `"g1"`, true)
	defer good.Close()

	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	task, err := eng.Add(bad.URL+"/f.bin", Options{
		Connections: 4, MinSegmentSize: 256 << 10, Retries: 2, Dir: t.TempDir(), Mirrors: []string{good.URL + "/f.bin"},
	})
	if err != nil {
		t.Fatal(err)
	}
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if len(done.Mirrors) != 1 {
		t.Fatalf("mirrors=%v", done.Mirrors)
	}
	got, _ := os.ReadFile(filepath.Join(done.Dir, done.Name))
	if shaOf(got) != shaOf(payload) {
		t.Fatal("content mismatch via mirror")
	}
}

func TestMetalink(t *testing.T) {
	payload := makePayload(700 << 10)
	good := rangeServer(payload, `"m1"`, true)
	defer good.Close()
	meta := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<metalink xmlns="urn:ietf:params:xml:ns:metalink">
  <file name="meta.bin">
    <size>%d</size>
    <hash type="sha-256">%s</hash>
    <url priority="1">%s/dead.bin</url>
    <url priority="2">%s/meta.bin</url>
  </file>
</metalink>`, len(payload), shaOf(payload), good.URL, good.URL)
	doc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(meta))
	}))
	defer doc.Close()

	files, err := ParseMetalink([]byte(meta))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Name != "meta.bin" || files[0].Hashes["sha-256"] != shaOf(payload) || len(files[0].URLs) != 2 {
		t.Fatalf("parse result: %+v", files)
	}

	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	tasks, err := eng.AddAuto(ctx, doc.URL+"/x.meta4", Options{Connections: 4, MinSegmentSize: 128 << 10, Dir: dir, Retries: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 {
		t.Fatalf("tasks=%d", len(tasks))
	}
	done, err := eng.Wait(ctx, tasks[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "meta.bin"))
	if shaOf(got) != shaOf(payload) {
		t.Fatal("content mismatch")
	}
}

func TestPauseCancelTerminalValidation(t *testing.T) {
	srv := rangeServer(makePayload(64<<10), `"x"`, true)
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/f.bin", Options{Dir: dir, Connections: 2, MinSegmentSize: 16 << 10})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil || done.Status != StatusCompleted {
		t.Fatalf("setup failed: %v %v", err, done)
	}
	if err := eng.Pause(task.ID); err == nil {
		t.Fatal("pause on completed task should fail")
	}
	if err := eng.Cancel(task.ID); err == nil {
		t.Fatal("cancel on completed task should fail")
	}
	// 已暂停 → cancel 应直接变成 canceled（不再挂着 paused）
	data := makePayload(512 << 10)
	limitSrv := rangeServer(data, `"y"`, true)
	defer limitSrv.Close()
	task2, _ := eng.Add(limitSrv.URL+"/g.bin", Options{Dir: dir, Connections: 2, MinSegmentSize: 64 << 10, SpeedLimit: 30000})
	time.Sleep(500 * time.Millisecond)
	if err := eng.Pause(task2.ID); err != nil {
		t.Fatalf("pause: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	view := eng.ListViews()
	var st Status
	for _, v := range view {
		if v.ID == task2.ID {
			st = v.Status
		}
	}
	if st != StatusPaused {
		t.Fatalf("expected paused after pause, got %s", st)
	}
	if err := eng.Cancel(task2.ID); err != nil {
		t.Fatalf("cancel paused: %v", err)
	}
	view = eng.ListViews()
	for _, v := range view {
		if v.ID == task2.ID {
			st = v.Status
		}
	}
	if st != StatusCanceled {
		t.Fatalf("expected canceled after cancel paused, got %s", st)
	}
	if err := eng.Retry(task2.ID); err != nil {
		t.Fatalf("retry canceled: %v", err)
	}
	// Retry 会重新启动下载 goroutine；结束前取消并等它退出，
	// 否则 goroutine 还会往 TempDir 写数据，与 testing 的清理竞争（偶发 cleanup 失败）。
	if err := eng.Cancel(task2.ID); err != nil {
		t.Fatalf("cancel retried: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		view = eng.ListViews()
		st = ""
		for _, v := range view {
			if v.ID == task2.ID {
				st = v.Status
			}
		}
		if st == StatusCanceled {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if st != StatusCanceled {
		t.Fatalf("expected canceled after cancel retried, got %s", st)
	}
}

// 任务未显式指定 Dir 时使用 Config.DefaultDir；SetDefaultDir 可运行时修改。
func TestDefaultDir(t *testing.T) {
	payload := makePayload(64 << 10)
	srv := rangeServer(payload, `"v-dir"`, true)
	defer srv.Close()
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	eng := NewWithConfig(t.TempDir(), Config{DefaultDir: dir1}, nil)
	if got := eng.DefaultDir(); got != dir1 {
		t.Fatalf("DefaultDir() = %q", got)
	}
	task, err := eng.Add(srv.URL+"/a.bin", Options{Connections: 2, MinSegmentSize: 32 << 10, Dir: ""})
	if err != nil {
		t.Fatal(err)
	}
	if task.Dir != dir1 {
		t.Fatalf("task dir = %q, want %q", task.Dir, dir1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, err := os.ReadFile(filepath.Join(dir1, done.Name))
	if err != nil {
		t.Fatalf("read default dir output: %v", err)
	}
	if shaOf(got) != shaOf(payload) {
		t.Fatal("content mismatch")
	}

	eng.SetDefaultDir(dir2)
	task2, err := eng.Add(srv.URL+"/b.bin", Options{Connections: 2, MinSegmentSize: 32 << 10})
	if err != nil {
		t.Fatal(err)
	}
	if task2.Dir != dir2 {
		t.Fatalf("task2 dir = %q, want %q", task2.Dir, dir2)
	}
	if _, err := eng.Wait(ctx, task2.ID); err != nil {
		t.Fatal(err)
	}
	// 显式 Dir 优先于默认目录
	dir3 := t.TempDir()
	task3, err := eng.Add(srv.URL+"/c.bin", Options{Connections: 2, MinSegmentSize: 32 << 10, Dir: dir3})
	if err != nil {
		t.Fatal(err)
	}
	if task3.Dir != dir3 {
		t.Fatalf("task3 dir = %q, want %q", task3.Dir, dir3)
	}
	if _, err := eng.Wait(ctx, task3.ID); err != nil {
		t.Fatal(err)
	}
}
