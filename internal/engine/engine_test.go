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
