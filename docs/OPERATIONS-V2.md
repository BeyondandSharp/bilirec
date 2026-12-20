# OPERATIONS-V2 — 配置中心、部署与运维排障

面向运维/部署的操作手册（v0.4.x）。覆盖统一配置中心（`config.json` + `secrets.json`）、
FEATURES-V2 设置与房间覆盖、数据目录/卷、PUID/PGID、升级备份与常见故障。
冻结契约：[CONFIG-V2.md](CONFIG-V2.md)（§1 文件/优先级/API、§4 配置 API、§7 PUID/PGID、§8 版本）、
[LOGS-VIEW.md](LOGS-VIEW.md)（本地日志查看/下载）；
特性契约：[FEATURES-V2.md](FEATURES-V2.md)；开发/构建见 [DEVELOPMENT.md](DEVELOPMENT.md)。
部署入口（根 README）：[../README.md](../README.md)。

## 1. 配置文件、来源与优先级

### 1.1 文件与路径

| 文件 | 容器内默认 | 本地默认 | 权限 | 内容 |
|---|---|---|---|---|
| `CONFIG_FILE` | `/app/config/config.json` | `./config.json` | `0644` | 非敏感配置，扁平 `{"ENV_KEY":"value"}` |
| `SECRETS_FILE` | `/app/config/secrets.json` | `./secrets.json` | `0600` | 仅 6 个敏感键（见 §1.4） |
| `ENV_FILE` | 可选 | 可选 | — | 显式指定 `.env` 路径（覆盖搜索链） |

- `CONFIG_FILE`/`SECRETS_FILE` 可用环境变量覆盖；未设置时按"是否运行在容器内"选择上表默认。
- 扁平 JSON：键为环境变量名，值为字符串（数字/布尔在内部按字符串处理）；`null` 删除键。
- 写入为原子写（临时文件 + rename）；`secrets.json` 强制 `0600`，已有文件权限过宽时会收紧并告警。
- 未知键在读取、写入、`POST /config/reset` 中都会保留；`POST /config/reset` 只删除受管键。

### 1.2 优先级

非敏感键（低 → 高）：

```
内置默认  <  .env  <  config.json  <  系统环境变量
```

敏感键（低 → 高）：

```
内置默认  <  .env  <  secrets.json  <  系统环境变量
```

FEATURES-V2 的房间覆盖始终高于以上全局链（见 §5）。`GET /config.sources` 会为每个键给出
`env | file | secret-file | dotenv | default`。

### 1.3 `.env`、启动顺序与迁移

- `.env` 搜索：`ENV_FILE` → `./.env.local` → `./.env` → 可执行文件同目录 `.env`；先找到的键优先。
  容器镜像**不会**自动生成/写回 `.env`。
- 加载器在 `logger.Init` 之前运行，只设置"进程环境中尚不存在"的键；因此系统环境变量始终最高优先级，
  且是"环境锁定"（无法通过 `/config` 修改）。
- 启动迁移（幂等）：
  - `config.json` 中误放的密钥自动迁移到 `secrets.json`；
  - 旧 `settings.db` 中的 FEATURES-V2 全局覆盖在 `config.json` 无对应键时导入 `config.json`。
- 文件损坏：`config.json` 解析失败 → 告警并当作空文件继续；`secrets.json` 解析失败 → 告警且不从该文件
  应用密钥。

### 1.4 引导键与敏感键

- **引导/测试键**（不可通过 `/config` 或 `/settings` 修改）：
  `CONFIG_FILE`、`SECRETS_FILE`、`ENV_FILE`、`PUID`、`PGID`，以及测试专用 env。
- **敏感键**（只在 `secrets.json` / `/config/secrets`）：
  `PASSWORD`、`VIEWER_PASSWORD`、`JWT_SECRET`、`CLOUDCONVERT_API_KEY`、`FRP_TOKEN`、`NOTIFY_SSE_TOKEN`。
- 敏感值永不出现在 `/config`、`/settings` 或 GET 响应中；`GET /config/secrets` 只返回 `set` 布尔状态。

## 2. 生效时机（restart semantics）

- 系统环境变量在启动时读取，运行期不可变。
- **FEATURES-V2 特性值**（分段/命名/过滤/封面/弹幕/FLV/B05）：对**新会话**生效；运行中的会话使用启动时
  的不可变快照。通过 `/settings`、房间配置或 `config.json` 修改都是如此。
- **热更新配置**：`WEBHOOK_URLS`、`FRONTEND_URLS`/`FRONTEND_URL`、`LOCAL_LOGS_GROUPS` 通过
  `/config` 保存后立即生效，不进入 `restart_required`；
- **其余环境类配置**（端口、目录、并发、日志路径/格式/轮转、下载器/修复二进制、FRP、转码等）：
  写入后需要重启进程；`PUT /config` 返回的 `restart_required` 会列出待重启键，重启后清空。API 也以 `restart_required` 字段
  暴露该列表。
- `PREVIEW_MEDIA_MAX_QUEUED_BYTES`、`PREVIEW_TAIL_MAX_BYTES`（预览读端最大落后量与共享尾窗
  内存上限）同属重启生效配置：写入后出现在
  `restart_required`，重启后生效。
- `PLAYBACK_PROGRESS_MAX_ENTRIES`（播放进度记忆容量）：**保存后立即生效**，无需重启。播放进度
  服务每次写入时经配置中心读取当前生效值；schema 标记 `restart_required=false`。详见 §4f。
- `GET /settings` 的 `values` 是"全局默认值 + 全局覆盖"合并结果；房间覆盖在解析会话快照时再叠加。
- 默认文件名模板（CONFIG-V2 §3）：`{roomid}-{uname}/{date}_{time}_{title}`，相对 `OUTPUT_DIR`，`/` 建子目录；
  显式设置为空字符串则保留旧版命名 `<uname>-<roomid>/<title>-YYYYMMDD_HHMMSS.ext`。
