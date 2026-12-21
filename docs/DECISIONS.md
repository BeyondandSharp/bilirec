# Decisions log

Record every approved deviation from `docs/INTERFACES.md` here (date, owner, reason).

## D001 (2026-10-20, Lead) — batch repair API deferred

`INTERFACES.md` v1 §7: the planned `POST /api/repair` and `bilirec repair` subcommand are
deferred to v2. Rationale: the Rust `flvrepair file --input --output` CLI already covers batch
repair, including for files recorded by any tool. The Go API would add controller/DB work with
no additional recording capability. No effect on the recording pipeline.

## D002 (2026-10-20, Lead) — git policy

Teammates do not run `git add/commit`; the Lead reviews the working tree and commits per task.
Rationale: four agents share one worktree; concurrent index operations race and mix diffs.

## D003 (2026-10-20, Lead) — recording stats expose pipeline fields (user-approved)

Follow-up T7 (additive): `GET/POST /record/stats` entries now include:
- `downloader`: native|ffmpeg|streamlink actually used for the session (fallback => native);
- `source_format`: original Bilibili source format flv|ts|fmp4 (`actual_stream_format` remains
  the format written to disk, i.e. flv for external downloaders);
- `repair`: live FLV repair state off|on|degraded (per-room registry in repair.Service; falls
  back to the start-time value when the live registry has no entry).

No DB migration, no frontend changes, defaults unchanged. Frontend can consume these fields
without modification; no UI controls were added.

## D004 (2026-10-20, Lead) — external ffmpeg downloader vs Enhanced-FLV HEVC

Live validation (room 6) showed a room serving HEVC inside FLV: `ffmpeg -c copy -f flv -`
fails with "dimensions not set" / "Could not write header (incorrect codec parameters)".
The recorder correctly falls back to the native downloader (log warning; stats report
`downloader=native`). Known limitation: forcing `DOWNLOADER=ffmpeg` on Enhanced-FLV HEVC rooms
may fall back to native. Native recording and the FLV repair sidecar handle those rooms
(R8 path). Documented in README.

## D005 (2026-10-20, Lead) — frontend vendored and extended (user-approved)

`bilirec-web` (upstream MIT, pinned `ab62df3`) is vendored at `web/` like the backend
fork. Local changes (T8): downloader picker in the record-start dialog (records view only),
and downloader / repair / source-format badges on recording cards, consuming the v0.1.1 stats
fields. The subscribe/RoomConfig path keeps `auto` because the backend has no per-room
downloader field. No global settings page: `DOWNLOADER` / `FLV_REPAIR*` remain env-only.
Self-hosting: `deploy/web.Dockerfile` (nginx) + `web` service in docker-compose; backend CORS
must include the frontend origin via `FRONTEND_URLS`.

## D006 (2026-10-20, Lead) — FEATURES-V2 batch approved

User selected R02/R03/R04/R05/R06/R08/R14/R15/R17 + B02/B05. Implementation contract:
`docs/FEATURES-V2.md` (frozen). Result: global settings persisted in bbolt (`settings.db`) with env
defaults + room-level overrides; new settings/room-config APIs; recording segmentation/filename/
title filter/cover; danmaku type toggles/transport; FLV metadata/script/annex-b options; Rust
toolbox export/danmaku merge/start-time; Bilibili advanced stream fetching. Defaults preserve
v0.2.0 behavior; changes apply to new sessions only.

## D007 (2026-10-20, Lead) — FEATURES-V2 implemented in v0.3.0

Implemented (contract: docs/FEATURES-V2.md): global settings persisted in bbolt (`settings.db`,
env-seeded defaults + DB overrides), 19 room-level overrides (nil = inherit), `/settings` API and
extended `/room/{id}/config`; segmentation by time/size/title + min-file-size filter; filename
templates; title regex filter; stream cover; danmaku type toggles/transport/raw events; FLV
write-metadata + Script/Annex-B split options; Rust toolbox export/danmaku-start-time/danmaku-merge;
Bilibili advanced fetching (API host/fallback, CDN, force source, cn01 replace); frontend settings
page and room-level inherit/override UI. Defaults preserve v0.2.0 behavior; changes apply to new
sessions only. Room overrides are validated with the same rules as global settings.

Accepted limitations: TCP danmaku transport unsupported (ws/wss/auto only); transport=ws uses port
2244 fallback because `DanmuInfoHost` does not expose `ws_port`; `flv_disable_split_on_annexb`
defaults true to preserve prior behavior; pre-existing `-race` warnings in unmodified
`pkg/coordinator`/`processors` tests are not addressed by this batch.

## D008 (2026-10-20, Lead) — filename template is a path template

User-approved: a non-empty `filename_template` is a **relative path template under OUTPUT_DIR**;
`/` creates subdirectories (no implicit `<uname>-<roomid>/` prefix). Empty template keeps the
legacy v0.2.0 naming exactly. Security: reject absolute paths, `..`/`.` segments, backslash,
control chars and empty segments; render/sanitize each segment; `MkdirAll` parents and verify the
final path stays inside OUTPUT_DIR. Contract: docs/FEATURES-V2.md §3.2 (amended). Released in v0.3.1.

## D009 (2026-10-21, Lead) — repository restructured as a bilirec fork

The repo root is now the Bilirec fork itself: `cmd/`, `internal/`, `pkg/`, `utils/`, `go.mod`,
`dotenv.go`, `swagger.go` moved from `bilirec/` to the root; `bilirec-web/` became `web/`. Upstream
files are preserved (`.github/`, `CONTRIBUTING.md`), while a few that would conflict were archived:
upstream README/Makefile under `docs/upstream-bilirec-*.md/txt`, upstream Dockerfile at
`deploy/upstream.Dockerfile`, MIT license at `LICENSES/Bilirec-MIT.txt`. Our additions stay in
parallel directories: `rust/`, `web/`, `deploy/`, `scripts/`, `testdata/`, `docs/`. Build/deploy/test
paths updated accordingly; released as v0.4.0.

## D010 (2026-10-21, Lead) — image size reduction + Alpine variant

Debian images now copy the static `ffmpeg` from `mwader/static-ffmpeg:7.1` instead of installing
apt `ffmpeg` (which pulled ~450MB of LLVM/mesa/codec deps): all-in-one 958MB -> 525MB, tar
242MB -> 131MB. `ffprobe` is not included (only optional test code uses it). New
`build-alpine.sh` builds Alpine/musl variants (all-in-one 390MB image / 98MB tar): Go is static,
Rust `flvrepair` is rebuilt for musl (the Debian glibc binary is not usable on Alpine),
ffmpeg/streamlink/nginx come from apk (native musl). Measured Alpine ffmpeg: apk stack ~243MiB vs
129MB static binary stack ~248MiB, so apk is used. `streamlink` is 8.6.2 (pip) on Debian and 8.4
(apk) on Alpine.

## D011 (2026-10-21, Lead) — slim/full image variants (`--full`)

Default `build.sh` / `build-alpine.sh` images are now **slim**: no ffmpeg and no streamlink
(native recording only; external downloaders and `CONVERT_TO_MP4` unavailable). `--full` builds
full variants with the `-full` tag suffix (`local-full`, `local-backend-full`, ...), keeping
ffmpeg + streamlink. `WITH_EXTRA=1/0` is the Docker build arg; compose deployments default to 1 to
preserve previous behavior. Measured tar/image sizes: Debian slim 57MB/238MB vs full 131MB/525MB;
Alpine slim 18MB/69MB vs full 98MB/390MB. Frontend images are identical in both variants (suffix is
for naming symmetry). Slim images still record native FLV/HLS and run flvrepair.

## D012 (2026-10-21, Lead) — hide convert UI when no conversion backend

New `GET /convert/providers` returns `{providers: [...], enabled: bool}` from the convert service
manager set. The web UI fetches it after login and hides the “转换任务” nav entry (sidebar + bottom
nav) when `enabled=false`; deep links/`?tab=converts` fall back to files/records. Older backends
without the endpoint keep the menu visible. This makes slim images (no ffmpeg/cloudconvert) stop
offering a conversion menu that cannot work.

## D013 (2026-10-21, Lead) — CONFIG-V2 配置中心/部署面与 README 拆分

