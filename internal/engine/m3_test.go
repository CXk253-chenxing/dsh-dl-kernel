package engine

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseChecksumFormats(t *testing.T) {
	sum256 := sha256.Sum256([]byte("hello"))
	hex256 := hex.EncodeToString(sum256[:])
	cases := []struct {
		in   string
		algo string
	}{
		{hex256, "sha256"},
		{"sha256:" + hex256, "sha256"},
		{"sha256-" + base64.StdEncoding.EncodeToString(sum256[:]), "sha256"},
	}
	for _, c := range cases {
		spec, err := parseChecksum(c.in)
		if err != nil {
			t.Fatalf("parse(%q): %v", c.in, err)
		}
		if spec.algo != c.algo || !strings.EqualFold(spec.value, hex256) {
			t.Fatalf("parse(%q) = %+v", c.in, spec)
		}
	}
	if _, err := parseChecksum("not-a-checksum"); err == nil {
		t.Fatal("expected error for bogus checksum")
	}
	m5 := md5.Sum([]byte("x"))
	if s, err := parseChecksum(hex.EncodeToString(m5[:])); err != nil || s.algo != "md5" {
		t.Fatalf("md5 inference: %+v %v", s, err)
	}
}

func TestChecksumVerifyDownload(t *testing.T) {
	payload := makePayload(64 << 10)
	srv := rangeServer(payload, `"c1"`, true)
	defer srv.Close()
	sum256 := sha256.Sum256(payload)
	hex256 := hex.EncodeToString(sum256[:])
	m5 := md5.Sum(payload)
	md5hex := hex.EncodeToString(m5[:])

	// 1) md5:hex
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/a", Options{Dir: t.TempDir(), Connections: 2, MinSegmentSize: 16 << 10, Checksum: "md5:" + md5hex})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil || done.Status != StatusCompleted {
		t.Fatalf("md5 checksum: %v %s %s", err, done.Status, done.Error)
	}

	// 2) SRI
	eng2 := New(t.TempDir(), nil)
	task2, _ := eng2.Add(srv.URL+"/b", Options{Dir: t.TempDir(), Connections: 2, MinSegmentSize: 16 << 10, Checksum: "sha256-" + base64.StdEncoding.EncodeToString(sum256[:])})
	done2, _ := eng2.Wait(ctx, task2.ID)
	if done2.Status != StatusCompleted {
		t.Fatalf("sri: %s %s", done2.Status, done2.Error)
	}

	// 3) 错误摘要 → failed
	eng3 := New(t.TempDir(), nil)
	task3, _ := eng3.Add(srv.URL+"/c", Options{Dir: t.TempDir(), Connections: 2, MinSegmentSize: 16 << 10, Checksum: "sha256:" + strings.Repeat("0", 64)})
	done3, _ := eng3.Wait(ctx, task3.ID)
	if done3.Status != StatusFailed || !strings.Contains(done3.Error, "mismatch") {
		t.Fatalf("wrong checksum should fail: %s %q", done3.Status, done3.Error)
	}
	_ = hex256
}

// slowRangeServer：Range 请求先写一半再停顿（用于超时/清理测试）。
func slowRangeServer(content []byte, delay time.Duration) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		if rng == "" || rng == "bytes=0-0" {
			w.Header().Set("Content-Range", "bytes 0-0/"+itoa(len(content)))
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(content[:1])
			return
		}
		parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
		var start int
		_, _ = fmtSscan(parts[0], &start)
		end := len(content) - 1
		if len(parts) == 2 && parts[1] != "" {
			_, _ = fmtSscan(parts[1], &end)
		}
		w.Header().Set("Content-Range", "bytes "+itoa(start)+"-"+itoa(end)+"/"+itoa(len(content)))
		w.Header().Set("Content-Length", itoa(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		half := (end - start + 1) / 2
		_, _ = w.Write(content[start : start+half])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(delay):
		}
		_, _ = w.Write(content[start+half : end+1])
	}))
}