- `GET /convert/providers` 返回 `{providers: [...], enabled: bool}`；slim 镜像（无 ffmpeg/cloudconvert）
  `enabled=false`，前端隐藏转码入口，`/config` schema 中 `requires:"ffmpeg"` 字段带 `disabled_reason`。

## 3. 数据目录与卷（容器内 `/app`）

| 目录 | 环境变量 | 内容 |
|---|---|---|
| `/app/records` | `OUTPUT_DIR`（默认 `records`） | 录制文件；路径模板相对此目录 |
| `/app/database` | `DATABASE_DIR`（默认 `database`） | bbolt 数据库（`subscribes.db`、`playback_progress.db` 等；旧 `settings.db` 仍保留） |
| `/app/secrets` | `SECRET_DIR`（默认 `secrets`） | B 站登录 cookie 等运行期密钥文件 |
| `/app/config` | `CONFIG_FILE`/`SECRETS_FILE` | `config.json` + `secrets.json` |

compose 示例挂载四个命名卷：`config:/app/config`、`records:/app/records`、`database:/app/database`、
`secrets:/app/secrets`。`config` 卷必须持久化，否则重启后配置/密钥丢失。

## 4. HTTP API

启用认证（`USERNAME`+`PASSWORD`）后：GET 需要 admin 或 viewer 会话 cookie，写操作仅 admin；
未登录返回 401，角色不足返回 403。CORS 由 `FRONTEND_URLS` 控制。

| 方法 | 路径 | 作用 |
|---|---|---|
| GET | `/config` | schema、values、overrides、defaults、sources、restart_required、config/secrets 路径 |
| PUT | `/config` | `{"values":{"KEY":"value"},"clear":["KEY"]}`；仅接受受管非敏感键 |
| POST | `/config/reset` | 从 `config.json` 删除受管键（未知键保留） |
| GET | `/config/secrets` | `{"set":{...},"schema":[...]}`，永不返回值 |
| PUT | `/config/secrets` | 写 `secrets.json`（0600）；空值表示保持原值；`clear` 删除 |
| POST | `/config/secrets/reset` | 删除受管密钥 |
| GET/PUT | `/settings`、POST `/settings/reset` | FEATURES-V2 特性（body 为 19 个特性键） |
| GET/PUT | `/room/{id}/config` | 房间覆盖，`null`/缺省 = 继承全局 |
| GET | `/convert/providers` | 可用转码后端 |

`PUT /config` 校验：未知键、引导键、敏感键、FEATURES-V2 键、系统环境变量提供的"环境锁定"键均返回 400；
值按 schema 校验（`kind`/`min`/`max`/`enum`/duration）。`PUT /config/secrets` 只接受 6 个敏感键，
环境锁定的敏感键同样返回 400。

示例（假设已登录并保存 cookie）：

```bash
# 查看统一配置（含来源与待重启键）
curl -fsS -b cookies.txt http://127.0.0.1:8080/config | jq \
  '{config_file,secrets_file,restart_required,sources}'

# 修改非敏感项：DOWNLOADER + 首字节超时
curl -fsS -b cookies.txt -X PUT -H 'Content-Type: application/json' \
  -d '{"values":{"DOWNLOADER":"ffmpeg","EXTERNAL_START_TIMEOUT_SECS":"30"}}' \
  http://127.0.0.1:8080/config

# 清除单个覆盖（回到 env/.env/default）
curl -fsS -b cookies.txt -X PUT -H 'Content-Type: application/json' \
  -d '{"clear":["EXTERNAL_START_TIMEOUT_SECS"]}' http://127.0.0.1:8080/config

# 写敏感配置；GET 只显示 set 状态
curl -fsS -b cookies.txt -X PUT -H 'Content-Type: application/json' \
  -d '{"values":{"JWT_SECRET":"<openssl rand -hex 32>"}}' \
  http://127.0.0.1:8080/config/secrets
curl -fsS -b cookies.txt http://127.0.0.1:8080/config/secrets | jq .set

# 重置：非敏感（保留未知键）/ 敏感
curl -fsS -b cookies.txt -X POST http://127.0.0.1:8080/config/reset
curl -fsS -b cookies.txt -X POST http://127.0.0.1:8080/config/secrets/reset

# FEATURES-V2 特性设置（新会话生效）与房间覆盖（null=继承）
curl -fsS -b cookies.txt -X PUT -H 'Content-Type: application/json' \
  -d '{"segment_mode":"time","segment_minutes":90}' http://127.0.0.1:8080/settings
curl -fsS -b cookies.txt -X PUT -H 'Content-Type: application/json' \
  -d '{"auto_record":true,"segment_mode":null}' http://127.0.0.1:8080/room/12345/config
```

## 4b. 本地日志查看（LOGS-VIEW）

日志页面/下载读取 `internal/modules/logging` 写出的**当前本地日志文件/来源文件**，仅在
`LOCAL_LOGS_ENABLED=true` 时启用；不会接受任意路径，也不会暴露轮转/压缩备份。

