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
