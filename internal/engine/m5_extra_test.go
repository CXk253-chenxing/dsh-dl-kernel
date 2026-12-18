package engine

import (
	"bytes"
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDASHSegmentTimelineTime(t *testing.T) {
	files := map[string][]byte{
		"/manifest.mpd": []byte(`<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" mediaPresentationDuration="PT6S" type="static">
  <Period>
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v1" bandwidth="500">
        <SegmentTemplate timescale="1" media="t-$Time$.m4s" initialization="init.mp4">
          <SegmentTimeline>
            <S t="0" d="2" r="2"/>
          </SegmentTimeline>
        </SegmentTemplate>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`),
		"/init.mp4": []byte("I"),
		"/t-0.m4s":  []byte("a"),
		"/t-2.m4s":  []byte("b"),
		"/t-4.m4s":  []byte("c"),
	}
	srv := serveStatic(t, files)
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/manifest.mpd", Options{Dir: dir, Connections: 2})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if string(got) != "Iabc" {
		t.Fatalf("time template output = %q", got)
	}
}

func TestMirrorsSortedByLatency(t *testing.T) {
	payload := makePayload(64 << 10)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(120 * time.Millisecond)
		http.ServeContent(w, r, "f.bin", time.Time{}, bytes.NewReader(payload))
	}))
	defer slow.Close()
	fast := rangeServer(payload, `"fast"`, true)
	defer fast.Close()
	fast2 := rangeServer(payload, `"fast2"`, true)
	defer fast2.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(fast.URL+"/f.bin", Options{
		Dir: dir, Connections: 2, MinSegmentSize: 16 << 10,
		Mirrors: []string{slow.URL + "/f.bin", fast2.URL + "/f.bin"},
	})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if len(done.Mirrors) != 2 {
		t.Fatalf("mirrors=%v", done.Mirrors)
	}
	if done.Mirrors[0] != fast2.URL+"/f.bin" {
		t.Fatalf("mirrors not sorted by latency: %v", done.Mirrors)
	}
}

func TestAutoProxyRouting(t *testing.T) {
	eng := NewWithConfig(t.TempDir(), Config{OverseasHosts: []string{"example.com", "github.com"}}, nil)
	c := eng.clientFor(Options{Proxy: "http://127.0.0.1:8888", AutoProxy: true})
	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		t.Fatal("no transport")
	}
	mk := func(raw string) *http.Request {
		u, _ := url.Parse(raw)
		return &http.Request{URL: u}
	}
	if u, _ := tr.Proxy(mk("https://api.example.com/file")); u == nil {
		t.Fatal("expected overseas host via proxy")
	}
	if u, _ := tr.Proxy(mk("https://npmmirror.com/file")); u != nil {
		t.Fatal("expected domestic host direct")
	}
	if u, _ := tr.Proxy(mk("http://127.0.0.1:8888/proxy")); u != nil {
		t.Fatal("proxy host itself must be direct")
	}
	c2 := eng.clientFor(Options{Proxy: "http://127.0.0.1:8888"})
	tr2 := c2.Transport.(*http.Transport)
	if u, _ := tr2.Proxy(mk("https://npmmirror.com/x")); u == nil {
		t.Fatal("non-auto proxy should proxy everything")
	}
}

func TestHLSMaxBandwidthSelectsLowerVariant(t *testing.T) {
	master := "#EXTM3U\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=5000000\nhi.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=300000\nlo.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=900000\nmid.m3u8\n"
	u, ok := resolveHLSVariant(master, "https://x.test/master.m3u8", 500000)
	if !ok || u != "https://x.test/lo.m3u8" {
		t.Fatalf("variant=%q ok=%v", u, ok)
	}
	u, _ = resolveHLSVariant(master, "https://x.test/master.m3u8", 0)
	if u != "https://x.test/hi.m3u8" {
		t.Fatalf("default should pick highest, got %q", u)
	}
	u, _ = resolveHLSVariant(master, "https://x.test/master.m3u8", 1000)
	if u != "https://x.test/lo.m3u8" {
		t.Fatalf("all over cap should pick lowest, got %q", u)
	}
}

func TestDASHMaxBandwidthPicksLowerRepresentation(t *testing.T) {
	mpd := `<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" mediaPresentationDuration="PT2S" type="static">
  <Period><AdaptationSet mimeType="video/mp4" contentType="video">
    <Representation id="hi" bandwidth="5000000"><SegmentTemplate timescale="1" duration="2" startNumber="1" media="hi-$Number$.m4s"/></Representation>
    <Representation id="lo" bandwidth="250000"><SegmentTemplate timescale="1" duration="2" startNumber="1" media="lo-$Number$.m4s"/></Representation>
    <Representation id="mid" bandwidth="800000"><SegmentTemplate timescale="1" duration="2" startNumber="1" media="mid-$Number$.m4s"/></Representation>
  </AdaptationSet></Period>
</MPD>`
	v, a, err := parseMPD(mpd, "https://x.test/dash.mpd", 300000)
	if err != nil || v == nil || a != nil {
		t.Fatalf("err=%v v=%v a=%v", err, v, a)
	}
	if len(v.segments) != 1 || v.segments[0] != "https://x.test/lo-1.m4s" {
		t.Fatalf("segments=%v", v.segments)
	}
	v2, _, err := parseMPD(mpd, "https://x.test/dash.mpd", 0)
	if err != nil || v2.segments[0] != "https://x.test/hi-1.m4s" {
		t.Fatalf("default highest: %v err=%v", v2.segments, err)
	}
}

func TestHTTPAutoProtocolSelection(t *testing.T) {
	payload := makePayload(2 << 20)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 1 {
			time.Sleep(400 * time.Millisecond)
		}
		http.ServeContent(w, r, "f.bin", time.Time{}, bytes.NewReader(payload))
	})
	srv := httptest.NewUnstartedServer(handler)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	// 自签证书：测试里放宽两个 transport 的校验
	tr2 := httpClient.Transport.(*http.Transport)
	old2 := tr2.TLSClientConfig
	tr2.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}}
	old1 := http1Transport.TLSClientConfig
	http1Transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"http/1.1"}}
	defer func() {
		tr2.TLSClientConfig = old2
		http1Transport.TLSClientConfig = old1
	}()

	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/f.bin", Options{Dir: dir, Connections: 4, MinSegmentSize: 256 << 10})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if done.Options.HTTPMode != "h2" {
		t.Fatalf("expected auto-select h2, got %q", done.Options.HTTPMode)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if !bytes.Equal(got, payload) {
		t.Fatal("payload mismatch")
	}
}