统一配置中心落地（契约：docs/CONFIG-V2.md；实现：T-A/T-B/T-C/T-D）：`config.json`（0644，非敏感）+
`secrets.json`（0600，仅 6 个敏感键）+ `.env` 回退，优先级为系统环境变量 > 配置文件 > `.env` > 内置默认，
来源通过 `GET /config.sources` 暴露；`/config`+`/config/secrets` API 支持读写/清除/重置、环境锁定与
`restart_required`；FEATURES-V2 全局特性覆盖从 `settings.db` 迁移到 `config.json`（旧数据启动时幂等导入），
默认文件名改为 `{roomid}-{uname}/{date}_{time}_{title}`（显式空字符串保留旧命名）。
部署面：四个 Dockerfile 增加 `ARG VERSION`（注入 `pkg/updatecheck`）、`CONFIG_FILE`/`SECRETS_FILE` 与
PUID/PGID 入口（Debian gosu / Alpine su-exec，combined 镜像 nginx 保持 root、bilirec 子进程降权），
compose 增加 `config:/app/config` 卷，数据目录统一在 `/app/{records,database,secrets,config}`。
文档按 CONFIG-V2 §9 拆分：根 README 只保留部署/服务内容（镜像 tag、compose、config/secrets、PUID/PGID、
卷/端口、运维链接、许可），构建/测试/架构/验证移到 `docs/DEVELOPMENT.md`；`docs/OPERATIONS-V2.md`
按配置中心/生效语义/目录/PUID/API/升级排障重写。理由：面向使用者的根 README 不应包含开发指令，配置/密钥
需要可持久化且可热更新的统一入口，容器需要可配置 uid/gid 以便宿主机卷权限。

## D014 (2026-10-21, Lead) — PUID/PGID 对齐 LinuxServer.io 的 `-o` 语义

入口脚本原先在 PUID/PGID 与镜像内已有用户/组重复时直接报错（例如基础镜像的 `users` 组占用 gid 100，
设置 `PGID=100` 无法启动）。现改为与 LinuxServer.io Jackett/baseimage 相同的做法：使用
`groupmod -o -g "$PGID"` 和 `usermod -o -u "$PUID"` 允许非唯一 UID/GID；不再做冲突校验，仅校验数字。
Alpine 运行时镜像安装 `shadow` 以获得 groupmod/usermod；Debian 已有。默认仍为 10001（LSIO 为 911），
home 目录在改 uid 时临时指向 `/nonexistent` 以避免递归 chown，之后恢复。理由：宿主 gid 100 很常见，
LSIO 兼容用法应当可用；重复 ID 下进程仍按请求的数值 UID/GID 运行、文件按数值归属。

## D015 (2026-10-22, Lead) — 断流恢复只对“直播仍在”生效，默认 30 秒

原 Bilirec 的 `recover()` 在直播已下线时仍以 `ErrStreamNotLive` 反复重试，最长等待
`MAX_RETRY_MINUTES`（默认 10 分钟）才停止，导致正常下播后长时间显示“恢复中”。现改为：

- `ErrStreamNotLive`（直播间 `live_status != 1`）立即结束恢复并停止会话；
- 只有直播间仍在直播、但流地址断开/不可达时才重试；
- 重试窗口由新键 `MAX_RETRY_SECONDS` 控制，默认 30 秒，0 表示不重试；
- `MAX_RECOVERY_ATTEMPTS` 仍作为重试次数上限；
- 旧键 `MAX_RETRY_MINUTES` 作为兼容别名保留（未设置新键时按分钟×60 换算），不再出现在
  设置 schema 中。

理由：下播是明确的终态，不应占着“恢复中”状态；短暂断流才需要恢复。B 站状态接口滞后时
最多仍可能有约 30 秒窗口。源码见 `internal/services/recorder/recorder.go`。

## D016 (2026-10-22, Lead) — 容器不再递归修改挂载目录权限

原入口脚本会 `chown -R` 配置/密钥/数据库目录，并在 records 顶层属主不一致时 `chown -R` 整个录像目录，
导致用户 bind mount 的既有文件 owner/mode 被改动，大目录启动也很慢。现改为：

- 不递归遍历任何挂载目录；
- 仅在挂载点目录对 PUID/PGID 不可写时 chown 该目录本身；
- 已存在的 `config.json`/`secrets.json`/`*.db` 仅在目标用户不可读写时修改该文件；
- 录像文件从不 chown；
- 入口设置 `umask 0022`，应用以 PUID 创建的新文件默认 0644/0755；
- 配置文件由 configfile 原子写入时自行设置 0644，secrets 设置 0600。

理由：挂载内容属于用户，容器只应修复自身启动/写入所必需的最小权限；迁移 PUID 后旧录像目录由用户自行处理。

## D017 (2026-10-22, Lead) — 许可证修正为 GPL-3.0-only

录播姬（BililiveRecorder）的 `LICENSE` 是标准 GPLv3 全文，项目界面明确写 “GPLv3”，
源码没有 “or any later version” 声明，GitHub 许可元数据对应 `GPL-3.0-only`，因此上游按
**GPL-3.0-only** 处理。`rust/crates/flv-repair` 是其 FLV 规则的移植，整体仓库不能
单方面授予 `or-later`。

本次将仓库声明从旧的 `or-later` 表述统一修正为 `GPL-3.0-only`：

- `LICENSE` 保持 FSF GPLv3 全文不变，项目声明写在 `NOTICE`/`README`；
- 根 README、NOTICE、UPSTREAM、开发/接口文档、CONTRIBUTING 同步；
- Rust workspace `license` 与全部项目 SPDX 头改为 `GPL-3.0-only`；
- Swagger 元数据改为 GPL-3.0-only；
- Bilirec、biliup、bilirec-web 的 MIT 许可与声明保持不变。

理由：衍生作品必须遵守上游的 only 许可；修正声明不影响代码行为。

## D018 (2026-10-22, Lead) — 本地日志按来源拆分，HTTP access 独立

原 `wireLocalLogger` 只有一个文件，`rest` 的每个 HTTP 请求 access 日志与业务日志混在
`bilirec.log` 中，导致日志页/文件被请求日志淹没。现改为按 logger source 拆分：

- `LOCAL_LOGS_SPLIT=true`（默认）：
  - 主日志 `LOCAL_LOGS_PATH` 保留无名称日志和已启用类别日志；
  - 日志合并为 `live`/`system`/`recorder`/`access`/`update` 五类，写 `<LOCAL_LOGS_PATH>.d/<group>/current.log`；
  - `access` 的 INFO/DEBUG 只写 `access/current.log`，不进入主日志；WARN/ERROR 仍进主日志；
  - `LOCAL_LOGS_GROUPS` 可勾选类别，取消的类别不写本地文件。
- `LOCAL_LOGS_SPLIT=false` 保留旧单文件行为。
- 每个类别使用独立 lumberjack/async sink，按首次写入懒创建；失败回退主日志。
- `/logs/sources` 列来源，`/logs?source=` 读取指定来源，`/logs/download?source=` 下载指定来源；
  只暴露 `current.log`，不暴露轮转备份，不接受任意路径。
- 前端日志页增加来源选择，默认 `main`。

原因：请求日志是高频来源，必须与应用日志分离；main 仍保留应用日志和所有错误，避免默认页面失去可用性。
代价：main 保留已启用类别的日志副本，磁盘占用约增加。

## D019 (2026-10-23, Lead) — 全局设置继续存 config.json/secrets.json，不迁数据库

核对原版 Bilirec v0.3.1：`internal/modules/config` 只从环境变量读取全局配置，原版不存在
`settings.db`；只有 `subscribes.db`（房间订阅/配置）、`subcheck.db`、`notify.db`、`queues.db`。
本仓库的 `settings.db` 是早期 FEATURES-V2 自己加的全局覆盖库，CONFIG-V2 后只作为一次性迁移来源，
不再写入。

因此继续使用：

- `config.json` / `secrets.json`：全局设置与密钥（支持 env/config 优先级）；
- `subscribes.db`：房间订阅和房间级覆盖；
- `settings.db`：仅兼容旧数据，迁移后可备份删除。

CONFIG-V2 启动时不再创建 `settings.db`：只有检测到已存在的旧文件才打开并迁移；
新安装的数据库目录不会生成该文件。

不把全局配置迁入 bbolt，避免破坏 CONFIG-V2 的文件优先级与 secret 文件语义。

## D020 (2026-10-23, Lead) — 在线重启与可热更新配置

后端右上角提供管理员重启入口，`POST /system/restart` 返回 202 后：
fx 生命周期优雅停止 → 录制/log sink 收尾 → `syscall.Exec` 自替换当前二进制。
combined 镜像中 nginx 不重启，只重启 bilirec 子进程；Android/嵌入式返回 501。

不是所有 `RestartRequired` 都适合无重启：需要重建监听端口、文件句柄、认证/JWT 中间件、
外部下载器/转码/FRP/metrics 进程或缓冲区池的键保持重启。对有安全运行时路径的键改为热更新：

- `WEBHOOK_URLS`：webhook Service 动态 URL，recorder/convert 只在运行时检查 enabled；
- `FRONTEND_URLS` / `FRONTEND_URL`：CORS 使用动态 `AllowOriginsFunc`；
- `LOCAL_LOGS_GROUPS`：source router 运行时替换 enabledGroups；
- 19 个 FEATURES-V2 录制设置继续保持“无需重启、新会话生效”。