| 配置键 | 默认 | 说明 |
|---|---|---|
| `LOCAL_LOGS_ENABLED` | `false` | 是否写本地日志（启用后日志页/下载可用；修改需重启） |
| `LOCAL_LOGS_SPLIT` | `true` | 按日志类别拆分；`false` = 旧版单文件 |
| `LOCAL_LOGS_GROUPS` | `live,system,recorder,access,update` | 要写入本地文件的类别；空值 = 不写 named logger |
| `LOCAL_LOGS_PATH` | 空 = `<DATABASE_DIR>/bilirec.log` | 主日志路径；拆分文件在其旁 `<path>.d/<group>/current.log` |
| `LOCAL_LOGS_FORMAT` | `pretty` | `pretty` 或 `json`（响应里的 `format` 字段） |
| `LOCAL_LOGS_MAX_SIZE_MB` | `20` | 单文件轮转阈值 |
| `LOCAL_LOGS_MAX_AGE_DAYS` / `LOCAL_LOGS_MAX_BACKUPS` / `LOCAL_LOGS_COMPRESS` | `7` / `3` / `false` | 轮转后的保留/压缩 |
| `LOCAL_LOGS_FLUSH_INTERVAL` / `LOCAL_LOGS_BATCH_BYTES` / `LOCAL_LOGS_BUFFER_SIZE` / `LOCAL_LOGS_OVERFLOW` | `1s` / `65536` / `4096` / 空 | 写入刷新与溢出策略 |

- 拆分规则（`LOCAL_LOGS_SPLIT=true`）：
  - `main`（`LOCAL_LOGS_PATH`）：无 logger name 的日志 + 已启用类别中除 `access` INFO/DEBUG 外的日志；
  - `<group>/current.log`：该类别全部日志；
  - 类别：`live`、`system`、`recorder`、`access`、`update`（映射见 `docs/LOGS-VIEW.md`）；
  - `access` 的 INFO/DEBUG HTTP 请求日志**不进入 main**；WARN/ERROR 仍进入 main；
  - `LOCAL_LOGS_GROUPS` 取消的类别完全不写本地文件。
- `LOCAL_LOGS_SPLIT=false`：所有日志写入单个 `LOCAL_LOGS_PATH`，兼容旧行为。
- 修改配置：环境变量 / `deploy/.env`，或 web 设置 → 系统配置 → 日志；该组键均为
  `restart_required`，修改后重启容器生效。
- 页面/API 权限：仅管理员（admin）。viewer 看不到“日志”导航，直接请求 `/logs` 返回 403；
  未登录返回 401。
- API：
  - `GET /logs/sources`：返回 `{enabled,split,base_path,sources_dir,sources[]}`；
    只列 `main` 与 `<sources_dir>/<source>/current.log` 普通文件。
  - `GET /logs?lines=N&source=S`：`source` 默认 `main`；非法/不存在的来源 400；
    返回 `{source,split,enabled,path,exists,size,mtime,format,lines,truncated}`；
    `lines` 默认 500、范围 1–2000；每次最多读取文件尾部 2 MiB。
  - `GET /logs/download?source=S`：下载当前来源完整文件；`main` 文件名 `bilirec.log`，
    其他来源 `<source>.log`；未启用或文件不存在 404。
- 未启用（`enabled=false`）：`GET /logs` 仍返回 200，`lines=[]`，`exists` 反映文件是否存在；
  下载 404。启用但文件尚未写入：`exists=false`、`lines=[]`，页面显示“等待日志写入”并继续轮询。
- 只读取当前文件；`lumberjack` 轮转出的备份文件不会通过 API 暴露。
- 拆分后磁盘占用约增加一倍：main 保留非网络日志副本，来源文件各自保存完整日志。

## 4c. 在线重启

- 管理端右上角红色电源按钮打开确认框；
- `POST /system/restart` 返回 202，后端优雅停止 fx 生命周期后自替换进程；
- combined 镜像中 nginx 不重启，只重启 bilirec 子进程；
- 前端轮询 `/version`，成功后刷新页面；最多等待 90 秒；
- viewer 不显示按钮、直接请求 403；Android/嵌入式返回 501；
- 修改端口/TLS/认证/域名后旧页面地址可能失效，需要手动使用新地址。


## 4d. 录制中实时预览与历史回看（仅管理员）

