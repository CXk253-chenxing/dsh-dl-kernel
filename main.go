package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"tts-kernel/internal/engine"
)

func usage() {
	fmt.Fprintln(os.Stderr, `TTS Kernel —— 多协议下载内核（tts-kernel）
用法：
  tts-kernel fetch <url> [选项]     下载一个直链
  tts-kernel serve [选项]            NDJSON 服务模式（stdin 命令 / stdout 事件）
  tts-kernel detect <url>            协议探测（打印 JSON：协议/大小/Range/ETag/文件名）
  tts-kernel protocols               列出协议支持状态
  tts-kernel dir [目录]              查看/设置默认下载目录（Android 默认 /storage/emulated/0/Download）
  tts-kernel version

选项：
  --dir <目录>         下载目录（默认：Android /storage/emulated/0/Download；其它平台 .）
                       可用 tts-kernel dir <目录> 持久修改，或环境变量 TTS_DIR 覆盖
  --name <文件名>      指定文件名（默认按 Content-Disposition / URL 推断）
  --conn <n>           连接数（默认 8）
  --min-seg <字节>     最小分片（默认 1MiB）
  --rate <字节/秒>     限速，0 不限（默认 0）
  --sha256 <hex>       完成后校验
  --retries <n>        每分片重试次数（默认 3）
  --state <目录>       状态目录（默认 ~/.dsh/tts-kernel）
  --json               事件以 NDJSON 输出到 stdout
  --proxy <url>        代理（http:// 或 https://）
  --header <k: v>      自定义请求头（可重复）
  --user-agent <ua>    User-Agent
  --priority <n>       队列优先级（数字大优先）
  --max-concurrent <n> 同时下载任务数（默认 0 不限）
  --global-rate <n>    全局限速（字节/秒，默认 0）
  --host-limit <n>     每主机连接上限（默认 32）
  --resume             启动时自动恢复暂停的任务（serve）
  --verify-resume      续传时按段 SHA-256 校验已下载数据
  --checksum <值>      校验：裸 hex / algo:hex / SRI（md5/sha1/sha256/sha512）
  --timeout <毫秒>     单任务超时
  --cleanup-on-failure 失败时删除 .part
  --mirror-auto        按 --mirror-prefix 生成镜像候选
  --mirror-prefix <前缀> 自动镜像前缀（可重复）
  --auto-proxy         境外走代理、境内直连（配合 --proxy/--overseas-host）
  --bt-files <csv>     BT 只下这些文件下标
  --seed               下完做种；--seed-ratio / --seed-time 控制`)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version":
		fmt.Println("tts-kernel 0.5.5")
	case "fetch":
		os.Exit(cmdFetch(os.Args[2:]))
	case "serve":
		os.Exit(cmdServe(os.Args[2:]))
	case "detect":
		os.Exit(cmdDetect(os.Args[2:]))
	case "protocols":
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(engine.Protocols())
	case "dir":
		os.Exit(cmdDir(os.Args[2:]))
	default:
		usage()
		os.Exit(2)
	}
}