`configfile.Store` 增加配置变更监听，热更新服务通过监听 `/config` 写入动作立即应用新值。

## D021 (2026-10-24, Lead) — 用 Git merge 同步 upstream v0.3.2

上游 `v0.3.1` 之后到 `v0.3.2` 只有两个提交：

- `2dd16c8 fix: subcheck auto-start record pending will mark as done`；
- `a14359f fix: bump Go toolchain to 1.26.10 for emSign CA distrust`。

本次使用 `git merge --no-ff v0.3.2` 合并，保留上游作者、提交时间和提交信息；
不 cherry-pick、不 squash、不 rebase。冲突解决原则：

- `internal/services/subcheck/check.go`：合并上游 pending 处理与 fork 的
  title filter、duration、stream options、retry backoff；
- `go.mod`：采用上游 `go 1.26.10`，保留 fork 依赖；
- 根 `Dockerfile` 和 `.github/`：保持 fork 的删除/迁移决定，继续使用 `deploy/` 与 `.forgejo/`；
- `deploy/upstream.Dockerfile`：同步 builder 到 `golang:1.26.10-alpine`。

上游 `develop` 的 preview、文件浏览时间过滤等未发布提交没有合并：它们不属于 `v0.3.2`，
且与 fork 的播放、列表与测试结构有交叉。以后需要时单独评估。

## D022 (2026-11-02, Lead) — 用 Git merge 同步 upstream v0.4.0 + web 6ad96b0

后端用 `git merge --no-ff v0.4.0`（tag `v0.4.0` = commit `7d51ba9`，`v0.3.2` 之后共 14 个
上游提交）合并进 `dev`，保留上游作者与提交信息；不 cherry-pick、不 squash、不 rebase。
前端 `web/` 无 Git 历史，用临时仓库三方合并（pinned `ab62df3` → 本地树 → merge
`6ad96b0`）后回拷，25 个上游提交以一次树替换体现。

### 范围

- 后端：录制中实时预览（`GET /preview/rooms/{id}/media` 单路 HTTP 字节流、
  `GET /preview/rooms/{id}/events` SSE，管理员权限；pipeline fanout 替代 HLS/文件跟随）、
  AI 字幕（`record_subtitle`、`internal/services/subtitle`、SEI 解析 `pkg/sei`、同名 `.vtt`
  sidecar）、文件浏览 `start`/`end` 时间筛选、HLS fMP4 init/MAP 抖动与 tkhd/tfdt、per-track
  timescale 修复、写盘失败/队列溢出时放弃分段并重连、`pkg/ds/chunk_queue` 出站队列。
- 前端：预览/回放重写（FLV/TS/fMP4、DVR 回看、缓冲可调）、Document PiP、VOD VTT 字幕轨
  与可拖动缩放浮层、文件页日期范围筛选、删除视频可选删弹幕 sidecar、卡片徽章布局、
  emote/弹幕轨道修复；新增依赖 `flv.js`、`mpegts.js`，`react-day-picker` 升 v10。

### 冲突解决原则

- **recorder/preview/subtitle 集成**：保留 fork 的下载器/修复/弹幕/分段/命名能力，在上游
  pipeline 上追加 preview fanout 与 subtitle processor；顺序为写盘 → 预览 → 字幕，字幕解析
  失败或变慢不阻断当前 chunk 的录像与预览。
- **browse 排序兼容**：显式 `sort`/`order` 继续使用 fork 的排序规则；未显式指定时采用上游
  `sortBrowseEntries` 默认浏览顺序。`start`/`end` 只过滤文件，目录始终保留；文件名时间解析
  失败时回退到文件 mtime（**fork 决策**，上游实现对解析失败的文件直接跳过）。
- **test constructors 迁移**：上游把只为测试存在的 `GlobalReadOnly` 构造器移出生产代码
  （`3629643`、`61b16ed`）；fork 把测试用构造函数迁移到 fork 自有文件
  `internal/modules/config/test_constructors.go`（该文件**不是** `_test.go`，会参与生产构建，
  但生产代码不调用，仅供测试跨包构造 `GlobalReadOnly`）。
- **`.github` 保持删除**：`.github/workflows/test.yaml` 在 merge 中保持删除状态，CI 继续用
  `.forgejo/`；根 `Dockerfile` 不恢复，`deploy/upstream.Dockerfile` 采用上游 `v0.4.0` 原样
  （含新增的 `SILENT_ACCESS_LOG`、`PREVIEW_MEDIA_MAX_QUEUED_BYTES` ENV），仅作上游归档、
  不参与 fork 构建。
- **`SILENT_ACCESS_LOG` 不恢复**：上游 `v0.4.0` 对该开关的 fiber logger `Skip` 时机修复不恢复
  ——fork 已在 `63eaf4c` 移除该键，成功访问日志由分来源日志（`access/current.log`，见 D018）
  承担，而不是丢弃。
- **README 保留 fork**：根 `README.md` 维持部署型（compose/配置/卷/排障）结构，不合并上游
  README 内容，只在特性段落补充“AI 字幕录制”“录制中实时预览”两条并链接 docs。

### 新增配置与接口

- `PREVIEW_MEDIA_MAX_QUEUED_BYTES`（默认 `4194304`，按预览连接计的出站队列上限，重启生效；
  `config.json` 与环境变量均可设置）；不新增 `SILENT_ACCESS_LOG`（见冲突解决原则）。
- `record_subtitle`：开录参数（`POST /record/{room}/start` 的 query/body）与房间配置字段，
  默认关；仅在房间有 AI 字幕且开启时生成 sidecar。
- `GET /files/browse` 新增 `start`/`end`（`YYYYMMDD_HHMMSS`）；`GET /files/subtitle/{path}`
  新增；stats/webhook 的 `record_subtitle` 字段。`/config` schema 已通过
  `internal/services/settings/schemagen` 重新生成并登记预览队列键（离线 e2e 断言覆盖）。

### 已知限制

- AI 字幕来自 B 站直播 AI 字幕 SEI，仅房间开启 AI 字幕且 `record_subtitle=on` 时生成同名
  `.vtt`；纯音频不提取；录制中获取该分段字幕返回 400。**外部下载器（ffmpeg/streamlink）与
  FLV 修复路径下 SEI 是否保留尚未实机验证**，字幕提取建议使用原生下载器（待验证）。
- 预览仅管理员可用（未登录 401、viewer 403、该房间无录制 409）；服务端只补发最近约 60 秒
  jsonl 互动，不支持 Range/DVR，不做持久化缓冲；HTTP 响应带 `X-Accel-Buffering: no` 与
  `no-store`，反代不得缓冲 SSE/媒体流。

### 发布建议

本次只合并到 `dev` 分支；建议发布版本 **0.6.0**（不 tag、不 push，发布动作由 Lead 决定）。

## D023 (2026-11-03, Lead) — fork 自有 FLV 重封装修复（与录播姬移植代码分离）

旧版切分 bug（`d7c2408` 之前的 `rev()`）在 `RotationPending` 时直接丢弃当前读流块，
导致每次切分段都在输出文件里留下一个“乱码区 + 后续 tag 重新同步”的断点。BLR 语义的
`flvrepair` 需要合法 tag 框架，遇到第一个非法 tag type（例如 `99`）就会失败，因此新增
**fork 自有**的 `flvreframe`：

- 位置：`internal/flvreframe` + `cmd/flvreframe`，只依赖 Go 标准库；
- 与移植代码分离：不引用 `pkg/flv`、不调用 `rust/crates/flv-repair`，算法独立实现
  （信任 tag 自身 size、双 tag 重新同步、重算 previous-tag-size、时间戳重基准）；
- 可选 `--trim-broken-video-gops`：丢弃断点后到下一关键帧的视频帧（音频保留），得到
  无花屏但短冻结的版本；
- 典型两步修复：`flvreframe` → `flvrepair file`（后者继续负责 metadata/duration/R1–R8）；
- 限制：只能重组已存在的字节，不能恢复旧版已经丢弃的数据块。`test.flv` 的 118 处断点
  （丢弃 2.5 MB 不可解析字节）和 `test_3.flv` 的 6 处断点均已用该工具验证；
- 文档：`docs/FLV-REFRAME.md`；构建：`make build` 同时产出 `dist/flvreframe`；
  测试：`go test ./internal/flvreframe`。

## D024 (2026-11-03, Lead) — Go 录制器写入完整 onMetaData（duration/keyframes/filepositions，持续回写）

`FLV_WRITE_METADATA=true`（默认）现在不仅影响修复侧车，还让 **Go 录制器**为 FLV 输出生成
与录播姬等价的完整元数据：