预览由录像 pipeline 的 `preview-fanout` processor 把字节投喂给内存关键帧索引；历史媒体直接
读**录制文件**，尚未落盘的滞后段读录制写路径共享的**内存尾窗**（不额外写磁盘副本）。
`/media` 从解析到的关键帧偏移读起，`/info` 暴露段内时间轴。所有位置都是**段内时间 `T`（秒）**：
`T = originSec + mediaTs`，`originSec` 在分段首次观察到媒体单元时固定一次；切段后时间轴按
新分段重置。

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/preview/rooms/{roomID}/info` | 当前分段 `{format,audioOnly,startSec,edgeSec,originSec,segmentStart,resolvedStartSec?}` |
| GET | `/preview/rooms/{roomID}/media?from=<T>` | 从 `T` 解析到的关键帧开始的单路 HTTP 字节流（flv/ts/fmp4）；省略 `from` = 直播边缘 |
| GET | `/preview/rooms/{roomID}/events?from=<T>` | SSE 弹幕/互动事件流；带 `from` 先回放 `ts >= from` 的侧车行再转实时 |

- 权限：仅 **admin**。未登录 401、viewer 403、房间当前没有可预览的录制/不可预览 409、非法
  房间 ID 或非法 `from` 400。完整 HTTP 契约（响应头 `X-Preview-Start`/`X-Preview-Edge`/
  `X-Preview-Format`、`from` 解析规则、事件去重）见 `docs/INTERFACES.md` §8.1。
- **历史来源（录制文件 + 共享尾窗）**：所有预览位置都是录制 pipeline 写出的流字节偏移，
  与写入端共享的尾窗偏移一致。已经落盘的字节（`D = StreamOnDisk(录制文件当前大小)`）从
  录制文件按偏移读取，FLV 开启 `FLV_WRITE_METADATA` 时文件头后的 onMetaData tag 由映射
  跳过、不会出现在 `/media` 输出中；尚未落盘的滞后段（`pos >= D`）从 writer 的
  `tailwindow.Window` 内存中读取。**不产生额外磁盘副本、不创建临时预览目录**；即使没有
  预览观众也会持续喂索引，尾窗本身随录制写路径维持。每个分段的尾窗内存上限由
  `PREVIEW_TAIL_MAX_BYTES`（默认 128 MiB，≤0 回退默认）控制，正常用量约等于落盘滞后量
  （15 秒码率 + 8 MiB 写缓冲 + 队列积压）；超过上限时淘汰最旧字节，该范围需等落盘后从
  文件回看（若已淘汰但尚未落盘，读端会等待其落盘；录制不受影响）。
- **startSec**：分段首个关键帧的 `T`（不再因旧的历史容量上限前移）；尚无关键帧时取
  `originSec`。录制文件保留期间整段历史可回看。
- **文件被移动/删除**：预览历史即录制文件本身；文件被外部移动/删除或读取失败时，该读端按
  分段结束处理（`io.EOF`，日志含“录制文件已不存在/读取录制文件失败”），录制写路径持有已打开的
  文件描述符、不受影响，但文件改名/删除可能影响收尾/转码。请保持录制文件原位于分段结束。
- **不阻塞录制**：索引投喂在独立协程中执行，tap 只把 chunk 拷贝后放入按字节计上限（约
  32 MiB）的有界队列。队列溢出时该分段**降级**：停止索引、结束所有预览媒体连接（不关闭
  writer 的尾窗）、记 warn，录制本身不受影响；降级后该分段的 `/media`、`/info` 返回 409，
  直到切到下一分段。unbind（分段结束）同样结束读端并释放索引，尾窗归 writer 所有由其关闭。
- **关键帧等待**：分段刚开播尚未索引到关键帧时，`/media` 最多等待约 10 秒，超时返回 409
  （避免刚开播预览直接失败）；`/info` 不等待，尚无关键帧时 `startSec` 取 `originSec`。
- **落后断开语义**：`PREVIEW_MEDIA_MAX_QUEUED_BYTES`（默认 `4194304`，重启生效）表示每个
  `/media` 读取连接追到写头之后**落后于录制写入头的最大字节数**（读端最大落后量），不再是
  出站队列上限。连接追到写头之后若落后超过该值，服务端断开该连接并记 warn（日志含“读端
  落后于历史写头或历史已裁剪”）。录像与其它连接不受影响，刷新/重连即可（可从 `/info`
  重新定位）。弱网或反代缓冲会更快触发，适当调大或修复反代。该键可在 `config.json` 或环境
  变量设置。
- **事件**：带 `from` 时流式回放侧车 JSONL 中 `ts >= from` 的行（绝对 `ts`，不 rebase），
  然后转实时；回放起点从侧车末尾按 64 KiB 块反向定位（直播边缘加入只读末尾几块，不再
  扫描整个分段）；回放与实时交界由服务端用最近 512 条回放行指纹去重。不带 `from` 保持旧
  行为（最近约 60 秒 catchup + rebase）。`{"type":"segment"}` 不变。侧车写缓冲
  （256 KB / 15 s）滞后，交界处允许极小窗口漏发；更早事件不回放。
- **已知局限**：
  - 不是持久化 DVR：历史就是当前分段的录制文件；切段后旧分段不再提供预览（新 `/media`
    409），进度条按新分段重置。
  - 文件依赖：录制文件被外部移动/删除后历史失效（读端按分段结束）；预览本身不额外占
    磁盘，只读取录制文件。
  - 内存代价：共享尾窗保留尚未落盘的字节，受 `PREVIEW_TAIL_MAX_BYTES` 限制；该值过小会
    使预览可回看范围变短（旧字节被淘汰，需等落盘或不可回看）。
  - 不支持 Range；`/media` 每个连接独立重建流，越界拖拽需重建播放引擎（约 1 秒内不可播）。
  - 时间轴依赖墙钟测量 `originSec`，含网络突发误差；fMP4 首个 fragment 的 edge 含采样
    时长，突发写入时 `originSec` 会被夹到 0。
  - 无预览观众也持续同步索引（内存操作，不写盘）；尾窗随录制写路径维持，便于随时预览。
- **反向代理要求（重要）**：SSE 与媒体流都必须关闭代理缓冲，否则画面/弹幕延迟或卡死。
  后端已对相应响应发送 `Cache-Control: no-store`（SSE 中间件为 `no-cache`）与
  `X-Accel-Buffering: no`（nginx 会尊重该响应头），但双保险建议仍显式配置，例如 nginx：

```nginx
location /preview/ {
    proxy_pass http://bilirec:8080;
    proxy_http_version 1.1;
    proxy_buffering off;
    proxy_cache off;
    proxy_read_timeout 3600s;
    gzip off;
}
```

  Caddy/Traefik 等默认不缓冲，`flush_interval -1`（Caddy）或保持流式转发即可；若前置
  Cloudflare 等 CDN，需要确认其不缓冲 SSE/长连接，否则预览不可用。

## 4e. AI 字幕 sidecar（`record_subtitle`）

- 开关是**按次/按房间**的，不是全局键，默认 **关**：
  - 手动开录：`POST /record/{roomID}/start` 的 query 或 JSON body 传 `record_subtitle=true`；
  - 自动开录（subcheck）：房间配置 `record_subtitle=true`（`PUT /room/{roomID}/config`）。
- 只有房间开播信息里 **AI 字幕可用**（`subtitle_cfg.status==1`）且本次开关打开时才提取；
  纯音频不提取；不支持的字幕源不会报错，只是不生成文件。
- 命名与存放：与视频分段**同目录同名**，扩展名 `.vtt`（如 `records/xxx/xxx.flv` →
  `records/xxx/xxx.vtt`）。`.vtt` 是隐藏 sidecar：`only_media` 文件列表不单独列出，播放器
  默认关闭字幕轨、可手动开关；前端通过 `GET /files/subtitle/{path}` 加载（只接受视频路径，
  服务端自行推导 `.vtt`，不开放任意路径）。
- 分段因过小/写盘失败被丢弃时，同名 `.vtt` 一并删除；录制中的分段请求字幕返回 **400**
  （`无法获取正在录制分段的字幕`），`.vtt` 不存在/路径非法返回 **404**。
- 已知限制：外部下载器（ffmpeg/streamlink）与 FLV 修复路径下 SEI 是否保留**尚未实机验证**；
  需要稳定提取时建议用原生下载器（`DOWNLOADER=native`），并在升级后实机确认。
- 手工验证：
  `GET /room/{id}/config` 看 `record_subtitle`；开录后等分段收尾再
  `curl -fsS -b cookies.txt "http://127.0.0.1:8080/files/subtitle/<相对路径>.flv"`；
  无字幕时先确认该房间直播是否开启 AI 字幕、会话是否以 `record_subtitle=true` 启动。

## 4f. 播放进度记忆（服务端）

记录录制文件（VOD）的播放位置，供前端再次打开时自动续播并提示（`docs/INTERFACES.md` §8.6）。
预览（直播回看）不记忆进度。

- **存储位置**：`DATABASE_DIR/playback_progress.db`（容器内 `/app/database/playback_progress.db`），
  bbolt，bucket `Progress`；key 为规范化后的相对路径，value 为
  `{"path","positionSec","durationSec","updatedAtMs"}`。随 `database` 卷持久化/备份。
  数据库文件损坏/无法打开或 bucket 打开失败时只记录错误，服务以"关闭记忆"方式继续运行
  （录制与进程启动不受影响）。
- **接口**（均需 admin 或 viewer；启用认证后未登录 401、其他角色 403）：
  - `GET /playback/progress?path=<rel>`：有记录 200 返回记录 JSON，无记录 404，路径非法 400；
  - `PUT /playback/progress`：body `{"path","positionSec","durationSec"}`，保存成功
    `200 {"saved":true}`；看完或关闭记忆 `200 {"saved":false}`；非法路径/数值/JSON 400；
  - `DELETE /playback/progress?path=<rel>`：删除记录，幂等 204。
- **路径校验**：相对 `OUTPUT_DIR` 的路径，非空、≤1024 字节、无 NUL，`path.Clean` 后不以 `/`
  开头且不含 `..` 路径段；`positionSec`/`durationSec` 为有限非负数（`durationSec` 缺省 0 = 未知）。
- **容量**：`PLAYBACK_PROGRESS_MAX_ENTRIES`（默认 `30`，范围 `0–1000`）。每次写入时读取当前
  生效值（`config.json`/`.env`/环境变量），保存后立即生效；超过容量按 `updatedAtMs` 淘汰最旧
  条目（刚写入的条目不淘汰）。范围外/无法解析的值回退默认 `30`。
- **看完规则**：`durationSec > 0` 且
  `positionSec >= durationSec - max(1, min(10, durationSec*0.02))`（即结尾前最多 10 秒或时长
  2%，至少 1 秒）时视作看完，删除该条目并返回 `saved:false`。
- **关闭记忆**：把 `PLAYBACK_PROGRESS_MAX_ENTRIES` 设为 `0`（`PUT /config`
  `{"values":{"PLAYBACK_PROGRESS_MAX_ENTRIES":"0"}}` 或环境变量/`config.json`）。关闭期间
  `PUT` 返回 `saved:false` 且不写入，`GET` 返回 404；已存记录保留、`DELETE` 仍可清理，重新
  启用后恢复可见。设为 `N>0` 时不会立刻裁剪已有记录，下一次写入时按 `updatedAtMs` 淘汰到 N 条。
- 手工验证：播放某文件至中途 → 刷新/重开自动续播并提示（前端）；播到结尾后重开从头开始；
  容量设为 `3` 后再记录 4 个文件，最旧记录被淘汰；设为 `0` 后不再保存、`GET` 404。
- 实现：`internal/services/playprogress` + `internal/controllers/playback`；前端契约见
  `docs/PLAN-PLAYBACK-PROGRESS.md` §1.2。

## 5. FEATURES-V2 设置与房间覆盖

解析顺序（低 → 高）：**内置默认 < env < `config.json` 全局覆盖 < 房间覆盖**（房间 `null` = 继承）。
全局特性覆盖现在持久化在 `config.json`（`/settings` API 写文件）；房间覆盖仍在
`database/subscribes.db`；旧 `settings.db` 数据启动时幂等导入。会话启动时解析为不可变快照。

| 组 | 键（默认值） |
|---|---|
| 分段 | `SEGMENT_MODE=off`、`SEGMENT_MINUTES=120`、`SEGMENT_SIZE_MB=2048`、`SEGMENT_BY_TITLE=false`、`TITLE_POLL_SECS=20` |
| 命名/过滤 | `FILENAME_TEMPLATE={roomid}-{uname}/{date}_{time}_{title}`（空=旧版命名）、`TITLE_FILTER_PATTERNS=`（按行 RE2） |
| 文件 | `MIN_FILE_SIZE_MB=0` |
| 封面 | `SAVE_STREAM_COVER=false` |
| 弹幕 | `DANMAKU_RECORD_TYPES=super_chat,gift,guard`（csv）、`DANMAKU_TRANSPORT=auto` |
| FLV | `FLV_WRITE_METADATA=true`、`FLV_SPLIT_ON_SCRIPT_TAG=false`、`FLV_DISABLE_SPLIT_ON_ANNEXB=true` |
| B 站高级 | `BILI_LIVE_API_HOST=https://api.live.bilibili.com`、`BILI_LIVE_API_FALLBACK_HOST=`、`BILI_CDN=`、`BILI_CDN_FALLBACK=false`、`BILI_FORCE_SOURCE=false`、`BILI_REPLACE_CN01=` |

