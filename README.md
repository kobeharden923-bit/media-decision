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

## 手机 App 与工作流

手机客户端（[mobile/](file:///Users/chen/Projects/media-decision/mobile)）定位为轻量三页端（**相册** / **待删** / **连接**），与电脑端 Web 控制台彻底分离：

1. **相册**：默认读取手机系统相册，支持按相册浏览与「勾选同步相册」，将元数据与预览帧同步给 Hub。
2. **扫码自动配对（连接页）**：电脑 Web 控制台顶部点击「手机配对」或「设置」会展示离线生成的配对二维码，手机扫码或粘贴口令即可自动完成地址与 `auth_token` 配对。
3. **待删**：在电脑 Web 控制台完成 AI 筛选、复检并提交待删队列后，手机端「待删」页展示数量角标与预览图，点击**「确认移入系统回收站」**即可唤起系统回收站确认框并自动回执 Hub。

## 云端打包与安装（GitHub Actions）

无需本机安装 Xcode 或 Android Studio / NDK，推送到 GitHub 即可免费通过 GitHub Actions 云端打包（默认仅构建 Android APK 与 Decision Hub；iOS 构建按需开启）：

1. **推送代码**：首次推送建议只推送 `main`（不要使用 `--all`，避免推送本地临时分支）：

   ```bash
   git push -u origin main
   ```

2. **触发打包**：
   - 手动触发：在 GitHub 仓库 **Actions → Build & Release → Run workflow** 中运行，默认仅打 **Android APK** 与 **Decision Hub** 二进制；如确需构建未签名 iOS `.ipa`，可在触发弹窗中勾选 `build_ios=true`。
   - 打 Tag 自动发版：

     ```bash
     git tag v1.0.0 && git push origin v1.0.0
     ```

3. **Android 安装与可选固定签名**：
   - 直接下载产物 `decision-studio-<version>-android-arm64.apk` 在手机安装（或手动触发时选择 `android` 全架构包）。
   - 未配置签名 Secrets 时会使用 CI 临时 Debug 密钥，后续新版本需要卸载旧版再装；若需**覆盖升级保留配对配置**，只需生成一次固定 Keystore 并配置到 GitHub Repository Secrets：

     ```bash
     keytool -genkeypair -v -keystore release.jks -alias decision-studio -keyalg RSA -keysize 2048 -validity 10000
     base64 -i release.jks | pbcopy
     ```

     在 GitHub 仓库 **Settings → Secrets and variables → Actions** 中添加 `ANDROID_KEYSTORE_BASE64`、`ANDROID_KEYSTORE_PASSWORD`、`ANDROID_KEY_ALIAS`（如 `decision-studio`，可选）、`ANDROID_KEY_PASSWORD`（可选，默认同 keystore 密码）。`release.jks` 已被 `.gitignore` 忽略，请勿提交到仓库。

4. **iOS 侧载安装（未签名 `.ipa`，可选开启 `build_ios=true`）**：
   - 当手动触发勾选 `build_ios=true` 时，云端通过 `scripts/ci/build-ios-unsigned.sh` 产出未签名 `decision-studio-<version>-ios-unsigned.ipa`。
   - **推荐 SideStore**：首次按 SideStore 指南激活后，可在手机端仅连 Wi-Fi 每 7 天自动续签，无需再连电脑。
   - **备选 AltStore / Sideloadly**：在 Mac/PC 上导入该 `.ipa`，使用免费个人 Apple ID 重签后安装到 iPhone（每 7 天续签一次，同账号免费自签上限为 3 个 App）。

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
mobile/                MyGo 手机伴侣 App（mobile/ui 独立三页端 + 原生图库插件）
web/static/            离线响应式桌面 Web 控制台（index.html、styles.css、js/*.js）
.github/workflows/     GitHub Actions CI 测试与多端打包工作流
scripts/ci/            云端未签名 iOS .ipa 打包补丁与构建脚本
```

## 测试

```bash
go test -v -race ./...
go vet ./...
```