func cmdFetch(args []string) int {
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	dir := fs.String("dir", defaultDownloadDir(), "download dir")
	name := fs.String("name", "", "file name")
	conns := fs.Int("conn", 16, "connections")
	minSeg := fs.Int64("min-seg", 1<<20, "min segment size")
	rate := fs.Int64("rate", 0, "speed limit bytes/s")
	sha := fs.String("sha256", "", "expected sha256")
	retries := fs.Int("retries", 3, "retries per segment")
	stateDir := fs.String("state", defaultStateDir(), "state dir")
	asJSON := fs.Bool("json", false, "NDJSON events")
	proxy := fs.String("proxy", "", "proxy url")
	headers := headerFlag{}
	fs.Var(&headers, "header", "custom header k:v (repeatable)")
	ua := fs.String("user-agent", "", "user agent")
	priority := fs.Int("priority", 0, "queue priority")
	maxConcurrent := fs.Int("max-concurrent", 0, "max concurrent tasks")
	globalRate := fs.Int64("global-rate", 0, "global rate limit")
	hostLimit := fs.Int("host-limit", 32, "per-host connection limit")
	verifyResume := fs.Bool("verify-resume", false, "verify per-segment hashes on resume")
	mirrorsFlag := mirrorFlag{}
	fs.Var(&mirrorsFlag, "mirror", "mirror url (repeatable)")
	checksum := fs.String("checksum", "", "checksum: bare hex / algo:hex / SRI (md5,sha1,sha256,sha512)")
	timeoutMs := fs.Int64("timeout", 0, "per-task timeout in ms")
	cleanup := fs.Bool("cleanup-on-failure", false, "delete .part on failure")
	btFilesFlag := fs.String("bt-files", "", "comma-separated file indexes to download for torrents")
	btSeed := fs.Bool("seed", false, "seed after torrent completes")
	btSeedRatio := fs.Float64("seed-ratio", 0, "stop seeding at this ratio (default 1.0)")
	btSeedTime := fs.Int64("seed-time", 0, "max seeding time in ms (0 = no time limit)")
	http2 := fs.Bool("http2", false, "force HTTP/2")
	http1 := fs.Bool("http1", false, "force HTTP/1.1 (default: auto pick by small-sample speed test)")
	maxBW := fs.Int64("max-bandwidth", 0, "HLS variant / DASH representation bandwidth cap in bps (0 = highest)")
	autoMirror := fs.Bool("mirror-auto", false, "auto-generate mirror candidates from --mirror-prefix")
	prefixFlag := mirrorFlag{}
	fs.Var(&prefixFlag, "mirror-prefix", "mirror prefix for --mirror-auto (repeatable)")
	autoProxy := fs.Bool("auto-proxy", false, "overseas hosts via proxy, others direct (needs --proxy)")
	overseasFlag := mirrorFlag{}
	fs.Var(&overseasFlag, "overseas-host", "host suffix routed via proxy when --auto-proxy (repeatable)")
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
	mirrors := []string(mirrorsFlag)

	emit := func(ev engine.Event) {
		if *asJSON {
			line, _ := json.Marshal(ev)
			fmt.Println(string(line))
			return
		}
		if ev.Type == "progress" && ev.Total > 0 {
			pct := float64(ev.Done) * 100 / float64(ev.Total)
			fmt.Fprintf(os.Stderr, "\r%5.1f%%  %10d / %-10d  %s/s", pct, ev.Done, ev.Total, humanBytes(int64(ev.Speed)))
		} else if ev.Type == "progress" && ev.Done > 0 {
			// 直播 HLS / 未知总长：只有已下载量
			fmt.Fprintf(os.Stderr, "\r已下载 %10d  %s/s（总长未知）", ev.Done, humanBytes(int64(ev.Speed)))
		}
		if ev.Type == "state" {
			fmt.Fprintf(os.Stderr, "\n状态: %s\n", ev.Status)
		}
	}
	eng := engine.NewWithConfig(*stateDir, engine.Config{
		MaxConcurrent: *maxConcurrent, GlobalRate: *globalRate, HostLimit: *hostLimit,
		MirrorPrefixes: []string(prefixFlag), OverseasHosts: []string(overseasFlag),
	}, emit)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	tasks, err := eng.AddAuto(ctx, url, engine.Options{
		Connections: *conns, MinSegmentSize: *minSeg, SpeedLimit: *rate,
		SHA256: *sha, Retries: *retries, Dir: *dir, Name: *name,
		Proxy: *proxy, Headers: headers.Map(), UserAgent: *ua, Priority: *priority,
		VerifyResume: *verifyResume, Mirrors: mirrors,
		Checksum: *checksum, TimeoutMs: *timeoutMs, CleanupOnFailure: *cleanup, AutoMirror: *autoMirror,
		AutoProxy: *autoProxy,
		BTFiles:   parseIndexList(*btFilesFlag), BTSeed: *btSeed, BTSeedRatio: *btSeedRatio, BTSeedTimeMs: *btSeedTime,
		HTTP2: *http2, HTTPMode: httpModeFlag(*http1, *http2), MaxBandwidth: *maxBW,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "创建任务失败:", err)
		return 1
	}
	code := 0
	for _, t := range tasks {
		done, werr := eng.Wait(ctx, t.ID)
		if werr != nil {
			fmt.Fprintln(os.Stderr, "\n等待被中断:", werr)
			return 1
		}
		if done.Status != engine.StatusCompleted {
			fmt.Fprintf(os.Stderr, "\n失败: %s (%s)\n", done.Error, done.Status)
			code = 1
			continue
		}
		fmt.Fprintf(os.Stderr, "\n完成: %s/%s (%s)\n", done.Dir, done.Name, humanBytes(done.Total))
	}
	return code
}