- 路径模板变量与 strftime：`{roomid}` `{shortid}` `{uname}` `{title}` `{year}` `{month}` `{day}`
  `{hour}` `{minute}` `{second}` `{date}` `{time}` `{segment}`；`%Y %m %d %H %M %S` 也可用。
  安全规则：拒绝绝对路径、`..`/`.` 段、反斜杠、控制字符、空段；单段 ≤200B、总长 ≤512B（模板 ≤256B）。
- 修改只对新会话生效；运行中的录制不受影响。房间覆盖用 `null` 清除后回到全局。

## 5b. 断流恢复策略

录制任务在直播流断开后会调用 `recover()`：

- 每次恢复都会重新查询直播间状态；
- **`live_status != 1`（主播已下播）→ 立即停止恢复并结束录制会话**，不再等待旧的 10 分钟窗口；
- 只有直播间仍在直播、但流地址断开/不可达时才继续重试；
- 断流重试窗口默认 **30 秒**，由 `MAX_RETRY_SECONDS` 控制（0 = 不重试）；
- 同时仍受 `MAX_RECOVERY_ATTEMPTS`（默认 15 次）限制；
- 重试失败后结束会话；若主播之后再次开播，由 `subcheck` 作为新的直播场次重新触发自动录制。

`MAX_RETRY_SECONDS` / `MAX_RECOVERY_ATTEMPTS` 均为重启生效。旧配置中的
`MAX_RETRY_MINUTES` 仍可作为兼容别名（未设置 `MAX_RETRY_SECONDS` 时按分钟×60 换算），
但不会在设置页显示。

