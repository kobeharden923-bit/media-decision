# Phase 3 实施规划：群晖 DS920+ `nas-agent`

> 状态：规划已定稿，待用户确认后开始实施（建议由 `pi-工具人` 在独立 worktree 执行，Lead 负责 Code Review 与独立验收）。
> 基线：`main` 分支 [`454e28d`](../README.md)（已完成 Phase 1 Go Decision Hub 与 Phase 2 MyGo 手机端 + 原生相册插件）。

---

## 一、背景与目标

针对群晖 **DS920+**（Intel Celeron J4125、Linux x86_64、Synology Photos 存量几十万张照片/视频、数百 GB 数据）的分类筛选与安全清理需求，补齐三端统一架构中的最后一环：

- **本地 / PC 测试源（`local`）**：Phase 1 已完成，负责桌面目录验证与调试。
- **手机端源（`mobile`）**：Phase 2 已完成，负责 Synology Photos 备份前先删手机垃圾。
- **群晖 NAS 源（`nas_agent`）**：Phase 3 目标，实现**“几十万文件、几百 GB 零拖垮局域网”**的存量筛选与隔离区安全清理。

核心原则与 Phase 1 / Phase 2 保持一致：
1. **只筛选、分类、安全清理（移入 `.decision_studio_trash` 隔离区 / 恢复 / 二次确认彻底删除）与两阶段查重**，不移动业务目录、不改原文件名。
2. **算力分离**：J4125 不跑大模型；所有 AI `d1` / Vision 决策、Brief 生成和 SQLite WAL 数据库全部留在 Mac Mini 的 Decision Hub 上。
3. **零外网依赖**：`cmd/nas-agent` 属于根 Go 模块，**无 SQLite / 无 CGO / 无 UI 依赖**，支持 `GOOS=linux GOARCH=amd64 CGO_ENABLED=0` 编出纯静态单文件二进制直接跑在群晖 DSM 上，同时提供 Docker 部署方案。

---

## 二、总体架构与职责分工

```text
+-----------------------------------+          LAN HTTP (Bearer agent_token)          +---------------------------------------+
|   Mac Mini: Decision Hub          | <----------------------------------------------> |   群晖 DS920+: nas-agent              |
|   (cmd/hub, SQLite WAL + mlx d1)  |                                                  |   (cmd/nas-agent, 无 SQLite / 无 CGO) |
+-----------------------------------+                                                  +---------------------------------------+
| - 管理 local / mobile / nas_agent |  1. POST /agent/v1/scan/start -----------------> | - 后台增量扫盘 (每 1000 条推回 Hub)   |
| - 接收 POST /api/v1/nas/{id}/sync | <----------------- 分批推送元信息与 seen_gen     | - 跳过 @eaDir/#recycle/@tmp 等系统目录|
| - 任务 Runner 调 Agent 拉 512px 帧|  2. POST /agent/v1/frames -------------------> | - 按需就近 ffmpeg 抽帧 (默认 2 并发)   |
| - 运行本地 mlx-serve d1 打分落盘  |  3. GET  /agent/v1/media (Range 206) --------> | - 原视频 Range 206 流式直出            |
| - SQL 查重聚合同 size 候选路径    |  4. POST /agent/v1/hashes -------------------> | - 就近算 quick_hash (64KB) 与 SHA-1   |
| - 透传隔离区移入/恢复/彻底删除    |  5. POST /agent/v1/trash|restore|purge ------> | - 同盘移入/恢复/删 .decision_studio_trash|
+-----------------------------------+                                                  +---------------------------------------+
```

### 职责边界
- **NAS Agent（运行于 DS920+，默认监听 `--listen 0.0.0.0:8790`）**：
  - 仅挂载并锁定一个 `--root`（例如 `/volume1/photo`），所有请求路径必须在 `--root` 内且禁止越权访问 `.decision_studio_trash`。
  - 所有管理接口强制校验 `Authorization: Bearer <agent_token>`（使用 `subtle.ConstantTimeCompare`）。
  - 复用根仓库既有包：`internal/protocol`、`internal/media`（`scanner.go`、`preview.go`、`dedup.go`）、`internal/quarantine`。
