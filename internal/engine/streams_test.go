package engine

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func encryptAES128(t *testing.T, plain, key, iv []byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	p := append(append([]byte{}, plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	out := make([]byte, len(p))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, p)
	return out
}

func seqIV(seq int64) []byte {
	iv := make([]byte, 16)
	binary.BigEndian.PutUint64(iv[8:], uint64(seq))
	return iv
}

func serveStatic(t *testing.T, files map[string][]byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := files[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(data)
	}))
}

func TestHLSDownload(t *testing.T) {
	files := map[string][]byte{
		"/media.m3u8": []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:2,\ns0.ts\n#EXTINF:2,\ns1.ts\n#EXTINF:2,\ns2.ts\n#EXT-X-ENDLIST\n"),
		"/s0.ts":      []byte("AAA"),
		"/s1.ts":      []byte("BBB"),
		"/s2.ts":      []byte("CCC"),
	}
	srv := serveStatic(t, files)
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/media.m3u8", Options{Dir: dir, Connections: 3})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if string(got) != "AAABBBCCC" {
		t.Fatalf("hls concat = %q", got)
	}
	if done.Protocol != string(ProtocolHLS) {
		t.Fatalf("protocol=%s", done.Protocol)
	}
}

func TestHLSMasterPicksHighestBandwidth(t *testing.T) {
	m := map[string][]byte{}
	m["/master.m3u8"] = []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=100\nlow.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=900\nhigh.m3u8\n")
	m["/low.m3u8"] = []byte("#EXTM3U\n#EXTINF:2,\nl.ts\n#EXT-X-ENDLIST\n")
	m["/high.m3u8"] = []byte("#EXTM3U\n#EXTINF:2,\nh.ts\n#EXT-X-ENDLIST\n")
	m["/l.ts"] = []byte("LOW")
	m["/h.ts"] = []byte("HIGH")
	srv := serveStatic(t, m)
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/master.m3u8", Options{Dir: dir, Connections: 2})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if string(got) != "HIGH" {
		t.Fatalf("expected highest bandwidth variant, got %q", got)
	}
}

func TestHLSAES128(t *testing.T) {
	key := []byte("0123456789abcdef")
	plain := [][]byte{[]byte("first-segment-data"), []byte("second-segment-data"), []byte("third")}
	files := map[string][]byte{"/key.bin": key}
	var playlist strings.Builder
	playlist.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\n")
	for i, p := range plain {
		enc := encryptAES128(t, p, key, seqIV(int64(i)))
		name := fmt.Sprintf("e%d.ts", i)
		files["/"+name] = enc
		playlist.WriteString(fmt.Sprintf("#EXTINF:2,\n%s\n", name))
	}
	playlist.WriteString("#EXT-X-ENDLIST\n")
	files["/enc.m3u8"] = []byte(playlist.String())
	srv := serveStatic(t, files)
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/enc.m3u8", Options{Dir: dir, Connections: 3})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	want := "first-segment-datasecond-segment-datathird"
	if string(got) != want {
		t.Fatalf("aes hls = %q want %q", got, want)
	}
}

func TestDASHSegmentTemplate(t *testing.T) {
	files := map[string][]byte{
		"/manifest.mpd": []byte(`<?xml version="1.0" encoding="UTF-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" mediaPresentationDuration="PT6S" type="static">
  <Period>
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <Representation id="v1" bandwidth="1000">
        <SegmentTemplate timescale="1" duration="2" startNumber="1" initialization="init.mp4" media="seg-$Number%03d$.m4s"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`),
		"/init.mp4":    []byte("INIT"),
		"/seg-001.m4s": []byte("one"),
		"/seg-002.m4s": []byte("two"),
		"/seg-003.m4s": []byte("three"),
	}
	srv := serveStatic(t, files)
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/manifest.mpd", Options{Dir: dir, Connections: 3})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if string(got) != "INITonetwothree" {
		t.Fatalf("dash concat = %q", got)
	}
	if done.Protocol != string(ProtocolDASH) {
		t.Fatalf("protocol=%s", done.Protocol)
	}
}