- 输出布局：FLV 文件头 → 唯一的 `onMetaData` script tag → 序列头 → 媒体 tag；
- 元数据字段：保留源流 onMetaData 的字段（编码器/日期/宽高等）；`duration` 取最后一个
  数据 tag 的时间戳；`keyframes` 写 `times`（秒）、`filepositions`（绝对字节偏移）、
  `spacer`（NaN 填充），`MaxDataCount=6300`、`MinInterval=1900`（与录播姬一致）；
- 房间/录制器字段与录播姬对齐：`Title`、`Artist`（`主播名 (房间号)`）、`Comment`
  （房间号/主播/标题/分区/录制时间/直播服务器/版本），以及 `BililiveRecorder` 对象
  （`RecordedBy`=BeyondandSharp/bilirec、`RecordedFrom`/`StreamServers`=连接服务器、`RecorderVersion`、
  `StartTime`(AMF Date)、`RoomId`/`ShortId`/`Name`/`StreamTitle`/`AreaNameParent`/
  `AreaNameChild`）；每段打开时由 `PipelineHooks.Metadata` 取当前房间和标题；
- 长度固定（约 114 KiB），录制过程中通过 `WriteAt` 原地回写；写入后立即 flush 一次，之后
  的 patch 不会与缓冲写冲突；关键帧/每 5 秒/close 时刷新；
- 源 onMetaData 由 `FlvMetadataExtractor` 在 header writer 之前解析并移除，避免重复；若源
  tag 在首个媒体 tag 之后才出现，则作为已知限制被丢弃（元数据基于已有字段生成）；
- 按分段独立：每次旋转/新文件重新计数 keyframes/filepositions；
- `FLV_WRITE_METADATA=false`：不生成元数据；源 script tag 的处理仍由修复侧车 keep/drop 决定；
- 仅 FLV 输出；TS/fMP4 不受影响。

实现位置：`internal/flvmeta`（fork 自有 AMF0 编解码 + builder，不复制 C# 代码）、
`internal/processors/flv_metadata.go`（extractor/tracker/patch）、`internal/processors/
buffered_stream_writer.go`（注入与 flush 时机）；`internal/record_strategies.PipelineHooks.
WriteMetadata` 由 `pipelineHooks` 从 effective 设置传入。测试覆盖 AMF 往返、固定长度、
keyframe 间隔/上限、源字段保留、writer 注入/最终元数据/录制中回写；`FLV_WRITE_METADATA=
false` 保持旧行为。

## D025 (2026-11-22, Lead) — 用 Git merge 同步 upstream v0.4.1（P0-P2）

上游 `v0.4.1`（`9e9fd62`）在 `v0.4.0` 之后有 8 个提交。本次在 `dev` 上用
`git merge --no-ff v0.4.1` 合并，保留上游作者、提交时间和提交信息；不 cherry-pick、
不 squash、不 rebase。合并范围以用户指定的 P0-P2 为准：

- **P0** `668179c`：AAC sequence header 跨分段轮转。`pkg/flv.HeaderChangeDetector` 新增
  `SeedAudioHeader`；seeded 检测器同时接收视频/音频序列头，`record_strategies/flv.go`
  把轮转状态里的 `audioHdr` 传给检测器，避免从第三个文件起丢失 AAC 头导致音画时长漂移。
- **P1** `93322a1` + `cafa971`：AI 字幕时间轴按容器锚定、TS PMT 偏移修正、过期句末重发
  拒绝、FLV 文件前导重同步。
- **P1** `5e3b3cc`：崩溃转储落盘（`pkg/logger/crash*.go`、`RecoverPanic`）与录制/写入/
  HLS/subcheck 等长循环 panic 防护；Android 崩溃写入 `bootstrap.log`，本地日志启用时
  写入主日志文件并跟随 lumberjack 轮转。
- **P2** `40788dd`：无 swagger 时 `GET /` 返回 200；preview/notify 的 SSE `Locals`
  类型断言改为 comma-ok。
- `9e9fd62`（仅测试：内存断言从 runtime Sys 改为 retained heap）随 tag 一并带入；
  无生产影响。
- 上游 `08f4c51`/`616e63e` 的 `.cursor/skills` 不随合并收录，继续沿用 fork 对 `.cursor/`
  的排除约定。

### 冲突解决

- `internal/modules/logging/logger_local.go`：保留 fork 的自定义 async sink 与按来源拆分
  日志；`newLocalSink` 用 `crashFollowWriter` 包住 lumberjack，非拆分与拆分模式都在主日志
  路径上启用崩溃捕获，并在 fx StopHook 中关闭。
- `internal/processors/flv_header_split_detector.go`：fork 的 `SeededWithHook` 构造器增加
  `audioHeaderTag` 参数并 seed 音频头；上游的 `Seeded` 两参数签名保持不变。
- `internal/record_strategies/flv.go`：保留 fork 的 split detector、metadata、writer
  options 管线，仅把 `audioHdr` 传入 seeded 检测器。
- `internal/testutil/recording/integration.go`：保留 fork 额外注册的 cover/repair/
  subscribe/configfile/settings 服务，采用上游的 HeapHeld 内存统计与预算逻辑。

### 验证

- `go build ./...` 通过；
- `go test -short -count=1 -timeout 20m ./...` 通过；
- 目标包 `pkg/flv`、`internal/processors`、`internal/services/subtitle`、`pkg/logger`、
  `pkg/hls`、`subcheck`、`rest`、`preview`、`notify`、`logging`、`testutil/recording`
  的短测试通过；
- `go vet ./...` 通过（若本机 Go 版本对历史代码有既存告警，以 build/test 为准记录）。
- 未新增依赖，`go.mod`/`go.sum` 未变化。

## D026 (2026-12-14, Lead) — 回移 upstream v0.5.0 的 P0-P1

未整 tag merge v0.5.0（其包含 metrics alerts、auth logout、Swagger UI 移除等产品改动）；
按安全与录制正确性回移：

- **P0 安全**：Go `1.26.10` → `1.27.5`；`frp v0.68.1` → `v0.72.1`（移除
  pion/dtls 依赖链，覆盖 CVE-2026-135388/CVE-2026-135389）；`klauspost/compress`
  `v1.18.7` → `v1.20.5`（CVE-2026-116591）。同步 `deploy/upstream.Dockerfile` 的
  builder 到 `golang:1.27.5-alpine`。
- **P1 录制修复**：
  - `e7f2997`：FLV 序列头/脚本 tag 不再污染媒体时钟，回绕后的 rebound 不误报；
  - `a990cc4`：HLS fMP4 向后 `tfdt` 不再计为丢失；
  - `a990cc4`/`73c995a`：writer 入队等待只在真正阻塞且估算 backlog ≥1MiB 时上报；
  - `8c8e079`：弹幕 JSONL 的 SC/礼物/舰长行补 `uid`。

### FLV 与录播姬逻辑核对

录播姬 `refs/BililiveRecorder/BililiveRecorder.Flv/Pipeline/Rules/UpdateTimestampJumpRule.cs`
原本就把 `PipelineHeaderAction`/`PipelineScriptAction` 与 `PipelineDataAction` 分开处理：
头时间戳置 0、script 使用 `NextTimestampTarget`，都不写入 `LastOriginal` 媒体时钟。fork
的 `pkg/flv/realtime_fixer.go` 逐 tag 处理时把 0 时间戳头/script 写进了 `LastOriginal`，
导致下一次媒体 tag 被误判为前向大跳。本次按 BLR 的分离语义回移 `e7f2997`：非媒体 tag
固定在当前输出时间轴且不推进媒体时钟；真实前向缺失仍会上报。

验证：`go build ./...`、`go vet ./...`、`go test -short -count=1 -timeout 20m ./...`
通过；目标包 `pkg/flv`、`pkg/hls`、`internal/processors`、`internal/services/danmaku`、
`internal/services/recorder`、`internal/modules/metrics`、`internal/services/expose` 通过；
`go mod why github.com/pion/dtls/v3` 显示不再需要。

## D027 (2026-12-15, Lead) — 按计划回移 upstream v0.5.0 的 A / C / B 三个批次

按 `docs/PLAN-UPSTREAM-V0.5.0.md` 执行，Lead 负责审核与提交，成员只改文件不动索引
（D002）。三个批次各一个提交，顺序为 A → C → B（后一批在前一批审核提交后才派发，
避免 `go.mod` 与 `errors.go` 的重叠写入）。

### A — 惯用法小重构 + `file_converter` 修复（`47aab96`）

- 20 个与 v0.4.1 字节一致的文件直接覆盖为 v0.5.0，逐个 `cmp` 复核字节一致；未覆盖
  `utils/fp.go` 与告警链文件（`pkg/hls/stream_loop.go`、`stream/{stream,hls}.go`、
  `notify/notify.go`、`metrics/*`）。