- **Decision Hub（运行于 Mac Mini）**：
  - 在 `sources` 表中复用已有的 `kind = "nas_agent"` 枚举（`protocol.SourceKindNASAgent`）。
  - `Source.DeviceInfo` 保存连接配置（`agent_url`、`agent_token_set`、`agent_token_masked`、可选 `agent_version`），**严禁把明文 `agent_token` 暴露在 `GET /api/v1/sources` 等读取接口响应中**（存放在独立内部配置/脱敏字段中）。
  - Web 控制台完全复用现有分页网格、单检测项筛查、快捷键 `1/2/3`、查重与隔离区弹窗。

---

## 三、群晖 DS920+ 专属避坑设计

1. **内置过滤群晖系统索引目录（避免“假重复”）**
   - Synology Photos / File Station 会在目录内生成大量 `@eaDir/<filename>/SYNOPHOTO_THUMB_*.jpg`、`#recycle`、`@tmp`、`@SynoResource`、`@SynoEAStream`。
   - `internal/media/scanner.go` 默认内置跳过上述系统目录（不仅靠手动配置 `exclude_dirs`），避免几十万缩略图污染媒体库和查重结果。
2. **几十万文件异步分批扫盘（防 HTTP 超时 & 错标 missing）**
   - Hub 触发 `POST /agent/v1/scan/start` 后 Agent 立即返回 `{accepted: true, scan_id, generation}`；
   - Agent 后台遍历 `--root`，每积累 **1000 条**调用 Hub `POST /api/v1/nas/{source_id}/sync`，整轮携带同一个固定 `seen_generation`；仅全部扫描完毕的最后一批携带 `complete: true`，由 Hub 调用 `MarkMissing(source_id, generation)` 清理已消失文件，并通过 SSE `source.scanned` / `nas.scan.progress` 实时通知前端。
3. **保护 DS920+ J4125 CPU 与磁盘 I/O**
   - **按需抽帧，绝不预抽全库**：不为几十万存量预先全量抽帧；仅在任务 `Runner` 评估或用户在详情检查器查看某文件时才按需向 Agent 请求 `/thumb` 或 `/frames`。
   - **并发限流**：Agent 默认 `--preview-workers 2`（可配置），`internal/media/preview.go` 改为使用实例字段控制信号量上限与可配置 `--ffmpeg` / `--ffprobe` 二进制路径（兼容群晖自带或套件中心如 `/var/packages/ffmpeg7/target/bin/ffmpeg`）。
   - Agent 自身预览缓存 `--cache-dir` 默认落盘在数据目录外或挂载卷指定位置，支持 LRU 容量上限（默认 `--cache-max-mb 1024`）。
4. **几百 GB 原图零拉网线的两阶段查重**
   - Hub `POST /api/v1/sources/{id}/duplicates` 针对 `nas_agent` 源：
     1. 先在 Hub 本地 SQLite 查出 `COUNT(size) >= 2` 且缺失 `quick_hash` 的候选资产 `rel_path` 列表；
     2. 仅把候选批次发给 Agent `POST /agent/v1/hashes {mode: "quick", paths: [...]}` 计算首尾 64KB 指纹并回写 Hub SQLite；
     3. 对 `(size, quick_hash)` 仍碰撞的资产再调用 `POST /agent/v1/hashes {mode: "sha1", paths: [...]}` 并回写；
     4. Hub 汇总分组返回前端，全程无需传输任何一张原图。
5. **Synology Photos 索引联动**
   - `.decision_studio_trash` 以 `.` 开头，Synology Photos 默认忽略；在彻底删除后界面给出轻量提示，提醒用户在 Synology Photos 中按需触发“重新索引”。
6. **Mac Mini 端双进程即可全链路实测**
   - 无需等到部署上群晖，在 Mac Mini 上同时运行 `./hub` 和 `./nas-agent --root /tmp/test_nas` 即可完整测试全部 LAN 协议、查重与隔离区链路。

---

## 四、核心 API 契约