> 注意：B 站直播状态接口可能短暂滞后。正常下播时最多仍可能看到约 30 秒的“恢复中”，
> 这是状态接口尚未返回 `live_status=0` 时的重试窗口。

## 6. PUID / PGID

- `PUID`/`PGID` 默认 `10001`，由 POSIX-sh 入口读取；必须为数字。ID 映射采用 LinuxServer.io
  的 `groupmod -o` / `usermod -o` 语义：**允许与镜像内已有用户/组重复**。例如 `PGID=100` 会复用
  镜像里的 `users` 组（gid 100），不会被拒绝。
- 入口行为：调整 `bilirec` 用户/组 → 创建 `/app/config`、`/app/secrets`、`/app/database`、
  `/app/records` → `gosu`/`su-exec` 降权。
- **不递归修改挂载内容**：挂载点目录仅在 PUID/PGID 不可写时 chown 该目录本身；已存在的
  `config.json`/`secrets.json` 和各 `*.db` 文件仅在目标用户不可读写时修改该文件；录像文件不 chown。
  新配置/密钥文件由应用以 PUID 原子写入（0644/0600）；新录制文件以 PUID 创建，`umask 0022`。
- 更换 PUID/PGID 后，旧录像目录可能属于旧用户；如需继续写入请在宿主机自行处理这些目录。
- 前后端合一镜像：nginx 以 root 启动并绑定 80，bilirec 子进程降权到 `PUID`/`PGID`；SIGTERM/SIGINT
  会转发给两个子进程，停止时正常退出。
- 卷属主：宿主机 bind mount 时把卷目录 `chown` 成 `PUID:PGID` 可避免入口修改目录本身；容器不会递归修改卷内文件。
- 前端 nginx-only 镜像不涉及 PUID/PGID。

## 7. 镜像、部署与版本

- 镜像变体：`alpine`/`trixie` × `combined`/`headless` × `slim`/`full`；`latest` = `alpine` slim
  前后端合一。slim 无 ffmpeg/streamlink；full 含两者。
- compose 部署（推荐）：

```bash
cp deploy/.env.example deploy/.env      # deploy/.env 被 gitignore
$EDITOR deploy/.env
docker compose -f deploy/docker-compose.yml up -d --build
```

- compose 的 `bilirec` 服务读取 `deploy/.env`（可选 env_file），并显式传递数据目录/端口等；
  `config` 卷挂到 `/app/config`。
- 数据目录默认 `/app/{records,database,secrets,config}`；旧 `/data` 布局可通过覆盖
  `OUTPUT_DIR`/`DATABASE_DIR`/`SECRET_DIR` 与对应卷继续使用。
- 版本：镜像 `ARG VERSION` 注入 `pkg/updatecheck.currentVersionInjected`，`GET /version` 显示；
  CI 发布时传 release tag，本地构建脚本默认用 `git describe`。
- `GET /convert/providers` 可确认当前镜像是否具备转码能力（slim 为 `enabled=false`）。

## 8. 升级、备份与回滚

**升级前备份（必须）**：

```bash
# compose 命名卷：导出 config（含 secrets，注意 0600）、database、records
docker run --rm -v deploy_config:/config -v "$PWD/backup":/backup alpine:3.24 \
  sh -c 'tar czf /backup/config.tgz -C /config . && chmod 600 /backup/config.tgz'
docker run --rm -v deploy_database:/db -v "$PWD/backup":/backup alpine:3.24 \
  sh -c 'tar czf /backup/database.tgz -C /db .'
# records 按需备份（可能很大）
```

**升级步骤**：

```bash
docker compose -f deploy/docker-compose.yml pull        # 或 build（本地源码）
docker compose -f deploy/docker-compose.yml up -d
curl -fsS http://127.0.0.1:8080/version
docker inspect --format '{{.State.Health.Status}}' bilirec
```

- 卷（`config`/`records`/`database`/`secrets`）必须保留；`config.json` 与 `secrets.json` 在升级中保持
  未知键与用户覆盖，启动迁移会自动处理旧 `settings.db` 与误放密钥。
