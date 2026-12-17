package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	goed2k "github.com/monkeyWie/goed2k"
)

// DefaultED2KServers 是默认的 ED2K 服务器列表（可用 Options.ED2KServers 或 Config.ED2KServers 覆盖）。
var DefaultED2KServers = []string{
	"176.123.5.89:4725",
	"45.82.80.155:5687",
}

// downloadED2K 用 goed2k（eMule 网络客户端库）下载 ed2k:// 链接。
// 说明：ED2K 没有 HTTP 那样的 Range/限速接口，速度限制暂不生效；进度来自库的 TransferStatus。
func (e *Engine) downloadED2K(ctx context.Context, ts *taskState, opts Options) error {
	ts.mu.Lock()
	rawURL := ts.task.URL
	dir := ts.task.Dir
	ts.mu.Unlock()
	if strings.TrimSpace(rawURL) == "" || !strings.HasPrefix(strings.ToLower(rawURL), "ed2k://") {
		return fmt.Errorf("invalid ed2k link")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	settings := goed2k.NewSettings()
	settings.EnableDHT = true
	settings.EnableUPnP = false
	settings.ReconnectToServer = true
	client := goed2k.NewClient(settings)
	if err := client.Start(); err != nil {
		return err
	}
	defer client.Close()
	go func() {
		<-ctx.Done()
		client.Close()
	}()

	servers := opts.ED2KServers
	if len(servers) == 0 {
		servers = e.ed2kServers
	}
	if len(servers) == 0 {
		servers = DefaultED2KServers
	}
	if len(servers) > 0 {
		_ = client.ConnectServers(servers...)
	}
	if len(opts.ED2KDHTNodes) > 0 {
		_ = client.AddDHTBootstrapNodes(opts.ED2KDHTNodes...)
	}

	handle, filePath, err := client.AddLink(rawURL, dir)
	if err != nil {
		return err
	}
	name := filepath.Base(filePath)
	if name == "." || name == "/" || name == "" {
		name = "ed2k-download.bin"
	}
	total := handle.GetSize()

	ts.mu.Lock()
	ts.task.Name = name
	ts.task.Total = total
	ts.task.Protocol = string(ProtocolED2K)
	ts.done = 0
	ts.mu.Unlock()

	stop := e.startProgressTicker(ts)
	defer stop()

	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			client.Close()
			return ctx.Err()
		case <-tick.C:
			st := handle.GetStatus()
			ts.mu.Lock()
			ts.done = st.TotalDone
			ts.mu.Unlock()
			if handle.IsFinished() || (total > 0 && st.TotalDone >= total) {
				return nil
			}
		}
	}
}