func defaultStateDir() string {
	if currentGOOS == "android" {
		// Android 上 HOME 可能未设置或为 "/"（adb shell），此时回退到 /sdcard 下的隐藏目录。
		if home, err := os.UserHomeDir(); err == nil && home != "" && home != "/" {
			return strings.TrimRight(home, "/") + "/.dsh/tts-kernel"
		}
		return "/sdcard/.dsh/tts-kernel"
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "tts-kernel-state"
	}
	return strings.TrimRight(home, "/") + "/.dsh/tts-kernel"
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

// mirrorFlag 支持重复的 --mirror。
type mirrorFlag []string

func (m *mirrorFlag) String() string     { return strings.Join(*m, ",") }
func (m *mirrorFlag) Set(v string) error { *m = append(*m, v); return nil }

// headerFlag 支持重复的 --header "Key: Value"。
type headerFlag []string

func (h *headerFlag) String() string { return strings.Join(*h, ",") }

func (h *headerFlag) Set(v string) error {
	*h = append(*h, v)
	return nil
}

func (h headerFlag) Map() map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, item := range h {
		if i := strings.Index(item, ":"); i > 0 {
			out[strings.TrimSpace(item[:i])] = strings.TrimSpace(item[i+1:])
		}
	}
	return out
}

// ---- serve：NDJSON 服务模式 ----

type rpcRequest struct {
	Op      string          `json:"op"`
	ID      string          `json:"id,omitempty"`
	URL     string          `json:"url,omitempty"`
	URLs    []string        `json:"urls,omitempty"`
	Rate    int64           `json:"rate,omitempty"`
	Dir     string          `json:"dir,omitempty"`
	Options *engine.Options `json:"options,omitempty"`
}