- `file_converter`：输入路径无扩展名时返回错误，不再 panic。
- `errors.go`：改用标准库 `errors.AsType`。`github.com/pkg/errors` 未彻底消失，
  在 `go.mod` 中降为 `// indirect`——`CuteReimu/bilibili/v2` 与 `frp` 仍传递依赖它，
  上游 v0.5.0 的 `go.mod` 同样是 indirect。
- `pkg/rw` 新增 `FlushSyncKind`（`FlushKindPeriodic` / `FlushKindClose`），
  `buffered_stream_writer.go` 与 `recorder/hooks.go` 的 `Kind` 由字符串改为类型。
  该文件在 fork 中原本已存在，计划里写的“新增”不准确。
- 未移植上游在 v0.5.0 对 `buffered_stream_writer.go` 的入队逻辑重构（`enqueue` 与
  `enqueueWaitMinReportBytes`），不在 A.2 范围内，该文件仍与上游分歧。

### C — 账号登出 + auth 并发模型（`2ca6d2d`）

- 采用上游 `auth.go` / `auth_login.go` / `auth_logout.go` / `auth_test.go` /
  `controllers/auth/auth.go`，新增 `POST /auth/bilibili/logout`（匿名 400、登录或
  登出进行中 409）；登出不调用 B 站远端登出、不停止录制。
- `bilibili.go` 手工合并：上游 `authOp` / `credMu` / `credEpoch` 与 fork 的
  `authFailureMu` / `authFailureReporter` / `cn01ProbeTimeout` 并存。
- 保留 fork 增量：4 处 `reportAuthFailure` 调用（启动加载后、登录后、预加载后取账号
  信息失败，以及 cookie 刷新失败）、`authStageStartupAccountInfo` /
  `authStageCookieRefresh` 两个常量、`TestAuthFailureReporter`。与上游 v0.5.0 的 diff
  逐文件核对后只剩这些增量。
- 按 CONTRIBUTING 用 swag 重新生成了 `docs/`（`/auth/bilibili/logout` 已包含）；
  `docs/docs.go`、`swagger.json`、`swagger.yaml` 被 `.gitignore` 忽略，不进提交。

### B — sonic → `encoding/json/v2`（`3536b77`，保留）

- `pkg/logger/encoder.go`、`internal/services/danmaku/parse_json.go`、
  `benchmark_test.go` 与 v0.5.0 字节一致；`format_jsonl.go` 以上游为基底，保留 fork 的
  `SupportsRaw` / `AppendRaw` / `jsonlRawLine` 与 `uid` 字段。`Data` 字段在 json/v2
  下实测可用，仍用 `json.RawMessage`，未改 `jsontext.Value`。
- `go mod tidy` 移除 `bytedance/sonic`、`sonic/loader`、`bytedance/gopkg`、
  `cloudwego/base64x` 及 `twitchyliquid64/golang-asm`、`golang.org/x/arch`。
- **输出格式变化**：go 1.27.5 下 sonic 本就回退到 `encoding/json`，其 `EncodeInto`
  自带换行，导致 JSONL 每条记录后多一个空行、logger 反射字段末尾也带换行。改用
  json/v2 后每条记录只有一个换行。Lead 在 HEAD 临时工作树与工作树各跑一次探针对比：
  JSON 载荷、键集合、零值省略、`uid`、转义（`<>&` 不转义、U+2028/U+2029 转义）逐字节
  相同，仅行尾换行数不同。`web/src/lib/danmaku-parse.ts` 逐行 trim 后解析，兼容。
- 基准（`BenchmarkJSONLMarshalLibs`，`-count=5` 中位数）：Marshal 1181→828 ns/op；
  MarshalWrite（生产路径）978→740 ns/op、544→384 B/op、4→2 allocs/op。Lead 自测
  `-count=3` 为 825→712 ns/op、4→2 allocs/op。均无回退，未触及 20% 阈值。
  仓库没有 `pkg/logger` 基准，成员在 `/tmp` 副本里用临时基准测得 `AppendReflected`
  465→321 ns/op，该数据未进工作树。
- 若将来 Go 版本降到 1.26 及以下，sonic 会走原生汇编路径，本次的性能对比结论不再
  适用。

### 验证

- 三批合并后均通过 `gofmt -l`（无输出）、`go build ./...`、`go vet ./...`、
  `go test -short -count=1 -timeout 20m ./...`；批次 C 另跑
  `./internal/modules/bilibili/... ./internal/controllers/auth/... ./internal/services/webhook/...`。
- `pkg/flv` 的 GC 效率用例（`realtime_fixer_test.go` 期望 >75%）为偶发波动：批次 A
  审核时首次跑出 71% 失败，单独复跑两次通过；后续两批全量测试中该包均通过。
- 本机 `~/.config/go/env` 设了 `GOSUMDB=off`，go 1.27.5 工具链切换会报
  “checksum database disabled”，所有 go 命令需加 `GOSUMDB=sum.golang.org`。

### 遗留

- 批次 C 的 5 项手工验证需要真实登录态，本环境未执行：登出后 `/auth/bilibili/status`
  回到 idle、凭据文件删除与 live 客户端 cookie 清空、登录中登出 409 / 匿名 400、登出后
  webhook 的 `AccountAuthFailed` 不误报、登出不影响进行中的录制。
- 前端账号菜单的「退出登录」入口（计划 C.2.6，可选）未做，目前只有后端路由。
- `docs/PLAN-UPSTREAM-V0.5.0.md` 仍是未跟踪文件，未随本批次提交。

## D028 (2026-12-16, Lead) — 录制预览支持当前分段任意位置拖拽

> 注：本文中的“服务端历史 spool”、三个 `PREVIEW_HISTORY_*` 配置键与“录制期间多占一份分段
> 大小的临时空间”已被 **D029** 取代（历史改读录制文件 + 写路径共享尾窗）；其余内容仍然有效。

按 `docs/PLAN-PREVIEW-SEEK.md` 执行。范围由使用者确认：回溯范围为**当前分段从头到直播
边缘**（切段后进度条按新分段重新开始），格式 **FLV + TS + fMP4**，**弹幕/礼物/SC 事件与
视频一起回放**。Lead 负责设计与审核提交，成员执行（D002）。三个提交：组件 `0480100`、
后端接线 `45146d0`、前端 `28a6aee`。

### 设计

- **统一时间轴**：所有接口用段内时间 `T = originSec + mediaTs`（`mediaTs` 相对本段首个
  媒体单元；`originSec` 在首次观察到媒体单元时测一次，不再按每次订阅重算）。弹幕 JSONL 的
  `ts` 本来就是 `now - segmentStart`，与 `T` 同源。
- **服务端历史**：不读录制文件（磁盘滞后于预览流 8 MB / 15 s，且开元数据时多一个定长
  tag），由 `preview-fanout` 把 chunk 拷贝进有界队列（32 MiB），独立协程写穿到临时 spool
  （64 MiB 分块、上限 2 GiB、超出删最旧块）并维护内存关键帧索引。无观众时也写历史。
- **媒体**：`/media?from=T` 从 `T` 之前最近的关键帧开始，补格式前缀（FLV 文件头 + 最近的
  sequence header、TS 最近的 PAT/PMT、fMP4 init），首个媒体单元归零（FLV/TS 服务端改写，
  fMP4 由客户端 `timestampOffset` 归零），随后持续跟随 spool 尾部。
- **事件**：`/events?from=T` 流式回放侧车 JSONL 中 `ts >= T` 的行后转实时，不 rebase；
  回放与实时交界按最近 512 条回放行的指纹去重。不带 `from` 保持旧行为（旧前端兼容）。
- **前端**：进度条改为 `startSec..edgeSec` 绝对时间；缓冲内直接跳转，缓冲外先
  `/info?from=T` 取 `resolvedStartSec` 再重建媒体与事件连接；`/info` 约每秒轮询。

### 与计划的偏差

- `originSec` 计算后夹到 ≥0（首个 chunk 突发包含的媒体时间可能超过分段已流逝的墙钟）。
- 历史写入队列溢出或写盘失败时该分段**降级为仅录制**：停止历史、断开预览连接、记
  warning；录制管道不阻塞、不报错。
- 分段刚开播尚无关键帧时 `/media` 最多等待约 10 秒，超时 409（不让刚开播的预览直接失败）。
- `from=` 空值 / NaN / Inf / 非数字返回 400；负值按最早关键帧处理。
- `/info` 的 `audioOnly` 取 tap 配置值，不反映 FLV 纯音频的 5 秒自动探测结果。
- 未知格式仅在 `/media`、`/info` 返回 409，`/events` 仍按侧车工作。
- `PREVIEW_MEDIA_MAX_QUEUED_BYTES` 语义由“出站队列上限”改为“读端最大落后量”，且只在
  读端追到过写头之后才生效（否则历史订阅一建立就会被断开）。
- TS Rebaser：起点附近 10 秒内的小幅负值（B 帧重排）钳 0；PTS 比上一次输出回退超过
  10 秒视为不连续并重锚；正常前进不受 2^32 ticks 限制。
