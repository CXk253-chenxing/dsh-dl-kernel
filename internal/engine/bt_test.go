package engine

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

func TestTorrentDownloadFromLocalSeeder(t *testing.T) {
	payload := makePayload(256 << 10)
	info := metainfo.Info{PieceLength: 32 << 10}
	src := filepath.Join(t.TempDir(), "bt-payload.bin")
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := info.BuildFromFilePath(src); err != nil {
		t.Fatal(err)
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	mi := &metainfo.MetaInfo{InfoBytes: infoBytes}

	seedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(seedDir, "bt-payload.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	scfg := torrent.NewDefaultClientConfig()
	scfg.DataDir = seedDir
	scfg.Seed = true
	scfg.NoDHT = true
	scfg.DisableTrackers = true
	scfg.NoDefaultPortForwarding = true
	seeder, err := torrent.NewClient(scfg)
	if err != nil {
		t.Fatal(err)
	}
	defer seeder.Close()
	st, err := seeder.AddTorrent(mi)
	if err != nil {
		t.Fatal(err)
	}
	<-st.GotInfo()
	if err := st.VerifyData(); err != nil {
		t.Fatal(err)
	}
	if st.BytesCompleted() != st.Length() {
		t.Fatalf("seeder not complete: %d/%d", st.BytesCompleted(), st.Length())
	}
	peerAddr := ""
	for _, a := range seeder.ListenAddrs() {
		host, port, serr := net.SplitHostPort(a.String())
		if serr != nil {
			continue
		}
		if host == "::" || host == "0.0.0.0" || host == "" {
			host = "127.0.0.1"
		}
		peerAddr = net.JoinHostPort(host, port)
		break
	}
	if peerAddr == "" {
		t.Skip("seeder has no listen address")
	}

	tb, err := bencode.Marshal(mi)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(tb)
	}))
	defer srv.Close()

	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	task, err := eng.Add(srv.URL+"/fake.torrent", Options{Dir: dir, BTPeers: []string{peerAddr}})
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
	got, rerr := os.ReadFile(filepath.Join(dir, "bt-payload.bin"))
	if rerr != nil {
		t.Fatalf("read result: %v", rerr)
	}
	if shaOf(got) != shaOf(payload) {
		t.Fatal("torrent content mismatch")
	}
}

func buildTorrentForDir(t *testing.T, dir string) *metainfo.MetaInfo {
	t.Helper()
	info := metainfo.Info{PieceLength: 16 << 10}
	if err := info.BuildFromFilePath(dir); err != nil {
		t.Fatal(err)
	}
	ib, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	return &metainfo.MetaInfo{InfoBytes: ib}
}

func TestTorrentSelectiveFiles(t *testing.T) {
	srcRoot := t.TempDir()
	multi := filepath.Join(srcRoot, "btmulti")
	if err := os.MkdirAll(multi, 0o755); err != nil {
		t.Fatal(err)
	}
	payloadA := makePayload(96 << 10)
	payloadB := makePayload(96 << 10)
	if err := os.WriteFile(filepath.Join(multi, "a.bin"), payloadA, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(multi, "b.bin"), payloadB, 0o644); err != nil {
		t.Fatal(err)
	}
	mi := buildTorrentForDir(t, multi)

	scfg := torrent.NewDefaultClientConfig()
	scfg.DataDir = srcRoot
	scfg.Seed = true
	scfg.NoDHT = true
	scfg.DisableTrackers = true
	scfg.NoDefaultPortForwarding = true
	seeder, err := torrent.NewClient(scfg)
	if err != nil {
		t.Fatal(err)
	}
	defer seeder.Close()
	st, err := seeder.AddTorrent(mi)
	if err != nil {
		t.Fatal(err)
	}
	<-st.GotInfo()
	if err := st.VerifyData(); err != nil {
		t.Fatal(err)
	}
	if st.BytesCompleted() != st.Length() {
		t.Fatalf("seeder incomplete %d/%d", st.BytesCompleted(), st.Length())
	}
	peerAddr := peerAddrOf(seeder)
	if peerAddr == "" {
		t.Skip("no seeder addr")
	}
	tb, _ := bencode.Marshal(mi)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(tb) }))
	defer srv.Close()

	out := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	task, _ := eng.Add(srv.URL+"/x.torrent", Options{Dir: out, BTPeers: []string{peerAddr}, BTFiles: []int{1}})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	// 只选 b.bin（index 1）：b 完整；a 不应被完整下载
	gotB, errB := os.ReadFile(filepath.Join(out, done.Name, "b.bin"))
	if errB != nil || shaOf(gotB) != shaOf(payloadB) {
		t.Fatalf("selected file b.bin missing/mismatch: %v", errB)
	}
	if gotA, errA := os.ReadFile(filepath.Join(out, done.Name, "a.bin")); errA == nil && len(gotA) == len(payloadA) {
		t.Fatal("unselected file a.bin was fully downloaded")
	}
}

func TestTorrentSeedStopsByTime(t *testing.T) {
	payload := makePayload(64 << 10)
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "seed.bin")
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	info := metainfo.Info{PieceLength: 16 << 10}
	if err := info.BuildFromFilePath(src); err != nil {
		t.Fatal(err)
	}
	ib, _ := bencode.Marshal(info)
	mi := &metainfo.MetaInfo{InfoBytes: ib}
	seedDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(seedDir, "seed.bin"), payload, 0o644)
	scfg := torrent.NewDefaultClientConfig()
	scfg.DataDir = seedDir
	scfg.Seed = true
	scfg.NoDHT = true
	scfg.DisableTrackers = true
	scfg.NoDefaultPortForwarding = true
	seeder, err := torrent.NewClient(scfg)
	if err != nil {
		t.Fatal(err)
	}
	defer seeder.Close()
	st, _ := seeder.AddTorrent(mi)
	<-st.GotInfo()
	_ = st.VerifyData()
	peerAddr := peerAddrOf(seeder)
	if peerAddr == "" {
		t.Skip("no seeder addr")
	}
	tb, _ := bencode.Marshal(mi)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(tb) }))
	defer srv.Close()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	task, _ := eng.Add(srv.URL+"/s.torrent", Options{
		Dir: t.TempDir(), BTPeers: []string{peerAddr}, BTSeed: true, BTSeedTimeMs: 400, BTSeedRatio: 100,
	})
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	if elapsed := time.Since(start); elapsed < 350*time.Millisecond {
		t.Fatalf("seeding should last ~400ms, took %v", elapsed)
	}
}

func peerAddrOf(c *torrent.Client) string {
	for _, a := range c.ListenAddrs() {
		host, port, serr := net.SplitHostPort(a.String())
		if serr != nil {
			continue
		}
		if host == "::" || host == "0.0.0.0" || host == "" {
			host = "127.0.0.1"
		}
		return net.JoinHostPort(host, port)
	}
	return ""
}