### 1. NAS Agent 服务端接口（`/agent/v1/*`，需 Bearer `agent_token`）
| 方法与路径 | 说明 |
| :--- | :--- |
| `GET /agent/v1/health` | 返回 Agent 版本、运行平台、可用 `ffmpeg`/`ffprobe` 状态、已挂载 `root` 与当前扫盘状态 |
| `POST /agent/v1/scan/start` | 接收 `{hub_url, source_id, hub_token, exclude_dirs, complete}`，启动后台增量扫盘并分批推给 Hub（同时支持 `POST /agent/v1/scan/cancel`） |
| `GET /agent/v1/scan/status` | 查询当前/最近一次扫盘状态（`running`、`scanned`、`batches_sent`、`last_error`） |
| `GET /agent/v1/thumb?rel_path=...&max_width=512` | 就近生成并返回单张 JPEG 缩略图（支持本地缓存与 LRU） |
| `POST /agent/v1/frames` | 接收 `{rel_path, max_width, count}`，返回 `{frames: ["data:image/jpeg;base64,..."], duration, preview_key}` |
| `GET /agent/v1/media?rel_path=...` | 校验路径安全后通过 `http.ServeContent` 流式输出原图/原视频（完整支持 `Range` / `206` / `HEAD`） |
| `POST /agent/v1/hashes` | 接收 `{mode: "quick"\|"sha1", items: [{asset_id, rel_path, size, mtime}]}`，校验文件未变后就近计算哈希并返回 |
| `POST /agent/v1/trash` | 复用 `internal/quarantine.Manager.Trash`，将文件同盘移入 `<root>/.decision_studio_trash/<batch_id>/` |
| `GET /agent/v1/trash/list` | 列出 `<root>/.decision_studio_trash` 中所有 `active` 隔离记录 |
| `POST /agent/v1/restore` | 复用 `internal/quarantine.Manager.Restore`，恢复至原路径并清理空目录 |
| `POST /agent/v1/purge` | 复用 `internal/quarantine.Manager.Purge`，永久删除并统计释放字节 |

### 2. Hub 侧新增与扩展（`internal/server/` & `internal/jobs/`）
- **新增接口**：
  - `POST /api/v1/nas/{source_id}/sync`：接收 Agent 推送的增量元数据批（复用 `UpsertAsset` / `MarkMissing`），通过 SSE 推送 `source.scanned` / `nas.scan.progress`；
  - `POST /api/v1/sources/{id}/test-agent`：测试 Hub 到目标 `nas_agent` 的连通性、Token 鉴权与 `ffmpeg` 状态。
- **扩展已有接口支持 `kind == "nas_agent"`**：
  - `POST /api/v1/sources` & `GET /api/v1/sources`：创建 `nas_agent` 时校验 `agent_url` 合法性与持久化脱敏 `agent_token`（可在 `settings`/内部存储中安全保留，列表只返回 `agent_token_set` 与掩码）。
  - `POST /api/v1/sources/{id}/scan`：向对应 NAS Agent 发送 `/agent/v1/scan/start`（传入 Hub 本机可被 NAS 访问的回调地址，或配置中的 `hub_public_url`）。
  - `GET /api/v1/assets/{id}/thumb`、`/frames`、`/media`：对 `nas_agent` 源通过 HTTP Client 代理拉取并缓存或流式透传（`media` 透传 `Range` 请求头与 `206` 响应头）。
  - `jobs.Runner`：评估 `nas_agent` 资产时从 Agent 拉取 `/agent/v1/frames`（并可将帧写入 Hub 预览缓存供本地快速复用），再交给本地 `mlx-serve d1` / OpenAI Vision 打分落库。
  - `POST /api/v1/sources/{id}/duplicates`：对 `nas_agent` 源走「Hub SQL `size` 分组 → Agent `/agent/v1/hashes` 计算」两阶段流程。
  - `POST /api/v1/sources/{id}/trash`、`/restore`、`/purge` & `GET /trash`：对 `nas_agent` 源透传调用 Agent 对应接口，并同步更新 Hub SQLite `assets.state`（`trashed` / `active` / `purged`），同时严格保留 `manual_override == true && status == "kept"` 保护拦截。

---

## 五、分阶段实施里程碑

### Milestone 3A：NAS Agent 核心 + Hub `nas_agent` 全协议打通 + 单测与交叉编译
1. **媒体包改造**：
   - `internal/media/scanner.go`：内置跳过群晖系统目录（`@eaDir`、`#recycle`、`@tmp`、`@SynoResource`、`@SynoEAStream`），补充单元测试验证即使不填 `exclude_dirs` 也会跳过 `SYNOPHOTO_THUMB_*.jpg`。
   - `internal/media/preview.go`：`Previewer` 支持配置 `Workers` 并发上限、`FFmpegPath`、`FFprobePath`，保持对既有调用方完全向后兼容。
   - `internal/media/dedup.go`：复用 `HashPart` / `QuickHash` 导出函数供 `internal/nasagent` 直接调用，不重复实现哈希算法。