- FLV 非 `audioOnly` 配置时，首个视频 tag 之前的音频关键帧暂存不发布；5 秒后仍无视频才
  确认为纯音频流。

### 审核中发现并修复的问题

- 批次 1 组件经 Lead 两轮审核与独立审查成员复现，修复 11 项：历史订阅被落后判定误踢、
  TS 负值 33 位回绕成约 26.5 小时（索引与 Rebaser 各一处）、PES 头跨包时未归零即输出且
  跨 PID 乱序、PAT/PMT 与 sequence header 快照无界增长、Read/Close 并发文件句柄泄漏、
  fMP4 22 字节 mvhd 越界 panic 与扩展尺寸盒失效、FLV 暂定音频关键帧已对外可见、
  TS 长连接超过约 13.25 小时后时间戳全部钳 0、`CleanupSpoolRoot` 误删非 `seg-*` 条目。
- 批次 2 重新生成 `schema.go` 时，生成器把 `FLV_WRITE_METADATA` 的三语文案回退成与 fork
  语义不符的 “keep/drop” 文本；已修正 `schemagen/meta.py` 并重新生成，生成结果稳定。

### 验证

- `go build ./...`、`go vet ./...`、`go test -race ./internal/services/preview/...
  ./internal/controllers/preview/...`、`go test -short -count=1 ./...` 通过。
- 三格式夹具端到端（`testdata/flv/base/clean.flv`、`testdata/hls/ts`、`testdata/hls/fmp4`：
  pipeline → spool → 索引 → `/info` → `/media?from=` → 归零）与控制器 HTTP 测试通过。
- 前端 `tsc --noEmit` 与 `eslint`（改动文件）通过；`web/` 没有测试框架。
- `-tags integration` 的真实直播集成测试只验证了编译，未实跑。

### 已知局限与部署注意

- **录制期间多占一份分段大小的临时空间**（默认上限 2 GiB），默认目录
  `os.TempDir()/bilirec-preview`；若系统 `/tmp` 是 tmpfs（内存盘），应把
  `PREVIEW_HISTORY_DIR` 指到磁盘目录。
- TS 的 PAT/PMT 按单包解析、不校验 CRC；连续播放到 26.5 小时周期末端的最后 10 秒会被钳 0。
- 侧车写缓冲（256 KB / 15 s）使 `from` 回放与实时交界处允许极小窗口漏发。
- 越界拖拽需重建播放引擎，约 1 秒内不可播；前端 EventSource 断线会触发一次完整重建。
- 拖到很早的位置会一次性重放大量弹幕事件，超长分段下首屏可能较慢。

### 待手工验证（需真实直播与浏览器）

1. 打开预览自动落到直播边缘并显示 LIVE；2. 缓冲内拖动即时生效；3. 拖到缓冲外出现
“正在定位…”并在重建后落到目标位置，弹幕/SC/礼物与画面一致；4. 暂停状态下越界拖拽保持
暂停；5. 追到边缘或点“回到直播”后恢复 LIVE；6. 切段后进度条归零重连；7. FLV / TS / fMP4
三种格式各验证一遍；8. 长时间录制下 2 GiB 上限生效、起点前移；9. 弱网下 EventSource
断线恢复不抖动。

## D029 (2026-12-16, Lead) — 预览历史改读录制文件 + 共享尾窗，去掉磁盘副本

按 `docs/PLAN-PREVIEW-TAIL.md` 执行，取代 D028 的 spool 方案。两个提交：写路径 `cbbdd72`、
预览来源 `431a9a3`。HTTP 契约与前端不变。

### 原因

D028 的历史 spool 在录制期间为每个分段多写一份临时文件（默认上限 2 GiB）。使用者要求去掉
这份副本。录制写路径现有的内存缓冲不能直接给预览读（归写协程所有、随时归还池复用、写缓冲
无锁读写），因此把“尚未落盘的流字节”改造成录制与预览共用的尾窗。

### 设计

- `pkg/tailwindow`：有界、并发安全的内存尾窗。写处理器在 chunk 入队成功后把池化缓冲交给
  尾窗（不二次拷贝），尾窗持有到确认落盘后淘汰并归还池；读端只在锁内拷贝。落盘量
  `onDiskBytes` 只在写协程 `syncBufferedBytes()` 中发布，避免高估导致提前淘汰。
- 缓冲所有权：挂尾窗后由尾窗持有，现有 `bytesPool.Put` 调用点改为“标记写协程已读完”，
  实际归还由尾窗在淘汰或 `Close` 时完成；新增 tracked 协调，保证内存上限淘汰不会归还
  写协程尚未消费的缓冲。未挂尾窗时行为与性能不变。
- 偏移映射：FLV 开元数据时 `initialize` 在写 onMetaData tag 前发布 `SetInserted(13, tagLen)`，
  读端按映射跳过文件中的 tag；TS / fMP4 恒等。
- 预览读端（`source.go`）：已落盘部分 `pread` 录制文件，滞后部分读尾窗；尾窗已淘汰则等
  文件追平；尾窗关闭后读到文件末尾再 EOF；文件被移动/删除按分段结束处理；追到写头之后
  才启用读端最大落后量。tap 只喂关键帧索引，不再写盘；预览不关闭尾窗。
- 配置：删除 `PREVIEW_HISTORY_DIR` / `PREVIEW_HISTORY_CHUNK_BYTES` /
  `PREVIEW_HISTORY_MAX_BYTES`，新增 `PREVIEW_TAIL_MAX_BYTES`（默认 128 MiB，尾窗内存上限）。

### 代价变化

- 磁盘：不再有第二份副本，也不再需要 2 GiB 上限；`startSec` 恒为分段首个关键帧。
- 内存：每个录制分段多占约一个落盘滞后量（15 s × 码率 + 8 MiB 写缓冲 + 队列积压），
  受 `PREVIEW_TAIL_MAX_BYTES` 约束；缓冲归还推迟到落盘后，池复用率下降。
- 录制路径：每 chunk 增加一次加锁追加与一次淘汰判断，不做 I/O、不阻塞、不报错。

### 审核中发现并修复的问题

- 计划初稿让 `Process` 分别读 `bytesWritten` 与 `bufferedBytes` 镜像相减求落盘量，两者更新
  之间存在窗口会高估；改为写协程发布的 `onDiskBytes`。
- 内存上限淘汰可能归还仍在写队列中的缓冲（录制数据会被后续 chunk 覆盖）；增加 tracked
  协调，写协程读完之前只标记不归还。
- `syncBufferedBytes` 的发布移到 FLV tracker 读完该缓冲之后。

### 验证

- `go build ./...`、`go vet ./...`、`go test -race ./pkg/tailwindow/...
  ./internal/services/preview/... ./internal/controllers/preview/...`、
  `go test -short -count=1 ./...` 通过。
- 尾窗单测（追加/淘汰/上限/关闭唤醒/映射边界/并发读写）与 writer 单测（计数池断言
  `Get == Put`、无提前归还、FLV 插入点先于 tag 发布、小段丢弃与 fatal 路径不泄漏）通过。
- 预览与控制器测试改为“真实 writer + tap”流水线，三格式夹具端到端断言历史关键帧读文件、
  尾部读尾窗、首个媒体单元归零。
- `internal/processors` 与 `internal/record_strategies` 的两处 `-race` 失败在 HEAD 基线上
  同样存在（既有测试与 `pkg/coordinator` 竞争），非本次引入，未修。
- `-tags integration` 的真实直播用例只验证编译；浏览器交互仍需手工回归（D028 清单）。

### 已知局限

- 预览历史就是录制文件：文件被外部移动/删除后预览按分段结束处理；小段被丢弃时预览已随
  分段结束。
- 尾窗上限小于落盘滞后量时，旧字节先被淘汰、需等落盘后才能回看（读端短暂等待）。
- 每个分段最多一个尾窗 watcher 协程，在尾窗关闭或分段结束时退出。

## D030 (2026-12-17, Lead) — 修复写路径既有数据竞争；精简前端预览设置

### 数据竞争（`fcc281c`）

`go test -race` 在此前基线上即失败、由本次修复：

- `pkg/coordinator`：`loop()` 启动时无锁调用 `tickIntervalLocked()`（读 `participants` /
  `cyclePeriod` / `minTick`）并无锁读 `r.stop`，与 `unregister` / `SetCyclePeriod` /
  `SetMinTick` 竞争。改为持锁计算初始间隔，停止通道捕获为局部变量传入 `loop`。
- `internal/processors`：`Close` 把 `periodicUnregister` / `periodicSignalCh` 置 nil，而写协程
  每轮 select 都读 `periodicSignalCh`。改为 `Open` 时把信号通道捕获为局部变量传给写协程，
  `Close` 仍调用 unregister 但不再改写这两个字段。