func TestHLSSpeedLimitApplied(t *testing.T) {
	seg := bytes.Repeat([]byte("x"), 64<<10)
	m := map[string][]byte{}
	var pl strings.Builder
	pl.WriteString("#EXTM3U\n")
	for i := 0; i < 3; i++ {
		name := fmt.Sprintf("sp%d.ts", i)
		m["/"+name] = seg
		pl.WriteString(fmt.Sprintf("#EXTINF:2,\n%s\n", name))
	}
	pl.WriteString("#EXT-X-ENDLIST\n")
	m["/slow.m3u8"] = []byte(pl.String())
	srv := serveStatic(t, m)
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	task, _ := eng.Add(srv.URL+"/slow.m3u8", Options{Dir: dir, Connections: 1, SpeedLimit: 64 << 10})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if elapsed := time.Since(start); elapsed < 1200*time.Millisecond {
		t.Fatalf("HLS speed limit not applied: finished in %v (192KB at 64KB/s should take ~3s)", elapsed)
	}
}

func TestHLSLiveStream(t *testing.T) {
	var calls int32
	m := map[string][]byte{
		"/s0.ts": []byte("0"),
		"/s1.ts": []byte("1"),
		"/s2.ts": []byte("2"),
		"/s3.ts": []byte("3"),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/live.m3u8" {
			if b, ok := m[r.URL.Path]; ok {
				_, _ = w.Write(b)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		n := atomic.AddInt32(&calls, 1)
		switch {
		case n == 1:
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:2,\ns0.ts\n#EXTINF:2,\ns1.ts\n"))
		case n == 2:
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:1\n#EXTINF:2,\ns1.ts\n#EXTINF:2,\ns2.ts\n"))
		default:
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:2\n#EXTINF:2,\ns2.ts\n#EXTINF:2,\ns3.ts\n#EXT-X-ENDLIST\n"))
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/live.m3u8", Options{Dir: dir, Connections: 1})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if string(got) != "0123" {
		t.Fatalf("live hls = %q, want 0123", got)
	}
}

func TestDASHAudioVideoTracks(t *testing.T) {
	m := map[string][]byte{
		"/manifest.mpd": []byte(`<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" mediaPresentationDuration="PT4S" type="static">
  <Period>
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <Representation id="v" bandwidth="1000">
        <SegmentTemplate timescale="1" duration="2" startNumber="1" initialization="v-init.mp4" media="v$Number$.m4s"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" contentType="audio">
      <Representation id="a" bandwidth="100">
        <SegmentTemplate timescale="1" duration="2" startNumber="1" initialization="a-init.mp4" media="a$Number$.m4s"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`),
		"/v-init.mp4": []byte("VINIT"),
		"/v1.m4s":     []byte("v1"),
		"/v2.m4s":     []byte("v2"),
		"/a-init.mp4": []byte("AINIT"),
		"/a1.m4s":     []byte("a1"),
		"/a2.m4s":     []byte("a2"),
	}
	srv := serveStatic(t, m)
	defer srv.Close()
	// 模拟没有 ffmpeg 的环境 → 应保留两条分离轨
	t.Setenv("PATH", t.TempDir())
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
	if len(done.Files) != 2 {
		t.Fatalf("expected 2 track files, got %v", done.Files)
	}
	v, rerr := os.ReadFile(done.Files[0])
	if rerr != nil || string(v) != "VINITv1v2" {
		t.Fatalf("video track = %q (%v)", v, rerr)
	}
	a, rerr := os.ReadFile(done.Files[1])
	if rerr != nil || string(a) != "AINITa1a2" {
		t.Fatalf("audio track = %q (%v)", a, rerr)
	}
}
