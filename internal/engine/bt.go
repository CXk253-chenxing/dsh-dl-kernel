package engine

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"golang.org/x/time/rate"
)

// parseBTPeers 把 "host:port" 转成 torrent.PeerInfo。
func parseBTPeers(peers []string) []torrent.PeerInfo {
	out := make([]torrent.PeerInfo, 0, len(peers))
	for _, p := range peers {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		host, portStr, err := net.SplitHostPort(p)
		if err != nil {
			continue
		}
		port, perr := strconv.Atoi(portStr)
		if perr != nil || port <= 0 {
			continue
		}
		ip := net.ParseIP(host)
		if ip == nil {
			continue
		}
		out = append(out, torrent.PeerInfo{Addr: &net.TCPAddr{IP: ip, Port: port}})
	}
	return out
}

// downloadTorrent 用 anacrolix/torrent 下载 BT（.torrent 文件 / magnet），完成后关闭客户端（不做种）。
func (e *Engine) downloadTorrent(ctx context.Context, ts *taskState, opts Options) error {
	ts.mu.Lock()
	rawURL := ts.task.URL
	dir := ts.task.Dir
	name := ts.task.Name
	ts.mu.Unlock()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = dir
	cfg.NoDHT = false
	cfg.DisableTrackers = false
	cfg.NoUpload = true
	if opts.SpeedLimit > 0 {
		burst := opts.SpeedLimit / 4
		if burst < 64<<10 {
			burst = 64 << 10
		}
		cfg.DownloadRateLimiter = rate.NewLimiter(rate.Limit(opts.SpeedLimit), int(burst))
	}
	cfg.Seed = false
	cfg.NoDefaultPortForwarding = true
	cfg.ListenPort = opts.BTListenPort
	client, err := torrent.NewClient(cfg)
	if err != nil {
		return err
	}
	closed := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			client.Close()
		case <-closed:
		}
	}()
	defer func() {
		close(closed)
		client.Close()
	}()

	proto := DetectProtocol(rawURL)
	var t *torrent.Torrent
	switch proto {
	case ProtocolMagnet:
		t, err = client.AddMagnet(rawURL)
		if err != nil {
			return err
		}
	case ProtocolTorrent:
		data, derr := e.fetchSmall(ctx, rawURL, opts, e.clientFor(opts))
		if derr != nil {
			return derr
		}
		mi, merr := metainfo.Load(bytes.NewReader(data))
		if merr != nil {
			return fmt.Errorf("invalid .torrent: %w", merr)
		}
		t, err = client.AddTorrent(mi)
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("downloadTorrent called for protocol %q", proto)
	}

	select {
	case <-t.GotInfo():
	case <-ctx.Done():
		return ctx.Err()
	}
	if name == "" {
		name = t.Name()
	}
	ts.mu.Lock()
	ts.task.Name = name
	ts.task.Total = t.Length()
	ts.task.Protocol = string(proto)
	ts.mu.Unlock()

	if peers := parseBTPeers(opts.BTPeers); len(peers) > 0 {
		t.AddPeers(peers)
	}
	t.DownloadAll()

	stop := e.startProgressTicker(ts)
	defer stop()

	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			done := t.BytesCompleted()
			ts.mu.Lock()
			ts.done = done
			if total := t.Length(); total > 0 && ts.task.Total != total {
				ts.task.Total = total
			}
			ts.mu.Unlock()
			if total := t.Length(); total > 0 && done >= total {
				return nil
			}
		}
	}
}

var _ = signal.Notify
