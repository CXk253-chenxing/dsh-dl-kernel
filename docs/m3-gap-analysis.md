# M3：对照竞品补缺口

对照对象（2026-12 拉取的 README/源码）：
- **@leisureyu/dsh-smart-dl**：aria2 内置 + curl 回退；`mirror:"auto"` 同源校验+延迟排序；批量 50 条 + 单条超时 + 整批限速；后台执行；摘要 MD5/SHA-1/256/512 + SRI；进度面板；失败项一键重试
- **zhanghuqqqq/dlx-downloader**：curl 分块队列 1–16 worker、chunk 内自愈、mirrors[] 故障切换、JSONL journal、临时文件+原子改名；面板每 worker 进度条/可拖动/引用/open-folder/clear-all/跨会话历史
- **@having5548/dsh-downloader**：境外走代理、境内直连；多线程+工作窃取；**失败不留残骸**；代理节点自包含

## 缺口与处理

| 竞品功能 | 我们之前 | 本轮处理 |
|---|---|---|
| 多算法摘要（MD5/SHA-1/256/512），裸 hex / `algo:hex` / SRI | 只有 sha256 裸 hex | ✅ `Options.Checksum` + `parseChecksum`，`--checksum` |
| 校验算法/hex 预检、失败即失败并带原因 | 只有 sha256 | ✅ |
| 单条超时 `timeoutMs` | 无 | ✅ `Options.TimeoutMs`，失败信息 `timeout after Nms` |
| 失败后一键重试 | 只能 resume | ✅ `Engine.Retry` + serve `retry`（failed/canceled/paused） |
| 失败不留残骸 | 失败保留 `.part` | ✅ `Options.CleanupOnFailure`（默认仍保留以便续传） |
| 批量任务（一条失败不影响其余） | 逐条 add | ✅ serve `add` 接受 `urls[]` |
| 镜像 `mirror:"auto"` | 手动 mirrors | ✅ `Options.AutoMirror` + `Config.MirrorPrefixes`；探测同源（Range+总长）才采用 |
| 镜像按延迟排序 | 无 | ⏳ 待做 |
| 进度面板（每 worker 条、可拖动、历史、引用、open-folder、clear-all） | 调试插件只有胶囊+列表 | ⏳ UI 阶段 |
| 工具卡 / systemPrompt / 后台执行语义 | 旧插件有，新插件未做 | ⏳ 宿主插件阶段 |
| 凭据不进 argv | serve 走 stdin（✓）；CLI `--header` 在 argv（仅调试） | 备注 |
| 协议白名单在发请求前 | ✅ 已有 | ✅ |
| 境内外自动分流代理 | 手动 `Proxy` | ⏳ 需要节点管理 |
| chunk 自愈 / 断点重试 | 段级重试 + Retry-After + 逐段 hash | ✅ 等价 |
| JSONL journal / 原子临时文件 | JSON 状态 + `.part` 原子改名 | ✅ 已有 |
| 跨会话历史 | `ListViews` 带状态 | ⏳ UI 阶段 |

## 本轮新增测试
- `TestParseChecksumFormats`、`TestChecksumVerifyDownload`（md5 / SRI / 错误摘要）
- `TestTimeoutAndCleanup`（超时 → failed → `.part` 被删）
- `TestRetryFailedTask`（503 失败 → Retry → 成功）

测试总数 **19**，全部通过。