- 两处测试竞争：panic 用例改为在 `Open` 前用 `chanBufferSize` 构造；hooks 用例计数改为
  `atomic.Int64`。
- `Open` 对直接构造且 `flushPeriod <= 0` 的 writer 回退默认周期，避免零周期定时器在写协程
  立即触发并与调用方注入 `w.writer` 竞争；仅影响直接构造结构体的测试，真实配置路径不变。

新增两条回归测试（并发 Register/unregister/改周期与调度循环并跑；开启 `sequentialWrite`
 时多协程并发 `Open→Process→Close`），在旧代码上 `-race` 可复现、修复后通过。
验证：`go build ./...`、`go vet ./...`、`go test -race ./pkg/coordinator/...
./internal/processors/... ./internal/record_strategies/... ./internal/services/recorder/...`、
`go test -short -count=1 ./...` 全部通过。录制落盘字节、时序与回调语义不变。

### 前端（`5a87562`）

按使用者确认：删除设置弹窗中的“录制预览回看缓冲（秒）”设置项，浏览器缓冲固定为默认
60 秒（不再持久化到 localStorage）；去掉预览播放器 LIVE 标记旁的“（已缓冲 mm:ss）”提示；
LIVE / 延迟秒数、“正在定位…”与全局配置页不变。验证：`tsc --noEmit`、`eslint` 通过，
被删除的标识符与三语 i18n 键无残留引用。`web/dist` 未重建（未跟踪，部署构建时刷新）；
浏览器交互仍需手工回归。

## D031 (2026-12-21, Lead) — 播放进度记忆；预览追帧与事件回放反向扫描

按 `docs/PLAN-PLAYBACK-PROGRESS.md` 执行。三个提交：进度记忆后端 `762558c`、事件回放
`4031b82`、前端 `183609f`。使用者在两项需求上的选择：进度**存服务端**、再次打开**自动
跳转并提示**；弹幕延迟**保持弹幕与画面同步，开启追帧让两者一起更快**。

### 播放进度记忆

- 服务端 `internal/services/playprogress`：`DATABASE_DIR/playback_progress.db`（bbolt），
  按规范化相对路径记录 `positionSec` / `durationSec` / `updatedAtMs`。容量
  `PLAYBACK_PROGRESS_MAX_ENTRIES`（默认 30，范围 0–1000，0 关闭）每次写入时读取生效值，
  **写入后立即生效**；超出按 `updatedAtMs` 淘汰最旧；“看完”位置
  （`positionSec >= durationSec - max(1, min(10, durationSec*0.02))`）删除记录。
- 接口 `GET / PUT / DELETE /playback/progress`（admin + viewer），见 `docs/INTERFACES.md` §8.6。
- 前端仅 VOD 生效（预览不记忆）：打开时查询、`loadedmetadata` 后自动续播并 toast；播放中
  每 5 秒、暂停、卸载（keepalive）保存；播完或回到开头（< 5 秒）删除；请求失败静默。
- 与计划的偏差：关闭记忆（容量 0）时 `GET` 也按无记录处理（旧记录保留，重新启用后恢复）；
  越界或不可解析的容量值回退默认 30 并告警；`..` 按路径段判断（不误伤标题含 “...” 的
  文件名）。
- 审核补的一处：把该键加入 `configfile.HotApplyKeys`，否则 `PUT /config` 会把它列进
  `restart_required`，与“立即生效”的实际行为不一致。

### 预览弹幕延迟

排查结论：后端链路（WS → `PublishEvent` → SSE）只有亚毫秒到数毫秒；延迟来自“弹幕等
播放头”——事件按 `ts <= currentTime + 0.05` 才显示，而预览画面落后直播边缘 0.1 到数秒
（未开启追帧）。次因是带 `from` 的订阅要先扫描整个侧车文件才转实时。

- 通用追帧（前端，三种格式统一，未启用 mpegts.js 内置 `liveBufferLatencyChasing`）：
  播放中落后缓冲末端超过 1 秒即跳到末端，2 秒内最多一次；用户往回拖超过 1.5 秒即视为
  回看并停止追帧，`goLive`、直播重连、拖回边缘附近恢复；追帧与初始对齐的程序化 seek
  不清空弹幕、不重置 overlay 游标。LIVE 判定不变。
- 事件回放（后端 `events.go`）：从侧车末尾按 64 KiB 块反向定位“最右一个 `ts < from` 的
  完整行”，再从其后向前流式输出；语义不变。`ts` 非单调时以反向定位到的边界为准。
- 已知未改：`originSec` 与事件墙钟锚点相差几十到数百毫秒；侧车写缓冲（256 KB / 15 s）
  使加入瞬间可能漏发尚未落盘的事件；长会话前端事件合并 O(n)。

### 验证

- `go build ./...`、`go vet ./...`、`go test -race ./internal/services/playprogress/...
  ./internal/controllers/playback/... ./internal/services/preview/...
  ./internal/controllers/preview/... ./internal/services/settings/...
  ./internal/modules/config/... ./internal/modules/configfile/...`、
  `go test -short -count=1 ./...` 通过。
- 回放测试：2 万行侧车尾部加入时读取 ≤ 4 块；`from` 取文件头/中间/末尾/文件外/0/负值时
  输出与全量扫描逐行一致；跨块行、空文件、不完整尾行、`yield` 中止、非单调 `ts`。
- 前端 `tsc --noEmit` 与 `eslint`（改动文件）通过；`web/` 无测试框架，浏览器交互需手工
  回归：续播与提示、播完清除、容量设为 3 后淘汰、设为 0 后不记忆；预览三种格式的追帧、
  回看不追帧、追帧不清弹幕。

## D032 (2026-12-22, Lead) — 同步上游状态并回移 biliup v1.5.1 的录制相关更新

### 上游与参考快照

- `bilirec` 上游：重新 fetch 核对，`upstream/main` 与 `upstream/develop` 仍为 `v0.5.0`
  （`f553db5`），无新提交；本仓库已按 D026/D027 回移的范围不变。
- `refs/biliup` 从 `v1.3.1`（`336de37`）更新到 `v1.5.1`（`13b5fb2`，129 个提交）。
  v1.4.0 之后的绝大部分改动是上传/移动端/编辑器/多平台 VOD/集群（fleet）等本 fork 不做的
  功能；逐块审查了 FLV/TS/fMP4、预览播放器、B 站拉流与安全、弹幕协议、钩子/子进程、录制
  状态与分段生命周期。
- `refs/BililiveRecorder` 更新到 `7c223ae`（2026-11-24）；自上一快照以来只有 .NET 10、
  依赖刷新与 WBI 用户脚本暴露，FLV 规则逻辑无变化，无需回移。

### 1. 解析器边界加固（biliup `bd063db`、`7e7331f`）

- `internal/flvmeta/amf.go`：AMF0 严格数组在分配前用 uint64 校验 `count` 不超过剩余输入
  字节数（每元素至少 1 字节），预分配容量上限 1024；空数组与后续字段解析保持，任一元素损坏
  仍整体返回错误。
- `internal/services/preview/index_fmp4.go`、`internal/services/subtitle/fmp4.go`：
  `trun.sample_count` 上限 `MAX_TRUN_SAMPLES = 1_000_000`（与上游一致）；per-sample 表用
  uint64 预校验长度/边界/溢出；无 per-sample duration 时走 `count * defaultDuration` 饱和
  快速路径；字幕 `parseTrun` 不再靠 `off` 推进循环，避免畸形分片卡住录制 pipeline。
- 回归：新增 AMF0 空数组/`0xFFFFFFFF`/截断元素用例；preview 与 subtitle 各新增
  `0xFFFFFFFF`、表越界、乘法溢出、截断头用例，5 秒看门狗 + 分配量断言。

### 2. 媒体拉流链路移除账号 Cookie（biliup `df441ea`）

- `StreamRequestHeaders()` 不再返回 Cookie（只剩 User-Agent/Referer/Origin），外部
  ffmpeg/streamlink 与封面抓取不再拿账号 Cookie；`liveStreamClient` 与 HLS playlist/segment
  客户端不再同步任何 Cookie（含 buvid3）；`syncCookies()` 改为同步执行且只写 `liveClient`，
  `cookieMu` 串行化可由本仓库控制的 Cookie 写入与弹幕身份快照；`stripAuthCookies` 仍清理
  所有客户端残留。
- 依据：上游流请求/ CDN 探测完全不带 Cookie；本仓库没有 HLS 必须依赖 buvid3 的测试或代码
  证据。风险：若 B 站某 CDN 后续要求匿名设备 Cookie，需要只对媒体客户端回退保留
  `buvid3/buvid4`。resty 请求构造无锁读 `Client.Cookies` 的既有理论竞态未完全消除（已在
  代码注释说明），但后台旧 Cookie 回写与登录后短暂无 Cookie 的窗口已消除。