func cmdServe(args []string) int {
	armParentDeathSignal()
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	stateDir := fs.String("state", defaultStateDir(), "state dir")
	maxConcurrent := fs.Int("max-concurrent", 0, "max concurrent tasks")
	globalRate := fs.Int64("global-rate", 0, "global rate limit")
	hostLimit := fs.Int("host-limit", 32, "per-host connection limit")
	resume := fs.Bool("resume", false, "resume paused tasks on start")
	servePrefixes := mirrorFlag{}
	fs.Var(&servePrefixes, "mirror-prefix", "mirror prefix for autoMirror (repeatable)")
	serveOverseas := mirrorFlag{}
	fs.Var(&serveOverseas, "overseas-host", "host suffix routed via proxy when autoProxy (repeatable)")
	dir := fs.String("dir", defaultDownloadDir(), "default download dir for tasks without options.dir")
	allowDirs := mirrorFlag{}
	fs.Var(&allowDirs, "allow-dir", "restrict default/setdir directories to these roots (repeatable; empty = unrestricted standalone mode)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// 若配置了 allow-dir 白名单，则启动 --dir 以及后续 getdir/setdir/add 的默认目录都必须落在其中；
	// 未配置 --allow-dir 的独立运行模式保持原有行为（不受插件白名单影响）。
	if len(allowDirs) > 0 {
		absDirs := make([]string, 0, len(allowDirs))
		for _, d := range allowDirs {
			if abs, err := prepareDownloadDir(d); err == nil {
				absDirs = append(absDirs, abs)
			}
		}
		allowDirs = absDirs
	}
	dirFlagSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "dir" {
			dirFlagSet = true
		}
	})
	serveDir := *dir
	serveDirSource := "flag"
	if !dirFlagSet {
		serveDirSource = downloadDirSource(currentGOOS)
	}

	var outMu sync.Mutex
	write := func(v any) {
		outMu.Lock()
		defer outMu.Unlock()
		raw, err := json.Marshal(v)
		if err != nil {
			return
		}
		fmt.Println(string(raw))
	}

	eng := engine.NewWithConfig(*stateDir, engine.Config{
		MaxConcurrent: *maxConcurrent, GlobalRate: *globalRate, HostLimit: *hostLimit,
		MirrorPrefixes: []string(servePrefixes), OverseasHosts: []string(serveOverseas),
		DefaultDir: serveDir,
	}, func(ev engine.Event) { write(ev) })

	if *resume {
		eng.ResumeAll()
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			write(map[string]any{"ev": "error", "message": "invalid json: " + err.Error()})
			continue
		}
		switch req.Op {
		case "add":
			opts := engine.Options{}
			if req.Options != nil {
				opts = *req.Options
			}
			if strings.TrimSpace(opts.Dir) == "" {
				opts.Dir = serveDir
			}
			if len(allowDirs) > 0 {
				absD, err := prepareDownloadDir(opts.Dir)
				if err != nil || !dirWithinRoots(absD, allowDirs) {
					write(map[string]any{"ev": "error", "message": fmt.Sprintf("目录不在允许的 allow-dir 范围内: %s", opts.Dir)})
					continue
				}
				opts.Dir = absD
			}
			urls := append([]string{}, req.URLs...)
			if req.URL != "" {
				urls = append(urls, req.URL)
			}
			if len(urls) == 0 {
				write(map[string]any{"ev": "error", "message": "missing url"})
				continue
			}
			addCtx, addCancel := context.WithTimeout(context.Background(), 90*time.Second)
			ids := make([]string, 0)
			var lastErr error
			for _, u := range urls {
				tasks, err := eng.AddAuto(addCtx, u, opts)
				if err != nil {
					lastErr = err
					continue
				}
				for _, t := range tasks {
					ids = append(ids, t.ID)
				}
			}
			addCancel()
			if len(ids) == 0 {
				msg := "add failed"
				if lastErr != nil {
					msg = lastErr.Error()
				}
				write(map[string]any{"ev": "error", "message": msg})
			} else {
				write(map[string]any{"ev": "added", "id": ids[0], "ids": ids})
			}
			if lastErr != nil {
				write(map[string]any{"ev": "error", "message": lastErr.Error()})
			}
		case "retry":
			if err := eng.Retry(req.ID); err != nil {
				write(map[string]any{"ev": "error", "message": err.Error()})
			} else {
				write(map[string]any{"ev": "ok", "op": "retry", "id": req.ID})
			}
		case "pause":
			if err := eng.Pause(req.ID); err != nil {
				write(map[string]any{"ev": "error", "message": err.Error()})
			} else {
				write(map[string]any{"ev": "ok", "op": "pause", "id": req.ID})
			}
		case "resume":
			if err := eng.Resume(req.ID); err != nil {
				write(map[string]any{"ev": "error", "message": err.Error()})
			} else {
				write(map[string]any{"ev": "ok", "op": "resume", "id": req.ID})
			}
		case "cancel":
			if err := eng.Cancel(req.ID); err != nil {
				write(map[string]any{"ev": "error", "message": err.Error()})
			} else {
				write(map[string]any{"ev": "ok", "op": "cancel", "id": req.ID})
			}
		case "list":
			write(map[string]any{"ev": "list", "tasks": eng.ListViews()})
		case "limit":
			eng.SetGlobalRate(req.Rate)
			write(map[string]any{"ev": "ok", "op": "limit", "rate": req.Rate})
		case "getdir":
			write(map[string]any{"ev": "dir", "dir": serveDir, "source": serveDirSource})
		case "setdir":
			newDir := strings.TrimSpace(req.Dir)
			if newDir == "" {
				if err := clearSavedDir(); err != nil {
					write(map[string]any{"ev": "error", "message": "清除下载目录设置失败: " + err.Error()})
					break
				}
				serveDir = defaultDownloadDir()
				serveDirSource = downloadDirSource(currentGOOS)
				eng.SetDefaultDir(serveDir)
				write(map[string]any{"ev": "ok", "op": "setdir", "dir": serveDir, "source": serveDirSource})
				break
			}
			abs, err := prepareDownloadDir(newDir)
			if err != nil {
				write(map[string]any{"ev": "error", "message": "设置下载目录失败: " + err.Error()})
				break
			}
			if len(allowDirs) > 0 && !dirWithinRoots(abs, allowDirs) {
				write(map[string]any{"ev": "error", "message": fmt.Sprintf("目录不在允许的 allow-dir 范围内: %s", abs)})
				break
			}
			if err := saveSavedDir(abs); err != nil {
				write(map[string]any{"ev": "error", "message": "保存下载目录设置失败: " + err.Error()})
				break
			}
			serveDir = abs
			serveDirSource = "setdir"
			eng.SetDefaultDir(serveDir)
			write(map[string]any{"ev": "ok", "op": "setdir", "dir": serveDir, "source": serveDirSource})
		case "shutdown":
			write(map[string]any{"ev": "ok", "op": "shutdown"})
			return 0
		default:
			write(map[string]any{"ev": "error", "message": "unknown op: " + req.Op})
		}
	}
	return 0
}

