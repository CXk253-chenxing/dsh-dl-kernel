[English](README.en.md) | 简体中文

# TTS Kernel

> TTS Kernel（Tread The Sky）· 多协议下载内核（Go 单二进制，sidecar / NDJSON over stdio）。当前版本 **v0.5.5**（与插件 0.5.6+ 对应）。
> 为 DSH 下载插件提供下载能力，也可作为独立 CLI 或供其他生态调用。
> 配套插件：[CXk253-chenxing/dsh-chunk-download](https://github.com/CXk253-chenxing/dsh-chunk-download)（宿主 + UI，Rust 工具 `dsh-dl-rs`）。

> **更名说明（2026-12）**：项目由 `dsh-dl-kernel` 更名为 **TTS Kernel**（仓库 `tts-kernel`，可执行文件 `tts-kernel`，资产 `tts-kernel-*`）。
> 历史 Release 同时保留旧 `dsh-dl-*` 资产别名，旧版插件仍可正常下载。

## v0.5.5 变更

- **安全**：`Options.Name` 只接受纯文件名（拒绝路径分隔符与 `..`，防止写出 `dir` 之外）；`reserveName` / Metalink 文件名 / BT 名称统一清洗。
- **Metalink**：支持 RFC 5854 的 `<files><file/></files>` 包裹（同时兼容旧的非标准顶层 `<file>`）。
- **detect 文案修复**：`ed2k://` / `.meta4` 不再报 `protocol ... is recognised but not implemented yet`（已实现，只是此前走错了探测分支）；ed2k 会解析链接里的文件名。
- 测试：42 个（新增 4 个：路径遍历拒绝、Metalink files 包裹、ed2k/metalink detect、reserveName 清洗）。

## 功能

- **协议**：HTTP/HTTPS（HTTP/1.1 ↔ HTTP/2 自动测速择优）、FTP/FTPS、SFTP、Metalink(.meta4)、
  HLS（VOD + 直播、AES-128）、DASH（SegmentTemplate/List/Base、`$Time$`、A/V 双轨 + ffmpeg 合并）、
  BitTorrent（.torrent/magnet、选择文件、做种）、ED2K（server.met + KAD）
- **Range 分片并发**：默认 16 连接 / hostLimit 32，起步直接开满；工作窃取
- **断点续传**：分片状态 + 可选按段 SHA-256 校验（`verifyResume`）
- **多源镜像**：探测延迟排序 + 故障切换 + AutoMirror 前缀；Metalink
- **限速**：任务级 + 全局（HTTP 系 / HLS / DASH / BT），令牌桶
- **超时 / 重试 / 失败清理**：`timeoutMs`、`retries`、`cleanupOnFailure`
- **校验**：md5 / sha1 / sha256 / sha512（裸 hex / `algo:hex` / SRI base64）
- **代理**：手动 `proxy`；`autoProxy` 境外走代理、境内直连；自定义 headers / UA / Cookie
- **队列 + 优先级 + 批量 add**；`--resume` 启动恢复
- **CLI**：`fetch | serve | detect | protocols | dir | version`

## 构建 / 运行

```bash
go build -o tts-kernel .                # Go 1.27+，module tts-kernel
./tts-kernel version && ./tts-kernel protocols
./tts-kernel fetch <url> --dir ~/Downloads --conn 16
```

### Android arm64-v8a（供非 DSH 生态；Android 设备上不需要 Go）

Android 设备上没有 Go 环境，**在宿主机（Linux / macOS / WSL / Git Bash）交叉编译**即可：

```bash
./scripts/build-android.sh                    # 输出 dist/tts-kernel-android-arm64
./scripts/build-android.sh --abi arm64-v8a --out /tmp/tts-kernel-android-arm64
```

脚本自动设置 `GOOS=android GOARCH=arm64 CGO_ENABLED=1`，并附加 `-checklinkname=0`
（Go ≥1.23 下 `anacrolix/torrent` 依赖的 `anet` 使用 `//go:linkname`，默认会被链接器拒绝）。
需要 Android NDK：设置 `ANDROID_NDK_HOME`（或使用 `/opt/android-ndk`、`$ANDROID_HOME/ndk/*`）；可用 `GO_ANDROID_API` 指定 API（默认 24）。
也支持 `--abi armeabi-v7a|x86_64|x86`（对应 `GOARCH=arm|amd64|386`；`x86_64` 输出 `tts-kernel-android-amd64`）。

> **为什么 Android 版必须用 CGO**：Android 没有 `/etc/resolv.conf`，纯 Go 解析器无法解析域名；
> CGO 会使用 bionic 的 `getaddrinfo`（经 Android netd 解析）。C++ 运行时用 `-static-libstdc++` 静态链接，
> 产物只依赖系统库 `libc/libm/libdl/liblog`，使用 Android linker（`/system/bin/linker64`），可在 Android 8+ arm64 设备上直接运行。

### 默认下载目录与修改接口

- **Android 版默认下载目录**：`/storage/emulated/0/Download/`（其它平台仍为当前目录 `.`）。
- 修改默认下载位置（优先级从高到低）：
  1. 单次参数：`tts-kernel fetch <url> --dir <目录>`；`tts-kernel serve --dir <目录>`（之后未指定 `options.dir` 的任务都用它）
  2. 环境变量：`TTS_DIR=<目录>`（兼容旧 `DSH_DL_DIR`）（fetch / serve 都生效）
  3. 持久化配置：`tts-kernel dir <目录>`（写入 `<stateDir>/config.json`；可用 `TTS_CONFIG=<文件>` 指定配置路径（兼容旧 `DSH_DL_CONFIG`））
     - `tts-kernel dir`：查看当前默认下载目录；`tts-kernel dir --json` 输出 `{"dir":"...","source":"..."}`
     - `tts-kernel dir --set <目录>`：同上（等价于 `tts-kernel dir <目录>`）
     - `tts-kernel dir --reset`：清除已保存的设置，恢复平台默认目录
  4. 平台默认：Android → `/storage/emulated/0/Download/`；其它平台 → `.`
- **目录白名单约束（供宿主插件调用）**：`serve --allow-dir <目录>`（可重复）会把 `serve` 的默认目录、`setdir` 以及未显式指定 `options.dir` 的 `add` 限制在这些目录内（词法路径与 realpath 都必须在白名单内）。不传 `--allow-dir` 时独立运行模式不受限。插件 `dsh-chunk-download` 会自动传入 `--allow-dir`（可用配置 `passAllowDir: false` 关闭）。
- **NDJSON serve 接口**（供其他生态/宿主程序调用）：
  - `{"op":"getdir"}` → `{"ev":"dir","dir":"...","source":"..."}`
  - `{"op":"setdir","dir":"/path"}` → 设置并持久化默认下载目录，之后未带 `options.dir` 的 `add` 使用它；
    `{"op":"setdir","dir":""}` 清除设置并恢复平台默认
- **Go 库接口**：`engine.Config{DefaultDir: "..."}`；运行时可用 `eng.SetDefaultDir(dir)` / `eng.DefaultDir()`。
- Android 上若 `HOME` 未设置或为 `/`（如 adb shell），状态/配置目录回退到 `/sdcard/.dsh/tts-kernel`；
  仍可通过 `--state <目录>` 或 `TTS_CONFIG=<文件>` 覆盖。

## 预编译二进制（GitHub Releases）

Release 页面提供各平台预编译二进制（除 Android 版使用 CGO 解析器外，其余为 `CGO_ENABLED=0` 静态二进制，`-trimpath -s -w`）：

| 平台 | 资产 |
| --- | --- |
| Linux arm64 / amd64 | `tts-kernel-linux-arm64` / `tts-kernel-linux-amd64` |
| Linux 386 / x86（32 位；插件 0.5.4+ 自动选择） | `tts-kernel-linux-386` |
| macOS arm64 / amd64 | `tts-kernel-darwin-arm64` / `tts-kernel-darwin-amd64` |
| Windows amd64 | `tts-kernel-windows-amd64.exe` |
| Windows 386 / x86（32 位；插件 0.5.4+ 自动选择） | `tts-kernel-windows-386.exe` |
| Android arm64-v8a（`GOOS=android GOARCH=arm64`，CGO/bionic 解析器；供非 DSH 生态使用） | `tts-kernel-android-arm64` |
| Android x86_64（`GOOS=android GOARCH=amd64`，CGO/bionic 解析器；供模拟器/非 DSH 生态使用） | `tts-kernel-android-amd64` |

> Android 版使用 Android linker（`/system/bin/linker64`），在 Android 8+ arm64 设备上可直接运行；
> 构建请用 `scripts/build-android.sh`（自动设置 CGO/NDK 并加 `-checklinkname=0`）。DSH 插件本身不使用这个平台，仅用于扩展其他生态。

下载地址形如 `https://github.com/CXk253-chenxing/tts-kernel/releases/latest/download/tts-kernel-linux-amd64`。
配套插件 `dsh-chunk-download` 在找不到内核二进制时会**自动从这里下载并缓存**（`~/.dsh/chunk-download/bin/<platform>/tts-kernel`），
也可手动下载后放到 PATH 或配置 `kernel` / `TTS_KERNEL`（旧 `DSH_DL_KERNEL` 仍兼容）。

> 下面按 M0–M6.6 记录开发过程、设计取舍与实测数据。

## M6.6：千兆网络优化

- **HTTP 协议自动选择**（默认）：下载前用最后 64–256KB 小样本分别走 HTTP/1.1 与 HTTP/2 测速，H2 快 1.1x 以上才选 H2。
  实测：Aliyun 对 H1 限到 ~75KB/s（H2 12–18MB/s，aria2 在 Aliyun 直接报错）；npmmirror 反过来 H2 只有 2MB/s（H1 15–23MB/s）。
  可用 `Options.HTTPMode` / `--http2` / `--http1` 强制。
- **慢启动改为立即并发**：起步直接开满 target 连接（原来是 1 个起步翻倍），小文件（27.8MB）快 15–25%
- **默认 16 连接、hostLimit 32**（原 8 / 16），`--conn 32` 可直接用
- 千兆实测（92MB node 源码包）：Go **10.6–23.5 MB/s**（4 个国内源），aria2 对照 9.6–10.9 MB/s（Aliyun 上 aria2 直接失败）

## M6.4：全量实测修复（非 VPN 家庭网络）

- **HLS/DASH/HTTP 分片读取加空闲超时**（`DefaultIdleTimeout=45s`）：某分片连接卡死时不再永久阻塞（实测 HLS Mux 源 63/64 分片卡住 >280s）；
  空闲超时后关连接 → 走重试逻辑。修后同源 4s 完成 21.4MB
- **FTP 取消响应**：ctx 取消时关闭数据流（之前 `Retr` 数据流 Read 卡住时取消无效）
- **`--max-bandwidth`（`Options.MaxBandwidth`）**：HLS 主清单选变体 / DASH 选表示的带宽上限（0=最高；全超限时取最低），带单测
- CLI 直播进度改为显示"已下载 N（总长未知）"
- 全量实测（关 VPN）：HTTP+sha256、Metalink 双镜像、FTP、SFTP、HLS VOD（Mux）、HLS live、DASH A/V（Akamai SegmentTemplate + ffmpeg mux）、
  BT、ED2K（EPUB 39s 完成）、多源镜像、自动镜像、暂停续传 + sha、全局限速、批量、AutoProxy（境外走代理/境内直连/强制代理）全部通过

## M6.3：ED2K 真正可用（server.met + KAD 引导）

- 问题：`goed2k` 的 DHT 默认**没有引导节点**，日志 `dht source search skipped: no bootstrap nodes`；内置默认 ED2K 服务器里只有 1 个可连
- 修复：下载时自动拉
  - `https://upd.emule-security.org/server.met` → `ConnectServerMet()`（失败回退内置默认服务器）
  - `https://upd.emule-security.org/nodes.dat` → `LoadDHTNodesDat()`（KAD 引导，实测 live nodes ≈45 / known ≈161）
  - 可用 `Options.ED2KServerMetURL` / `Options.ED2KNodesDatURL` 覆盖；显式 `ED2KServers` 时不拉 server.met
- `cmd/ed2kdebug`：连服务器 + 拉 nodes.dat + 打印 peer/DHT 状态的排查小工具
- 实测：goed2k 集成测试里的 434,885 字节 EPUB 链接，**45s 完整下载**（3 个真实 peer，server+dht 找到），MD5 = `edc6bfb8…` 与测试值一致

## M6.2：默认传输改为 HTTP/1.1（实测）

- 家庭网络实测（npmmirror 27.8MB，16 连接）：**HTTP/2 9.1 MB/s，HTTP/1.1 12.8 MB/s**，Node 旧引擎 ~13.4 MB/s，aria2 波动大（2.4–13.4）。
  HTTP/2 单连接多路复用对「并发 Range 分片」反而受限 → **默认 HTTP/1.1**，`--http2` 可选（新开关，旧 `--http1` 已去掉）
- 另一发现：`http1Transport` 需要把 TLS ALPN 设为 `http/1.1`，否则服务器仍协商 h2 导致报错（已修）
- 8.4MB 文件三方均在 6–7 MB/s（受网络限制，差别在噪声内）

## M6：补全项

- **ED2K**（`goed2k`，MIT；`Options.ED2KServers` / 默认服务器；KAD 走 `EnableDHT`）：`ed2k://|file|…|/` 下载；
  进度来自库的 `TransferStatus.TotalDone`；**限速/断点续传由库管理**（我们的 `SpeedLimit` 对 ED2K 不生效）
- **HLS 直播**：没有 `EXT-X-ENDLIST` 时轮询 playlist，按 media sequence 增量下载并顺序写入；
  出现 ENDLIST 正常收尾；60s 无新分片报错
- **DASH `$Time$`**：支持 `<SegmentTimeline><S t d r/></SegmentTimeline>`（`$Time$`、`$Time%0Nd$`），`r=-1` 用
  `mediaPresentationDuration` 推算；`$Number$`/`$RepresentationID$`/`$Bandwidth$` 同前
- **DASH 音视频双轨**：video 与 audio 两条 AdaptationSet 都下（并发）；有 ffmpeg 就 `-c copy -movflags +faststart` 合成；
  没有/失败则保留 `<base>.video.mp4` + `<base>.audio.m4a`（`Task.Files` 记录）
- **BT**：`Options.BTFiles` 选择性下载（只下指定文件下标）；`BTSeed/BTSeedTimeMs/BTSeedRatio` 下载后做种；
  限速优先任务级，否则引擎级共享 `btGlobal`（`--global-rate` / serve `limit` 同步更新）
- **镜像按实测延迟排序**：镜像探测时的耗时决定顺序
- **境内外代理自动分流**：`Options.AutoProxy` + `Options.Proxy`；`Config.OverseasHosts`（默认内置 github/google/npm/pypi 等常见境外域名），
  境外走代理、境内直连；`--auto-proxy` / `--overseas-host`

## M5.1 集成校验与修复（把各协议真正接进同一套机制）

- **限速贯通**：HLS/DASH 分片下载接入 `throttle`（全局+任务）；BT 接入 anacrolix `DownloadRateLimiter`（按 `Options.SpeedLimit`）
- **进度计数归零**：单流回退 / HLS / DASH 重新开始时 `done` 清零（之前暂停后再跑会累加导致百分比 >100%）；单流重跑同时截断 `.part`
- **同名并发任务竞态**：批量加同一个文件（无 name）时，`uniqueName` 检查与占用存在竞态 → 两任务写同一个 `.part`，一个失败。
  改为引擎级 **`reserveName`**（保留表 + 文件系统双检查），同批同名任务自动得到 `name (1)` 等不同名
- **网络 e2e（真实 CDN）**：批量 add 2 个相同 URL → 2.5s 后 `kill -9` → `serve --resume` → 两任务都续传完成、两个不同文件名、内容完整
- 新增测试：`TestHLSSpeedLimitApplied`、`TestAutoMirrorPrefix`、`TestSameNameTasksGetDistinctFiles`（共 **27** 个）

## M5：BitTorrent（.torrent / magnet）

- 基于 `github.com/anacrolix/torrent`：`.torrent`（HTTP 拉取后 `metainfo.Load`）与 `magnet:?xt=...`
- 开启 DHT（`NoDHT=false`）与 tracker；默认下载全部文件到 `dir`（多文件 torrent 落到 `dir/<torrent名>/...`）
- 关闭 UPnP 端口映射噪音；`Options.BTPeers`（`host:port` 列表）可手动加 peer（内网/无 tracker 场景、测试用）
- 进度：`t.BytesCompleted()` → `done`，`t.Length()` → `total`；完成后关闭客户端（不做种）
- 限制：不做种/上传（`NoUpload=true`），选择性下载文件、限速（BT 也走 `SpeedLimit`? 未接 anacrolix limiter——**待做**）v1 暂未支持
- 测试：本地 seeder + 手动 peer 的 `.torrent` 端到端下载（内容 sha 一致）通过
- 备注：引入 BT 后二进制从 ~11 MB 涨到 ~27 MB（anacrolix + sqlite 依赖）

## M4：HLS / DASH

- **HLS（`.m3u8`）**：主清单→选最高 BANDWIDTH 的变体；媒体清单解析 `EXT-X-MAP`（init）、
  `EXT-X-KEY`（AES-128，IV 显式或按序号）、`EXT-X-BYTERANGE`（Range 请求）、`EXT-X-MEDIA-SEQUENCE`；
  分片按连接数并发下载 → 解密 → 顺序拼接成单文件；`#EXT-X-ENDLIST`（VOD）；直播流暂不支持（明确报错）
- **DASH（`.mpd`）**：选最高码率 Representation（优先 video）；`SegmentTemplate`
  （`$Number$` / `$Number%0Nd$` / `$RepresentationID$` / `$Bandwidth$` / `initialization`）与 `SegmentList`、
  `BaseURL` 继承、`mediaPresentationDuration` 推算段数；init + 分片并发 → 拼接
- `Auto-detected`：`.m3u8` / `.mpd` URL 自动分派；任务 `protocol` 记录 hls/dash
- 限制：直播流、`$Time$` 模板、A/V 多轨合并（DASH 只取一条 AdaptationSet）、DRM（Widevine 等）暂不支持
- 测试：HLS 普通/主清单选最高码率/AES-128 解密、DASH SegmentTemplate —— 全部通过

## M2：多源镜像 / Metalink / FTP / SFTP

- **多源镜像**（`Options.Mirrors` / `--mirror` / `mirrors`）：镜像先探测，只接受「支持 Range 且总长一致」的；
  每个分片按尝试序号轮换主源/镜像；**主源探测失败会自动从镜像里选一个能用的**（并替换任务 URL）
- **Metalink（RFC 5854 `.meta4`）**：解析 `<file>/<size>/<hash>/<url priority>`，展开成任务；
  第一个 URL 作主源、其余作镜像；sha-256 自动用于校验；`AddAuto` 自动识别 `.meta4/.metalink`
- **FTP / FTPS**（`github.com/jlaffaye/ftp`）：匿名/账号密码、SIZE、`REST` 断点续传、FTPS 显式 TLS
- **SFTP**（`github.com/pkg/sftp` + `golang.org/x/crypto/ssh`）：密码（URL）或私钥（`?key=/path`），断点续传
- CLI：`--mirror <url>`（可重复）；`detect`/`protocols` 中 ftp/ftps/sftp 标记为已实现
- 测试：本地最小 FTP 服务器、SSH/SFTP 服务器、双源镜像故障切换、Metalink 解析与下载 —— **15 个测试全过**

## M1.1：续传校验 + 协议探测

- **续传校验**（`--verify-resume`）：每段完成后记录其 SHA-256，续传前逐段校验，坏段只重下该段；
  同时校验 `.part` 是否存在/够长、分段边界、clamp `Done`，以及 ETag/Last-Modified/Total 是否变化
- **协议探测**：`DetectProtocol(url)` 统一识别 http/https/ftp/ftps/sftp/magnet/ed2k/torrent/metalink/hls/dash；
  `ProbeURL` 按协议分派（当前只有 http/https 真正探测，其余返回 `UnsupportedProtocolError` 并把协议记到任务上）；
  `tts-kernel detect <url>` 打印探测结果；`tts-kernel protocols` 列出协议支持状态（后续 M2/M3/M4 直接往里填）
- `list` 事件返回带运行期 `done` 的任务视图（进度百分比正确）；`downloaded` 也会持久化（单流任务重启后进度不丢）

## M1 已完成（在 M0 之上）

- **慢启动**：1 个连接起步，收到首批数据即翻倍（1→2→4→8→16），上限 = 连接数 / 每主机连接数
- **工作窃取**：空闲 worker 会从「预计还需 > 3s」的最慢连接手里抢走一半剩余区间（≥512KiB）
- **每主机连接上限**（默认 16，跨任务共享半信号量）；收到 **429** 后暂停扩张 10s 并按 `Retry-After` 退避
- **队列**：`Config.MaxConcurrent` 限制同时下载数；`Options.Priority` 数字大优先（同优先级先来先跑）
- **代理** `Options.Proxy` / `--proxy`；**自定义请求头 / Cookie** `Options.Headers` / `--header`；`--user-agent`
- **全局限速** `--global-rate`；任务级 `--rate`
- **`serve` 模式**：NDJSON over stdio —— `add / pause / resume / cancel / list / limit / shutdown`，事件 `progress / state / added / ok / error`；`--resume` 启动时自动恢复
- 每任务 HTTP 客户端按代理配置隔离；连接槽位跨任务共享

## M0 已完成

- HTTP(S) 多连接分片下载（Range；片数 ≤ 连接数；最小片 1 MiB，可调）
- 探测：单次 `Range: bytes=0-0` 拿 total / ETag / Last-Modified / 文件名
- 断点续传：`.part` + 每任务 JSON 状态（原子写、1s 节流）；`If-Range` 校验，远端变了自动重下
- 暂停 / 继续 / 取消；完成后原子改名
- 令牌桶限速（全局 + 单任务，预支+等待，多 goroutine 不塌缩）
- SHA-256 校验（完成时流式校验，可续）
- 单流回退（服务器不支持 Range 时）
- 失败分片重试（指数退避 + `Retry-After`）
- CLI：`tts-kernel fetch <url> [--dir --name --conn --min-seg --rate --sha256 --retries --json]`

## serve 模式（插件接入用）

```bash
./tts-kernel serve --state ~/.dsh/tts-kernel --max-concurrent 3 --global-rate 0
# stdin 一行一条命令：
{"op":"add","url":"https://x/y","options":{"dir":"/tmp","name":"y","connections":16}}
{"op":"pause","id":"dl_..."} / {"op":"resume","id":"..."} / {"op":"cancel","id":"..."}
{"op":"list"} / {"op":"limit","rate":1048576} / {"op":"shutdown"}
# stdout 一行一条事件：
{"ev":"added","id":"dl_..."}
{"ev":"progress","id":"dl_...","total":...,"done":...,"speed":...}
{"ev":"state","id":"dl_...","status":"completed"}
```

## 用法

```bash
go build -o tts-kernel .
./tts-kernel fetch "https://example.com/file.zip" \
  --dir ./downloads --conn 16 --min-seg 1048576 --rate 0 --sha256 <hex> --json
```

`--json` 时往 stdout 打 NDJSON 事件：`{"ev":"progress","id":..,"total":..,"done":..,"speed":..}` / `{"ev":"state",...}`。

## 实测（8.4 MB 文件，16 连接，同网络同一时段）

| 内核 | 耗时 | 速率 |
|---|---|---|
| Node 旧引擎（128×64 KiB 片） | 1.34–1.63s | 5.1–6.1 MB/s |
| Go 内核 M0（无慢启动，16 conn / 512K 片） | 0.87–1.12s | 7.5–9.6 MB/s |
| Go 内核 M1（慢启动+窃取，16 conn / 512K 片） | 1.22s | 6.90 MB/s |
| aria2c `-x16 -s16 -k1M`（与上面同一时段） | 1.07s | 7.84 MB/s |

> 网络波动大（CDN 会突发/限流），数字是同一时段两两对比看的：M1 已经逼近 aria2（~88%）。
> 小文件下慢启动有启动开销，后续可加「首包快则直接拉满」的启发式。

（aria2 的 `-k512K` 那次 0.04s 是异常值，忽略。）

## 代码结构

```
main.go                       CLI
internal/engine/
  types.go                    任务/事件/选项
  engine.go                   任务生命周期、状态持久化、事件
  segment.go                  分片规划、Content-Range 解析/校验
  limiter.go                  令牌桶
  http.go                     探测、分段下载、单流回退、校验
  engine_test.go              分片/Range/分段下载/单流/暂停续传
```

## 路线

M0 ✅ → M1（慢启动/窃取、队列、代理、每主机连接上限）→ M2（镜像/Metalink/FTP/SFTP）→ M3（HLS/DASH）→ M4（BT）→ M5（插件接入 + 扩展 API: resolver/parser）


## 许可

**MIT**（见 `LICENSE`）。第三方库保持各自许可：goed2k（MIT）、jlaffaye/ftp（BSD）、pkg/sftp（BSD）、
anacrolix/torrent（MPL-2.0，库依赖）、golang.org/x/*（BSD）。
