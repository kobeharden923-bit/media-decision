# Decision Hub

面向个人与家庭媒体库的本地视觉筛选决策中心：**PC 测试 + 手机优先 + 群晖 DS920+**。使用纯 Go（`CGO_ENABLED=0`、`modernc.org/sqlite`）实现后端，内嵌零外部依赖的离线响应式 Web 控制台（未来可供 Phase 2 手机 App WebView 直接复用）。

## 主要能力

- 多源管理：本地目录扫描（本地/PC/NAS 挂载）、手机批量同步与预览帧上传、文件夹/时间窗/媒体类型范围筛选。
- 规则模板：Brief 自动生成检测项、模板 CRUD、Keep/Reject/Exclude 阈值滑块与实时 reroute。
- 后台并发筛选任务：暂停/继续/取消、SSE 实时进度与决策推送、页面刷新自动恢复任务状态。
- 服务端分页与单检测项分数筛查、人工快速分流（`1/2/3`）、方向键切图、关键帧查看、Raw Decision 查看。
- 安全清理：本地隔离区（可恢复/彻底删除）、手机待删队列与 ack 回执、两阶段查重、JSON/CSV 导出。
- 局域网鉴权（`auth_token`）与手机配对地址展示。

## 启动

```bash
go build -o hub ./cmd/hub
./hub --host 127.0.0.1 --port 8787 --data ./.decision_studio
```

局域网供手机访问：

```bash
./hub --host 0.0.0.0 --port 8787 --data ./.decision_studio --magpie http://127.0.0.1:3425 --token magpie
```

启动日志会打印本机/局域网访问地址与 `auth_token`；非回环访问时在页面输入该令牌即可（保存在浏览器本地）。设置页可配置决策协议（Native Decision / OpenAI Vision）、生成模型、并发数、抽帧数与缓存上限。

## 手机模拟器联调

```bash
go build -o sim-mobile ./cmd/sim-mobile
./sim-mobile --hub http://127.0.0.1:8787 --dir /path/to/phone/photos --name TestPhone
# 在 Web 控制台创建删除队列后执行：
./sim-mobile --hub http://127.0.0.1:8787 --dir /path/to/phone/photos --name TestPhone --execute-delete
```

模拟器会复用/创建同名 `mobile` 源、扫描目录并分批同步元数据、为缺失预览生成 512px 帧并上传，最后拉取待删队列。`--execute-delete` 会将文件安全移入 `<dir>/.sim_mobile_recently_deleted/<rel_path>` 并调用 ack 回执。

## 群晖 DS920+ / Linux amd64 交叉编译

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o /tmp/media-decision-hub-linux ./cmd/hub
```

将产物复制到群晖后运行：`./media-decision-hub-linux --host 0.0.0.0 --port 8787 --data /volume1/docker/decision-hub`。

## 目录结构

```
cmd/hub/               Hub 服务入口（HTTP 服务、优雅关闭）
cmd/sim-mobile/        PC 端手机模拟器 CLI
internal/server/       HTTP API、鉴权/CORS 中间件与集成测试
internal/store/        SQLite WAL 持久层
internal/media/        扫描、预览抽帧缓存、两阶段查重
internal/quarantine/   安全隔离区（原子 manifest、恢复/彻底删除）
internal/decision/     D1 / OpenAI 决策引擎、路由、Brief 生成检测项
internal/jobs/         后台并发任务引擎与 SSE Broker
internal/protocol/     共享 JSON 协议结构
web/static/            离线响应式 Web 控制台（index.html、styles.css、js/*.js）
```

## 测试

```bash
go test -v -race ./...
go vet ./...
```