- 回滚：切回旧 tag/镜像后再 `up -d`；配置/密钥文件向后兼容（新键旧版本会忽略或以默认值运行）。
- `docker compose up` 不会自动更新镜像 tag；升级需 `pull` 或 `build`。

## 9. 环境变量参考

- 受管非敏感键（约 120+）及三语言标签/类型/默认值/范围/是否需重启：运行中的实例查看
  `GET /config.schema`（需登录）。不要手写清单，schema 是唯一权威。
- 敏感键（6 个）见 §1.4；引导键见 §1.4。
- `deploy/.env.example` 按用途分组给出了常用键与示例（端口/来源、登录、管道、FEATURES-V2、PUID/PGID、
  CONFIG_FILE/SECRETS_FILE、VERSION 等）。
- 本地日志查看相关键：`LOCAL_LOGS_ENABLED`、`LOCAL_LOGS_PATH`、`LOCAL_LOGS_FORMAT`、
  `LOCAL_LOGS_MAX_SIZE_MB`、`LOCAL_LOGS_MAX_AGE_DAYS`、`LOCAL_LOGS_MAX_BACKUPS`、`LOCAL_LOGS_COMPRESS`、
  `LOCAL_LOGS_GROUPS`、`LOCAL_LOGS_FLUSH_INTERVAL`、`LOCAL_LOGS_BATCH_BYTES`、`LOCAL_LOGS_BUFFER_SIZE`、`LOCAL_LOGS_OVERFLOW`
  （见 §4b；schema 中 group=`logging`，均需重启生效）。
- 预览相关键（均重启生效，见 §4d）：`PREVIEW_MEDIA_MAX_QUEUED_BYTES`（默认 `4194304`
  字节，每个预览 `/media` 读取连接追到写头后的最大落后量）、`PREVIEW_TAIL_MAX_BYTES`
  （默认 `134217728` 字节，每个录制分段共享尾窗的内存上限，≤0 回退默认）。
- 播放进度记忆键（立即生效，见 §4f）：`PLAYBACK_PROGRESS_MAX_ENTRIES`（默认 `30`，范围
  `0–1000`，`0` 关闭记忆；存于 `DATABASE_DIR/playback_progress.db`）。
- 访问日志没有 `SILENT_ACCESS_LOG` 开关：上游 `v0.4.0` 的 Skip 时机修复未恢复（fork 在
  `63eaf4c` 移除该键），访问日志按来源拆分写入（见 §4b、D018/D022）。
- 字幕相关：`record_subtitle` 不是环境变量/全局键，按次或按房间配置（见 §4e）。
- 无效 env 值：启动时告警一次并回退内置默认（FEATURES-V2 键同规则）。

## 10. 排障