2. **NAS Agent 实现**：
   - `internal/nasagent/`：Server、Bearer Token 中间件、路径越权校验（封装复用 `quarantine` 边界逻辑）、后台异步扫描推送器、预览处理器、批量哈希处理器、隔离区处理器。
   - `cmd/nas-agent/main.go`：CLI 参数 `--listen`（默认 `0.0.0.0:8790`）、`--root`、`--agent-token`（未指定时自动随机生成并持久化到 `--data/agent.json` 方便 Docker 重启不变）、`--data`、`--cache-max-mb`（默认 `1024`）、`--preview-workers`（默认 `2`）、`--ffmpeg`、`--ffprobe`。
3. **Hub 侧适配**：
   - `internal/protocol/types.go`：补充 NAS 同步/哈希/Agent 健康检查 DTO。
   - `internal/store/sources.go` / `settings.go`：安全存储 `nas_agent` 密钥（或源级别凭据映射，不泄漏明文）。
   - `internal/jobs/runner.go` & `internal/server/handlers_*.go`：完整打通 `nas_agent` 扫描、抽帧评估、媒体 Range 透传、两阶段查重与隔离区。
4. **测试与编译验收**：
   - `internal/nasagent/nasagent_test.go`：单元测试覆盖鉴权、路径穿越拦截、群晖 `@eaDir` 跳过、Range 206 流、快速与完整哈希、隔离区移入/恢复/彻底删除。
   - `internal/server/server_test.go`：新增 `TestNASAgentSourceFullFlow`（真实 `nasagent.Handler()` 与 `server.Handler()` 通过内存 `RoundTripper` 双向直连，跑通：建源 → 测试连接 → 异步扫描同步 → Mock `d1` 后台筛选 → 拉取 Range 视频 → 两阶段查重 → 保护项拦截 → 移入隔离区/恢复/彻底删除）。
   - 验证 `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o /tmp/nas-agent-linux ./cmd/nas-agent`、`go test -count=1 -v -race ./...`、`go vet ./...`（同时确认 `mobile/` 回归通过）。

### Milestone 3B：Web 控制台适配 + 群晖部署产物 + 双进程实测
1. **Web 控制台适配（`web/static/`，零外网 CDN）**：
   - `sources.js` & `index.html`：新增来源支持选择「群晖 NAS Agent（`nas_agent`）」，提供 Agent URL、Agent Token（脱敏显示）、（可选）Hub 回连地址输入框与「测试 Agent 连接」按钮，支持触发异步扫描与实时进度显示。
   - `cleanup.js` & `inspector.js`：`nas_agent` 源无缝启用本地隔离区（移入 / 恢复 / 二次确认彻底删除）、两阶段查重、Range 视频播放器，并在彻底删除后提示用户可按需在 Synology Photos 触发重新索引。
2. **群晖部署产物与文档**：
   - `deploy/nas-agent/Dockerfile`：多阶段构建（`golang:1.24-alpine` 静态编译 `cmd/nas-agent` -> `alpine:3.21` + `ffmpeg`），非 root/可配 `PUID`/`PGID` 运行。
   - `deploy/nas-agent/docker-compose.yml`：适配群晖 Container Manager，映射照片目录卷与配置持久化卷，配置 `healthcheck`。
   - `README.md`：补充群晖 DS920+ 二进制直接运行与 Container Manager 部署步骤、群晖防火墙端口（`8790` / Hub `8787`）放行说明及 Synology Photos 联动提示。
3. **Mac Mini 双进程端到端冒烟验收**：
   - 使用 `ffmpeg` 在 `/tmp/md_p3_nas` 生成测试图与短视频并伪造 `@eaDir/SYNOPHOTO_THUMB_M.jpg`；
   - 启动真实 `hub`（`18787`）与 `nas-agent`（`18790`）双进程；
   - 验证创建 `nas_agent` 源 → 测试连接 → 异步扫描（确认 `@eaDir` 被跳过）→ `/thumb` & `/media` `Range 206` → `/duplicates` 两阶段查重 → `/trash` & `/restore` & `/purge` 全通，清理临时文件与进程。

---

## 六、待确认项（开始执行 Milestone 3A 前再确认即可）

1. **群晖部署偏好**：你到时候在 DS920+ 上更倾向直接跑 **Container Manager (Docker)** 还是 **SSH 直接跑单文件二进制**？（方案两者都提供，不影响开发，只决定部署文档的默认推荐方式。）
2. **执行方式**：启动时继续交由 `pi-工具人` 在 worktree `curious-hamilton` 分 Milestone 3A / 3B 执行、由 Lead 做 Code Review 与独立验收。