func itoa(n int) string { return fmtInt(n) }

func TestTimeoutAndCleanup(t *testing.T) {
	payload := makePayload(512 << 10)
	srv := slowRangeServer(payload, 3*time.Second)
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/slow.bin", Options{
		Dir: dir, Connections: 1, MinSegmentSize: 1 << 20,
		TimeoutMs: 400, CleanupOnFailure: true,
	})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusFailed {
		t.Fatalf("status=%s", done.Status)
	}
	if !strings.Contains(done.Error, "timeout") {
		t.Fatalf("error=%q", done.Error)
	}
	part := filepath.Join(dir, done.Name+".part")
	if _, serr := os.Stat(part); !os.IsNotExist(serr) {
		t.Fatalf("part file should be removed on failure: %v", serr)
	}
}

func TestRetryFailedTask(t *testing.T) {
	payload := makePayload(128 << 10)
	good := rangeServer(payload, `"r1"`, true)
	defer good.Close()
	var working atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !working.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		good.Config.Handler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/x.bin", Options{Dir: dir, Connections: 2, MinSegmentSize: 32 << 10, Retries: 0})
	done, _ := eng.Wait(ctx, task.ID)
	if done.Status != StatusFailed {
		t.Fatalf("expected failure first, got %s", done.Status)
	}
	working.Store(true)
	if err := eng.Retry(task.ID); err != nil {
		t.Fatal(err)
	}
	done2, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done2.Status != StatusCompleted {
		t.Fatalf("retry: %s %s", done2.Status, done2.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done2.Name))
	if shaOf(got) != shaOf(payload) {
		t.Fatal("content mismatch after retry")
	}
}

func TestAutoMirrorPrefix(t *testing.T) {
	payload := makePayload(512 << 10)
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-0" {
			w.Header().Set("Content-Range", "bytes 0-0/"+itoa(len(payload)))
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[:1])
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer bad.Close()
	good := rangeServer(payload, `"am1"`, true)
	defer good.Close()

	eng := NewWithConfig(t.TempDir(), Config{MirrorPrefixes: []string{good.URL + "/"}}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	task, err := eng.Add(bad.URL+"/f.bin", Options{
		Dir: t.TempDir(), Connections: 4, MinSegmentSize: 128 << 10, Retries: 2, AutoMirror: true,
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
		t.Fatalf("expected auto mirror, mirrors=%v", done.Mirrors)
	}
	got, _ := os.ReadFile(filepath.Join(done.Dir, done.Name))
	if shaOf(got) != shaOf(payload) {
		t.Fatal("content mismatch via auto mirror")
	}
}

func TestSameNameTasksGetDistinctFiles(t *testing.T) {
	payload := makePayload(128 << 10)
	srv := rangeServer(payload, `"dn1"`, true)
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t1, _ := eng.Add(srv.URL+"/same.bin", Options{Dir: dir, Connections: 2, MinSegmentSize: 32 << 10})
	t2, _ := eng.Add(srv.URL+"/same.bin", Options{Dir: dir, Connections: 2, MinSegmentSize: 32 << 10})
	d1, err := eng.Wait(ctx, t1.ID)
	if err != nil {
		t.Fatal(err)
	}
	d2, err := eng.Wait(ctx, t2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d1.Status != StatusCompleted || d2.Status != StatusCompleted {
		t.Fatalf("statuses: %s/%s", d1.Status, d2.Status)
	}
	if d1.Name == d2.Name {
		t.Fatalf("two tasks share the same filename %q", d1.Name)
	}
	for _, d := range []*Task{d1, d2} {
		got, rerr := os.ReadFile(filepath.Join(dir, d.Name))
		if rerr != nil {
			t.Fatal(rerr)
		}
		if shaOf(got) != shaOf(payload) {
			t.Fatalf("content mismatch for %s", d.Name)
		}
	}
}