- 测试：头函数无 Cookie；登录后仅 `liveClient` 有 Cookie；登出后媒体客户端为空；
  `syncCookies`/`stripAuthCookies` 并发 `-race` 通过。

### 3. `force_source` 真正请求原画（biliup `08222f3`）

- 忠实移植 `rewriteForceSourceURL`：去掉 `live_*_bluray` 等二压后缀、query 中 `sk` 截到
  32 字节、保留 fragment 与其余参数/编码；已有 `suffix=origin|uhd|maxhevc`、无 `live_` 段、
  无二压后缀时返回原 URL。qn=20000（4K）不重写。
- 流选择顺序改为先 `applyCN01HostReplacement` 再 `applyForceSourcePreference`；合格候选在
  原 URL 之前插入重写后的原画 URL，保留原 URL 作为回退，去重并保持稳定序。
- 未扩展 `BILI_REPLACE_CN01` 主机格式（裸名自动补 `.bilivideo.com`、逗号拆分）；
  `docs/FEATURES-V2.md` §6 已改为实际语义。
- 测试：重写表驱动（`_bluray`/显式 suffix/已有原画/短 `sk`/HLS/fragment 等）与选择流程
  （优先重写并保留回退、4K 不重写、关闭不变、cn01+force 顺序/探测次数、去重）。

### 4. 弹幕身份与登录态失败路径（biliup `e3bb8a1`、`dfdcb96`）

- `DanmakuIdentity()` 与 token 请求统一使用 `liveClient` Cookie 快照：uid 优先取有效
  `DedeUserID`、buvid3 取同一快照；仅完全无登录 Cookie 时回退 `Session.Account.Mid`；与
  account mid 不一致时脱敏告警并以 Cookie 身份为准；SESSDATA 存在但缺少/非法 DedeUserID
  时拒绝该身份。
- `GetDanmuInfo` 登录态（uid!=0 或存在 SESSDATA）下请求失败、解析/API 错误、token 为空均
  返回错误（由 supervisor 重连重试），不再静默降级为匿名连接；匿名模式的降级到默认 host +
  空 token 保持不变。错误信息不含 Cookie/token/uid。
- 测试：`danmaku_test.go` 覆盖 Cookie 身份优先、匿名、缺失/非法/冲突 DedeUserID、buvid3
  回退、登录态空 token/风控/HTTP 错误、匿名降级与正常成功。

### 5. 弹幕连接可靠性（biliup `e3bb8a1`、`dfdcb96`、`98370ec`）

- `session.go`：按 API 顺序尝试全部 host 候选并过滤空 host、非法端口回退 443，默认
  `broadcastlv.chat.bilibili.com:443` 作为最后兜底；每个候选在 `auto` 下保留一次 wss→ws
  回退；全部失败返回最后错误交由 supervisor 重连。
- `livews.go`：`opEnterResp` 必须为合法 JSON 且含数字 `code` 且为 0，否则记录 fatal error
  并关闭连接使 `Run` 返回（触发重连）；`dispatch` 校验 `headerLen >= 16`、`packLen >=
  headerLen`，按 headerLen 切 body；日志不输出响应 body。
- `SUPER_CHAT_MESSAGE_JP` 与普通 SC 共用处理器，按 `data.id` 跨命令去重（1024 条 FIFO 环，
  id=0 不去重）；SuperChat 开关语义与 JSONL/XML 字段不变。
- 测试：host 回退/全失败/默认 host、进房 code=0/-101/缺 code/非数字/非 JSON、扩展 headerLen、
  截断尾包、SC 普通/JP/重复/上限淘汰/关闭开关。

### 6. 外部下载器 URL 校验与日志脱敏（biliup `029d5c9`、`bd063db`）

- 新增 `downloader.ValidateExternalURL`：拒绝空串、前导 `-`、ASCII 空白/控制字符、非
  http/https、缺主机、userinfo；ffmpeg/streamlink 在 `NormalizeURL` 与启动子进程前校验，
  失败返回 `ErrInvalidExternalURL`（错误内含脱敏 URL）。
- `streamlinkArgs` 改为 `... -O -- <URL> best`：`-O` 必须位于 `--` 之前，streamlink 8.6.2
  实测 `-- URL best -O` 会报 unrecognized arguments；旧版本按 argparse 语义理论上兼容。
- 新增 `utils.RedactURL` / `RedactURLsInText` / `RedactError`：保留 scheme/host/path，query
  值、userinfo、fragment 打码；`recorder/start_internal.go` 的 `urlPreview`/错误日志、
  downloader 启动错误与子进程 stderr、cover 错误/日志均使用脱敏结果；实际拉流 URL 与错误链
  不变。返回给上层的原始错误未改写，若上层直接打印仍需使用脱敏工具。

### 7. 断流恢复窗口只在真实录到媒体后重置（biliup `ac5a0da`、`8f07708`）

- `Info` 新增持久恢复窗口（起点、累计尝试次数）与当前分段实际写入字节计数；`pipelineHooks`
  的 `OnBytesWritten` 累加分段计数，`revCarry` 在 `pipe.Close()`（同步落盘/延迟建文件并触发
  回调）之后判定 `hadMedia`，仅此时重置窗口、尝试次数与 backoff。
- `recover` 不再每次调用重置 `attempt/retryStart`：首次进入建立窗口并保证至少尝试一次；
  已有未重置窗口时在尝试前检查 `MaxRetrySeconds`/`MaxRecoveryAttempts`，超限直接
  `giveUpRecover`；连接成功但未录到媒体不会重置窗口/次数/backoff，从而消除“仍在线但 CDN
  每次 200 + FLV 头即 EOF → 恢复成功 → 无限重连”的循环。
- 额外按 `8f07708` 在 `recover` 入口检查 `OUTPUT_DIR` 是否存在且为目录，缺失则停止恢复。
  `Service` 增加仅测试注入的 `recoveryStart` seam。
- 判定依据是 writer 实际写入字节（>0），不是解析 FLV 结构；仅头/metadata 超过
  `SKIP_SMALL_FLUSH_THRESHOLD`（默认 1MB）的极端情况仍会被视为进展，未像上游那样解析
  `flv_has_media`。HLS 同样沿用 writer 写入判定。
- 测试：新增持久窗口状态、空分段/有媒体重置、空连接累计到 give up、媒体进展开新窗口、
  窗口超时先于尝试、零窗口仍允许首次尝试、输出目录缺失；原 `TestRecoveryStopReason*` 与
  panic 恢复测试保持通过。

### 验证

- `gofmt -l <改动文件>` 无输出；`go build ./...`、`go vet ./...` 通过。
- `go test -short -count=1 ./...`：除 `pkg/flv` 的 `TestRealtimeFixer_MemoryLeak` GC 效率
  偶发低于 75%（本次 70.9%，D027 已在基线上记录同样波动、本包未改动；复跑 3 次 2 次通过）
  外全部通过。
- 受影响包 `go test -race -count=1 ./internal/modules/bilibili/... ./internal/services/danmaku/...
  ./internal/services/recorder/... ./internal/services/preview/... ./internal/services/subtitle/...
  ./internal/flvmeta/... ./internal/services/downloader/... ./utils/... ./internal/services/cover/...`
  全部通过。
- 未执行 `-tags integration` 的真实直播用例；仍需实机手工回归：无 Cookie 的 FLV/HLS 录制、
  force_source 原画地址、空流房间的有限恢复、弹幕多 host 回退/进房失败重连、streamlink 旧版本
  `--` 兼容、日志脱敏后的排障可读性。

### 审查后未移植的 biliup 候选（留作后续）

- HLS 序列间隙/永久丢片触发分段轮转（`3f504f9`）：`pkg/hls` 已有 `OnSegmentGap` 但未接线到
  录制轮转；需要把 gap 信号从流层可靠传到 recorder 并处理 TS/fMP4 重新写头，本轮未动。
- AAC 序列头变化触发切段（`7cbc5f0`）：需同时处理音视频头同块变化、关键帧对齐与避免空中间
  段；直接按现有视频头逻辑扩展会重复切段，留待单独设计。
- Web `.ts` 录像播放（`b948f8b`）、播放器跨源 Cookie 条件化、预览媒体/SSE 写超时与最大存活
  （`43305d5`）、低磁盘清理避让转码/修复队列（`4457a33`）、封面抓取 SSRF 校验（`1fca2c8`）、
  WBI `nav` 无超时/短 key 防护（第三方库，`e3bb8a1`）、FLV “至少一个媒体 tag 才转正”
  （`ff8de24`）、封面临时文件唯一化（`5defa2b`）均未移植。
- 上传/投稿/编辑器/移动端/集群/HA/多平台（YouTube、抖音、斗鱼、虎牙等）改动与本 fork 的
  “只做 B 站录制”定位不符，明确不移植。