| 现象 | 原因/处理 |
|---|---|
| `PUT /config` 400 "未知的配置项" | 键不在 `/config` schema；FEATURES-V2 键请用 `/settings`，敏感键用 `/config/secrets`。 |
| 400 "该配置项由环境变量提供" | 系统环境变量优先级最高且锁定；改 `.env`/`config.json` 不生效，需改环境变量并重启。 |
| 400 校验失败（`必须是整数`/`不能大于`/`必须是 true 或 false`） | 按 schema 的 kind/min/max/enum 修正；数值键不能带单位。 |
| `secrets.json` 权限不是 0600 | `PUT /config/secrets` 写入时会收紧并告警；也可靠入口/手工 `chmod 600`。 |
| 改了配置但行为没变 | 非特性键需要重启（看 `restart_required`）；特性键只对新会话生效。 |
| `.env` 不生效 | 搜索顺序 `ENV_FILE` → `./.env.local` → `./.env` → exe 同目录；同名键系统环境变量优先。 |
| `config.json` 损坏/被忽略 | 启动日志有告警，文件被当作空；修复 JSON 后重启（未知键会被保留写入）。 |
| `PUID/PGID` 与镜像内 ID 重复 | 入口按 LinuxServer.io 的 `-o` 语义允许重复，如 `PGID=100` 复用 `users` 组；若不想重复，换一个空闲 id（默认 10001）。 |
| records 启动很慢 | 入口不会递归 chown 录像目录；若旧目录属主不同，请宿主机自行 `chown -R` 或调整目录权限。 |
| `GET /convert/providers` 为空 | slim 镜像无转码后端（`enabled=false`），转码入口/相关配置会禁用；需换 `-full` 镜像。 |
| 文件名不是期望的新模板 | 默认模板为 `{roomid}-{uname}/{date}_{time}_{title}`；显式空模板=旧版命名；旧文件不会重命名。 |
| 标题正则/模板 400 | `TITLE_FILTER_PATTERNS` 每行须为合法 RE2；模板禁止绝对路径、`..`、反斜杠、控制字符、空段。 |
| 标题切段不触发 | `SEGMENT_BY_TITLE=true` 且需要访问直播 API；`TITLE_POLL_SECS` ≥5（默认 20），错误仅告警。 |
| 封面缺失 | `SAVE_STREAM_COVER=true`；封面抓取为尽力而为（5s 超时、20MB、image/*），失败仅告警。 |
| 修复降级（repair=degraded） | 侧车崩溃/不可用时会重试一次后透传，录制不中断；检查 `FLV_REPAIR_BIN` 与 `flvrepair --version`。 |
| B05 自定义 host 失败 | 自定义 API host 必须反代官方 API（含 WBI）；失败自动回退官方/original URL，录制不中断。 |
| 设置 API 401/403 | 启用认证时 GET 需 admin/viewer、写需 admin；先 `POST /login` 并携带 cookie。 |
| 日志页提示“未启用” | `LOCAL_LOGS_ENABLED=true` 并重启（该键 `restart_required`）；可在 `deploy/.env` 或设置 → 系统配置 → 日志 中开启。 |
| 日志页一直“等待日志写入” | 检查 `LOCAL_LOGS_PATH` 目录存在且对 `PUID`/`PGID` 可写（默认 `<DATABASE_DIR>/bilirec.log`，镜像内 `/app/database/bilirec.log`）。 |
| 下载日志 404 | `LOCAL_LOGS_ENABLED=false` 或当前日志文件不存在（轮转后的备份不提供下载）；先启用并产生新日志。 |
| viewer 看不到“日志”或请求 403 | 日志查看仅管理员；viewer 只读权限不能访问 `/logs`、`/logs/download`。 |
| `/logs?lines=` 返回 400 | 值必须是整数且在 1–2000；默认 500。 |
| `/logs` 看不到最新一行 | 每次最多读取/展示尾部 2 MiB，或请求行数小于文件行数（`truncated=true`）；下载接口返回当前文件完整内容。 |
| 预览 401/403 | 预览仅管理员：未登录 401、viewer 403；用 admin 会话 cookie 重试。 |
| 预览 409 | 该房间当前没有正在录制的会话、分段未知格式，或刚开播 10 秒内仍未索引到关键帧；先确认正在录制；历史队列溢出降级后该分段不可预览（日志有 `预览历史降级`），等待下一分段。 |
| 预览画面/弹幕卡顿、延迟越来越大 | 反代缓冲了 SSE/媒体流（见 §4d 的 `proxy_buffering off`/`gzip off`）；或读端太慢导致落后超过 `PREVIEW_MEDIA_MAX_QUEUED_BYTES` 被断开（日志含“读端落后于历史写头或历史已裁剪”），可调大该键后重启或修复反代。 |
| 预览拖到很早位置从头开始/弹出直播边缘 | 目标早于 `startSec`（分段首个关键帧）按最早可回看处理；查看 `/info` 的 `startSec`/`edgeSec`。 |
| 预览只看到最近约 60 秒弹幕 | 旧版无 `from` 的 `/events` 连接只补发约 60 秒；新前端始终带 `from` 回放 `ts >= from` 的侧车行（仍受侧车文件本身与 512 条交界去重窗口限制，无持久 DVR）。 |
| 预览尾窗内存占用高 | 共享尾窗保存尚未落盘的字节，上限由 `PREVIEW_TAIL_MAX_BYTES`（默认 128 MiB）控制；超出淘汰最旧字节，录制不受影响。可按内存预算调小后重启。 |
| 预览历史读取结束（EOF）/ 跳到很早位置无数据 | 录制文件被外部移动或删除时，历史读端按分段结束处理（日志含“录制文件已不存在/读取录制文件失败”）；保持录制文件原位于分段结束。 |
| `/files/subtitle/...` 返回 400 | 请求的是正在录制的分段；等分段收尾后再取。 |
| `/files/subtitle/...` 返回 404 | 同目录同名 `.vtt` 不存在：确认房间开启 AI 字幕、本次以 `record_subtitle=true` 启动，或该分段没有有效字幕 cue（无 cue 不落盘）。 |
| 字幕不生成 | 默认关闭；手动开录需带 `record_subtitle=true`，自动开录需房间配置 `record_subtitle=true`；纯音频不提取。外部下载器/FLV 修复路径的 SEI 保留尚未实机验证，建议原生下载器（见 §4e）。 |
| 成功请求仍写入 access 日志 | fork 没有 `SILENT_ACCESS_LOG`（上游 Skip 修复未恢复，见 D022）；访问日志按来源写到 `access/current.log`，可用 `LOCAL_LOGS_GROUPS` 控制类别（见 §4b）。 |
| 重开视频没有自动续播 | 确认是 VOD（非预览）、路径为相对 `OUTPUT_DIR` 的同一路径、`GET /playback/progress?path=` 返回 200；`PLAYBACK_PROGRESS_MAX_ENTRIES=0` 时 `GET` 404、`PUT` 返回 `saved:false`（关闭记忆，见 §4f）。 |
| `PUT /playback/progress` 返回 400 | `path` 为空/绝对路径/含 `..`/含 NUL/超过 1024 字节，或 `positionSec`/`durationSec` 为负数/非有限数/非数字，或 JSON 无法解析。 |
| 播放进度 404/无法写入但录制正常 | 检查启动日志是否有“播放进度记忆：打开数据库/bucket ... 失败，已关闭播放进度记忆”；数据库不可用时服务自动降级为关闭记忆，修复 `DATABASE_DIR` 权限或损坏文件后重启。 |
| 播放进度记录数超过设定容量 | 容量在每次写入时生效；调小后已有记录在下一次进度写入时按 `updatedAtMs` 淘汰到新上限（见 §4f）。 |

## 11. 验证与已知限制

- 离线 E2E：`make e2e`（构建 → 回放源 → 下载器 → flvrepair → 后端 API → FEATURES-V2/CONFIG-V2
  配置/鉴权/来源优先级/默认文件名/转码能力 → 预览 401/403/409、字幕 404、浏览 `start`/`end`
  过滤与非法 400、`/config` schema 含预览队列键）。`python3 scripts/origin.py --selftest` 验证回放源。
- 真实直播录制为可选：设置 `E2E_LIVE_ROOM_ID` 后运行（需要外网与正在直播的房间）；离线不会伪造开录。
- 已知限制：B05 依赖 B 站 API 可用性（失败回退）；CloudConvert 需要密钥；前端 nginx-only 镜像不涉及
  PUID/PGID；Docker 推送/发布流程见 [RELEASE-CI.md](RELEASE-CI.md)。
- 预览限制：仅管理员、无 Range/DVR、仅补发约 60 秒互动，反代必须关闭缓冲（见 §4d）。
- AI 字幕限制：需要房间开启 AI 字幕；外部下载器/FLV 修复路径下 SEI 是否保留尚未实机验证，
  提取建议使用原生下载器（见 §4e）。
