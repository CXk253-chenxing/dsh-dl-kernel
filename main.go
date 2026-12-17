package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"dsh-dl/internal/engine"
)

func usage() {
	fmt.Fprintln(os.Stderr, `dsh-dl —— DSH 下载内核（M0）
用法：
  dsh-dl fetch <url> [选项]     下载一个直链
  dsh-dl version

选项：
  --dir <目录>         下载目录（默认 .）
  --name <文件名>      指定文件名（默认按 Content-Disposition / URL 推断）
  --conn <n>           连接数（默认 8）
  --min-seg <字节>     最小分片（默认 1MiB）
  --rate <字节/秒>     限速，0 不限（默认 0）
  --sha256 <hex>       完成后校验
  --retries <n>        每分片重试次数（默认 3）
  --state <目录>       状态目录（默认 ~/.dsh/dsh-dl）
  --json               事件以 NDJSON 输出到 stdout`)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version":
		fmt.Println("dsh-dl 0.1.0")
	case "fetch":
		os.Exit(cmdFetch(os.Args[2:]))
	default:
		usage()
		os.Exit(2)
	}
}

func cmdFetch(args []string) int {
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	dir := fs.String("dir", ".", "download dir")
	name := fs.String("name", "", "file name")
	conns := fs.Int("conn", 8, "connections")
	minSeg := fs.Int64("min-seg", 1<<20, "min segment size")
	rate := fs.Int64("rate", 0, "speed limit bytes/s")
	sha := fs.String("sha256", "", "expected sha256")
	retries := fs.Int("retries", 3, "retries per segment")
	stateDir := fs.String("state", defaultStateDir(), "state dir")
	asJSON := fs.Bool("json", false, "NDJSON events")
	// 允许 URL 写在选项前（Go flag 遇到首个非选项就停止解析，这里把首个位置参数挪到末尾）
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		args = append(append([]string{}, args[1:]...), args[0])
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "缺少 url")
		return 2
	}
	url := fs.Arg(0)

	emit := func(ev engine.Event) {
		if *asJSON {
			line, _ := json.Marshal(ev)
			fmt.Println(string(line))
			return
		}
		if ev.Type == "progress" && ev.Total > 0 {
			pct := float64(ev.Done) * 100 / float64(ev.Total)
			fmt.Fprintf(os.Stderr, "\r%5.1f%%  %10d / %-10d  %s/s", pct, ev.Done, ev.Total, humanBytes(int64(ev.Speed)))
		}
		if ev.Type == "state" {
			fmt.Fprintf(os.Stderr, "\n状态: %s\n", ev.Status)
		}
	}
	eng := engine.New(*stateDir, emit)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	t, err := eng.Add(url, engine.Options{
		Connections: *conns, MinSegmentSize: *minSeg, SpeedLimit: *rate,
		SHA256: *sha, Retries: *retries, Dir: *dir, Name: *name,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "创建任务失败:", err)
		return 1
	}
	done, err := eng.Wait(ctx, t.ID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "\n等待被中断:", err)
		return 1
	}
	if done.Status != engine.StatusCompleted {
		fmt.Fprintf(os.Stderr, "\n失败: %s (%s)\n", done.Error, done.Status)
		return 1
	}
	fmt.Fprintf(os.Stderr, "\n完成: %s/%s (%s)\n", done.Dir, done.Name, humanBytes(done.Total))
	return 0
}

func defaultStateDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "dsh-dl-state"
	}
	return strings.TrimRight(home, "/") + "/.dsh/dsh-dl"
}

func humanBytes(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	v := float64(n)
	i := 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d %s", n, units[i])
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

var _ = time.Second
