# dsh-dl —— DSH 下载内核（Go）

> 给 DSH 下载插件用的独立内核进程（sidecar）。当前进度：**M0**。

## M0 已完成

- HTTP(S) 多连接分片下载（Range；片数 ≤ 连接数；最小片 1 MiB，可调）
- 探测：单次 `Range: bytes=0-0` 拿 total / ETag / Last-Modified / 文件名
- 断点续传：`.part` + 每任务 JSON 状态（原子写、1s 节流）；`If-Range` 校验，远端变了自动重下
- 暂停 / 继续 / 取消；完成后原子改名
- 令牌桶限速（全局 + 单任务，预支+等待，多 goroutine 不塌缩）
- SHA-256 校验（完成时流式校验，可续）
- 单流回退（服务器不支持 Range 时）
- 失败分片重试（指数退避 + `Retry-After`）
- CLI：`dsh-dl fetch <url> [--dir --name --conn --min-seg --rate --sha256 --retries --json]`

## 用法

```bash
go build -o dsh-dl .
./dsh-dl fetch "https://example.com/file.zip" \
  --dir ./downloads --conn 16 --min-seg 1048576 --rate 0 --sha256 <hex> --json
```

`--json` 时往 stdout 打 NDJSON 事件：`{"ev":"progress","id":..,"total":..,"done":..,"speed":..}` / `{"ev":"state",...}`。

## 实测（8.4 MB 文件，16 连接，同网络同一时段）

| 内核 | 耗时 | 速率 |
|---|---|---|
| 本内核（min-seg 1 MiB） | 1.12s | 7.51 MB/s |
| 本内核（min-seg 512 KiB） | 0.87s | 9.61 MB/s |
| aria2c `-x16 -s16 -k1M` | 0.69s | 12.21 MB/s |
| Node 旧引擎（128×64 KiB 片） | 1.34–1.63s | 5.1–6.1 MB/s |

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