func cmdDetect(args []string) int {
	fs := flag.NewFlagSet("detect", flag.ContinueOnError)
	proxy := fs.String("proxy", "", "proxy url")
	headers := headerFlag{}
	fs.Var(&headers, "header", "custom header k:v")
	ua := fs.String("user-agent", "", "user agent")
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
	rawURL := fs.Arg(0)
	proto := engine.DetectProtocol(rawURL)
	out := map[string]any{"url": rawURL, "protocol": string(proto)}
	implemented := false
	for _, p := range engine.Protocols() {
		if p.Protocol == proto {
			implemented = p.Implemented
			out["note"] = p.Note
		}
	}
	out["implemented"] = implemented
	if !implemented {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
		return 0
	}
	eng := engine.NewWithConfig(defaultStateDir(), engine.Config{}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	opts := engine.Options{Proxy: *proxy, Headers: headers.Map(), UserAgent: *ua}
	// ProbeURL 需要 task 的 Options/client，这里直接用 HTTP 探测路径（等价于 add 前的预检）。
	info, err := eng.ProbeURLWithOptions(ctx, rawURL, opts)
	if err != nil {
		out["error"] = err.Error()
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
		return 1
	}
	out["total"] = info.Total
	out["supportsRange"] = info.SupportsRange
	out["etag"] = info.ETag
	out["lastModified"] = info.LastModified
	out["fileName"] = info.FileName
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
	return 0
}

func httpModeFlag(http1, http2 bool) string {
	if http2 {
		return "h2"
	}
	if http1 {
		return "h1"
	}
	return ""
}

func parseIndexList(s string) []int {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []int
	for _, part := range strings.Split(s, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(part)); err == nil && n >= 0 {
			out = append(out, n)
		}
	}
	return out
}
