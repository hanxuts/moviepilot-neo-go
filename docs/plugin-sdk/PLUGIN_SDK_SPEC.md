# MoviePilot-Neo-Go Plugin API v1 完整开发规范（AI-Friendly Single-File Spec）

> **适用版本**：MoviePilot-Neo-Go `v2.x`（`api_version: 1`）
> **运行形态**：一期统一采用 `runtime: binary`（独立子进程 + Unix Domain Socket 双向 HTTP/JSON 通信；任何语言只要实现本协议均可开发，Go 开发者推荐使用 `github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk`）。
> **架构红线**：插件**严禁**直连宿主 SQLite/PostgreSQL 数据库、**严禁**读取宿主 `app.env` 或站点 Cookie / 存储凭据 / Emby API Key / TMDB Key；全部受权能力必须经由宿主 UDS `/host/v1/*` 能力桥按「`manifest.yaml` 声明 ∩ 用户授权快照」最小权限原则调用。

---

## 1. 信任模型与安全隔离

| 信任等级 | 来源判定 | 包完整性校验 | 自定义前端执行方式 | 安装提示 |
|---|---|---|---|---|
| `official` | 内置官方源，由 `mp-neo` 二进制内置 ed25519 公钥验签 | ed25519 签名 + `sha256` | 同源 Shadow DOM（`mount(el, ctx)`；官方插件额外向下兼容 React 直挂导出） | 普通 |
| `verified` | 出现在官方签名的 `verified_publishers` 中，且作者 `registry.json.sig` 通过对应公钥验签 | ed25519 签名 + `sha256` | 同源 Shadow DOM（`mount(el, ctx)`） | 普通，标注已认证作者 |
| `community` | 任意第三方自添源或本地上传的 `.tar.gz`/`.zip` 包 | 仅 `sha256` | `<iframe sandbox="allow-scripts allow-forms">`（**严禁** `allow-same-origin`）+ `postMessage` 桥 | 红色风险警告，逐项勾选确认高危权限 |

> **安全边界说明**：Shadow DOM 只隔离样式、不隔离脚本。因为主站登录态存在 `localStorage`，`community` 级插件必须运行在无 `allow-same-origin` 的 `sandbox` iframe 中，彻底隔离主站存储与 DOM，所有接口请求通过 `postMessage` 经宿主代发并限定在本插件 `/api/v1/plugin/proxy/<id>/` 前缀内。

---

## 2. 目录结构与 `manifest.yaml`（`api_version: 1`）

安装目录位于 `<CONFIG_DIR>/plugins/<id>/`：

```text
<id>/
├── manifest.yaml         # 必需：插件清单（API v1）
├── <binary>              # 必需：可执行文件（与当前 GOOS/GOARCH 匹配）
├── icon.png              # 可选：插件图标
├── bin/                  # 可选：随包附带的辅助二进制（宿主会优先于系统 PATH 探测）
└── ui/
    ├── index.html        # community(iframe) 模式入口
    └── dist/
        ├── index.mjs     # official/verified(Shadow DOM) ESM 入口
        └── style.css     # 可选：自动注入 ShadowRoot 的样式表
```

### 2.1 `manifest.yaml` 完整字段示例

```yaml
api_version: 1
runtime: binary
id: HyruleSubtitleStarter         # 必需：^[A-Za-z][A-Za-z0-9_-]{1,63}$
storage_namespace: HyruleSubtitleStarter # 可选，默认同 id（用于 plugindata / PluginConfig:<ns> 隔离）
name: 海拉鲁字幕工坊示例
version: 1.0.0                    # 必需：SemVer（如 1.0.0 / 1.2.3-rc.1）
min_core_version: "2.0.0"         # 可选：最低兼容核心版本（兼容 v2.0.0-go 后缀）
max_core_version: "3.0.0"         # 可选：最高兼容核心版本
description: 演示 Multipart 上传、事件与游标补拉、识别/TMDB、Emby 局部刷新、字幕写回、工作流节点与 MCP 工具
author: CommunityDev
author_url: https://github.com/example/hyrule-starter
icon: icon.png
label: 字幕,自动化,参考模板
order: 50
auth_level: 1
binary: hyrule-starter            # 必需：相对插件目录的可执行文件路径（禁止绝对路径与 ..）

# 最小权限声明（安装与升级时由管理员审批写入 PluginGrants:<id> 快照）
permissions:
  - kv:read
  - kv:write
  - config:read
  - config:write
  - storage:read
  - storage:write
  - media:recognize
  - metadata:read
  - transfer:read
  - site:read
  - mediaserver:write
  - notify:send
  - ui:esm
  # 跨插件 RPC 需显式指定目标插件 ID，禁止通配符：
  # - plugin:call:OtherPluginID

# 订阅的异步系统事件白名单（投递至插件 UDS /_internal/event）
events:
  - transfer.complete
  - media.scraped

# 同步 Hook（身份拦截 800ms；元数据/季集修正 30s；登录超管无条件豁免；单插件超时自动熔断跳过）
hooks: []
  # 可选：auth.intercept | subscribe.intercept | message.action | transfer.rename | episode.remap | metadata.tmdb | media.correct

# 外部二进制依赖探测（先查 <pluginDir>/bin，再查 PATH；结果经 MP_PLUGIN_BIN_<UPPER_NAME> 注入）
requires:
  binaries:
    - ffmpeg

# 资源护栏（宿主每 15s 采样整棵进程组 RSS，含子进程；连续 2 次超限终止并计入 3 次熔断）
resources:
  max_memory_mb: 512              # 默认 512

# HTTP 透明代理（/api/v1/plugin/proxy/{id}/{rest...} -> 插件 UDS /_proxy/{rest}）
http_proxy:
  enabled: true
  max_body_mb: 64                 # 默认 64，硬上限 256
  max_concurrency: 8              # 默认 8
  routes:
    - prefix: /public/            # 默认全路由要求 admin；可按前缀放宽到 user
      min_role: user              # admin | user

# 跨插件 RPC 导出白名单（被调方必须显式声明）
exports:
  - sync_subtitle

# 声明式定时任务（标准 5 段 Cron）
cron_jobs:
  - id: catchup_transfers
    name: 整理历史游标补拉
    expr: "*/10 * * * *"
    action: /catchup
    description: 按 transfer_id 游标补拉可能错过的整理完成记录

# 工作流节点注册（宿主自动映射为 plugin.<ID>.<ActionID>）
workflow_actions:
  - id: scan_subtitles
    name: 扫描并写入外挂字幕
    description: 识别目标路径并触发媒体服按路径刷新
    inputs:
      - name: fileitems
        label: 文件列表
        kind: list
    outputs:
      - name: subtitle_count
        label: 匹配字幕数
        kind: number

# MCP 工具注册（宿主自动映射为 plugin_<id>_<tool>，仅含 [a-zA-Z0-9_-] 且 ≤ 64 字符）
mcp_tools:
  - name: lookup_subtitles
    description: 按媒体路径或标题查询字幕任务队列状态
    read_only: true               # 仅声明 read_only: true 且获授权后对普通 MCP 用户开放；否则仅限 admin
    input_schema:
      type: object
      properties:
        path:
          type: string
          description: 媒体文件或目录路径
      required:
        - path

# 主站侧边栏导航入口
sidebar_nav:
  - nav_key: main
    title: 海拉鲁字幕
    icon: subtitles
    section: organize             # organize | system | automation | cloud
    permission: admin             # admin | manage | user
    order: 50

# 自定义 UI 声明
ui:
  mode: hybrid                    # json_schema | esm | hybrid
  esm_entry: ui/dist/index.mjs    # Shadow DOM ESM 入口（相对插件目录）
  esm_css: ui/dist/style.css      # 可选：自动注入 ShadowRoot 的样式
  iframe_entry: ui/index.html     # 可选：community 等级 iframe 入口（默认 ui/index.html）
  mount_protocol: mount           # mount | legacy_react | iframe
```

### 2.2 全量权限与风险目录

| 权限标识 | 中文名 | 风险级别 | 说明 |
|---|---|---|---|
| `kv:read` | 读取插件存储 | low | 读取本插件专属 `plugindata` 命名空间键值 |
| `kv:write` | 写入插件存储 | low | 写入/删除本插件专属 `plugindata` 命名空间键值 |
| `config:read` | 读取插件配置 | low | 读取 `PluginConfig:<ns>` 配置字典 |
| `config:write` | 修改插件配置 | medium | 修改 `PluginConfig:<ns>` 配置字典 |
| `storage:read` | 读取媒体库文件 | medium | 查看目录映射、列出本地媒体库文件、流式 Range 读取本地文件 |
| `storage:write` | 写入媒体库文件 | **high** | 向本地媒体库写入白名单伴生文件（字幕/封面/NFO） |
| `media:recognize` | 媒体识别 | low | 调用宿主 NeoLex v2 词法与识别引擎 |
| `metadata:read` | 读取元数据 | low | 复用宿主 TMDB 缓存与代理查询影视详情 |
| `transfer:read` | 读取整理历史 | low | 查询整理历史与安全索引游标 |
| `site:read` | 读取站点摘要 | low | 读取脱敏站点 ID/名称/域名/启用态（严禁含 Cookie/UA/Token） |
| `downloader:read` | 读取下载器状态 | medium | 获取下载器任务快照与磁盘空间 |
| `downloader:write` | 操作下载器任务 | **high** | 删除下载器种子及可选本地文件 |
| `mediaserver:read` | 读取媒体服务器 | medium | 读取 Emby/Jellyfin 用户与媒体库列表 |
| `mediaserver:write` | 操作媒体服务器 | medium | 刷新媒体库路径/条目/计划任务或管理 Emby 用户 |
| `subscribe:read` | 读取订阅列表 | low | 查询活跃订阅状态 |
| `subscribe:write` | 修改订阅 | medium | 新增/归档/删除订阅记录 |
| `user:read` | 读取本地用户 | medium | 获取本地用户摘要（不含密码哈希） |
| `user:write` | 修改本地用户 | **high** | 启停、改名或删除本地非超管用户 |
| `notify:send` | 发送通知消息 | medium | 经宿主向 Telegram/微信/Webhook 发信与编辑消息 |
| `event:emit` | 发送系统事件 | medium | 向宿主 EventBus 广播自定义/业务事件 |
| `ui:esm` | 加载自定义前端 | **high** | 加载插件自定义前端界面（`official`/`verified` 走 Shadow DOM，`community` 走 sandbox iframe） |
| `plugin:call:<TargetID>` | 跨插件调用 | **high** | 调用指定目标插件的已导出 RPC 动作（**严禁通配符 `*`**） |

> **授权快照机制**：宿主将用户批准的权限持久化在 `systemconfig` 的 `PluginGrants:<id>`（含 `version`、`granted[]`、`granted_at`、`granted_by`）。运行期宿主能力桥校验「`manifest.yaml` 声明 ∩ 用户授权快照」。插件升级后若新增未授权权限，对应端点立即返回 `403`，插件列表呈现 `grant_status: "pending_grant"`（待授权），待管理员重新确认后自动生效。

---

## 3. 进程生命周期、环境变量与孤儿进程双保险

### 3.1 宿主注入的环境变量

| 环境变量 | 说明 |
|---|---|
| `MP_PLUGIN_ID` | 插件规范 `manifest.id` |
| `MP_PLUGIN_SOCKET` | 插件必须监听的 Unix Domain Socket 绝对路径（权限 `0600`） |
| `MP_HOST_SOCKET` | 宿主能力桥监听的 Unix Domain Socket 绝对路径 |
| `MP_HOST_TOKEN` | 每次拉起随机生成的 64 字符 Hex Scoped Token（调用宿主与校验入站均必填） |
| `MP_PLUGIN_DIR` | 插件安装目录绝对路径 |
| `MP_PLUGIN_DATA_DIR` | 插件私有持久化数据目录 `<CONFIG_DIR>/plugin_data/<id>`（升级/卸载默认保留） |
| `MP_PLUGIN_TEMP_DIR` | 插件临时目录 `<CONFIG_DIR>/plugin_tmp/<id>`（宿主启动时自动清理 24h 前旧文件） |
| `MP_CORE_VERSION` | 宿主核心版本（如 `v2.0.0-go`） |
| `MP_PARENT_WATCH` | 值为 `stdin` 时，插件必须在 stdin 收到 EOF 时 ≤ 1 秒优雅退出；未设置时不得因 `/dev/null` 自杀 |
| `MP_PLUGIN_BIN_<NAME>` | `requires.binaries` 探测到的外部二进制绝对路径（如 `MP_PLUGIN_BIN_FFMPEG=/usr/bin/ffmpeg`） |

### 3.2 握手、心跳与停机时序

1. **启动与监听**：宿主拉起插件进程后（独占进程组 PGID，Linux 附加 `Pdeathsig=SIGKILL`，并写 `<runDir>/pids/<id>.json`），轮询插件 UDS `GET /_internal/health`（请求头 `X-Plugin-Token: <MP_HOST_TOKEN>`）。
2. **初始化**：健康握手返回 `{"ok": true}` 后，宿主发送 `POST /_internal/init`，载荷含 `plugin_id`、`storage_namespace`、`superuser`、`config`。
3. **运行监控**：
   - 健康心跳默认每 `10s` 探测 `/_internal/health`，连续失败 `3` 次强杀重启；
   - 资源看门狗每 `15s` 采样整个进程组（含 ffmpeg 等子进程）RSS 总和，连续 `2` 次超出 `resources.max_memory_mb` 终止并计入崩溃计数；
   - 短时间连续崩溃 `3` 次进入 `circuit_open`（熔断标红），稳定运行 `30s` 后重置计数。
4. **优雅停机**：宿主调用 `POST /_internal/stop`，超时后向进程组发送 `SIGTERM` / `SIGKILL`。
5. **孤儿进程回收**：若宿主异常 `kill -9`，插件监听 `MP_PARENT_WATCH=stdin` 的 EOF 立即退出；宿主下次重启时读取 `<runDir>/pids/<id>.json` 校验存活且可执行文件路径匹配后回收整个残余进程组。
6. **日志接入**：插件 `stdout`/`stderr` 自动按行汇入宿主 NeoLog v2 专属板块 `plugin:<id>`；推荐输出单行 JSON `{"level":"INFO","msg":"...","fields":{...}}`。

---

## 4. 插件侧 UDS 服务端端点契约

插件监听 `MP_PLUGIN_SOCKET`，所有内部端点必须校验 `X-Plugin-Token`（`/_proxy/*` 校验 `X-MP-Plugin-Token`）：

| 方法与路径 | 说明 |
|---|---|
| `GET /_internal/health` | 必需。返回 `{"ok":true,"plugin_id":"...","version":"...","enabled":true,"uptime_sec":12,"sidebar_nav":[...],"cron_jobs":[...]}` |
| `POST /_internal/init` | 必需。接收 `InitRequest`，返回 `InitResponse` |
| `POST /_internal/stop` | 必需。释放资源并返回 `{"success":true}` 后退出 |
| `GET /_internal/ui-schema` | 可选。返回声明式 JSON UI Schema |
| `POST /_internal/event` | 可选。接收宿主转发的 `PluginEvent`（见第 6 节） |
| `POST /_internal/cron/{job_id}` | 可选。触发声明的 Cron 任务 |
| `POST /_internal/hook/auth` | 可选。同步登录拦截（800ms 硬超时熔断放行） |
| `POST /_internal/hook/subscribe` | 可选。同步订阅拦截（800ms 硬超时熔断放行） |
| `POST /_internal/hook/tmdb-metadata` | 可选。TMDB 原始 JSON 改写，单插件最多 30s，异常保留上游数据 |
| `POST /_internal/hook/media-correction` | 可选。搜索、订阅与整理资源季集范围修正，单插件最多 30s |
| `POST /_internal/hook/transfer-rename` | 可选。同步链式整理重命名 Hook（800ms 硬超时熔断跳过，对应 `hooks: [transfer.rename]` 与能力标识 `hook.transfer_rename.v1`） |
| `POST /_internal/hook/episode-remap` | 可选。同步批量季集映射修正 Hook（单批 `max(HookTimeout, 2s)` 超时熔断跳过，详见 4.1 节） |
| `POST /action/workflow/{action_id}` | 声明 `workflow_actions` 时必需（可通过 `workflow_actions[].action` 覆盖路径）。在插件 `HandleAction` 中处理，接收 `{"action_id":"...","params":{...},"context":{...}}`，返回 JSON 对象 |
| `POST /action/mcp/{tool_name}` | 声明 `mcp_tools` 时必需（可通过 `mcp_tools[].action` 覆盖路径）。在插件 `HandleAction` 中处理，接收 MCP 工具 `arguments` JSON 并透传 `X-MP-Actor`/`X-MP-Role`，返回结构化 JSON 结果 |
| `POST /action/{export_action}` | 声明 `exports` 时必需。跨插件 RPC 入口（经 `HandleAction` 路由），请求头含 `X-MP-Caller-Plugin` 与 `X-MP-Call-Depth` |
| `ANY /action/{path...}` | 兼容传统 JSON Action 路由（由 `/api/v1/plugin/{id}/action/{path...}` 转发） |
| `ANY /_proxy/{rest...}` | `http_proxy.enabled: true` 时的透明流式反代入口（支持 `multipart/form-data`、Range、文件下载等） |

### 4.1 同步 Hook 契约：`episode.remap`（`POST /_internal/hook/episode-remap`）

`episode.remap` 用于在搜索、RSS、订阅与整理链路中，由外挂插件对剧集/番剧的季号与集号进行批量同步修正（如将连续放送番剧的绝对集号重映射到目标季集，或拆分跨季合集包）。

> **声明方式与权限模型**：
> - 插件仅需在 `manifest.yaml` 的 `hooks` 中声明 `episode.remap`（沿用现有 `manifest.hooks` 机制，**无需且不存在**额外 `hook:episode.remap` 权限项）；若插件内部需要调用宿主元数据或下载上下文能力桥，再按最小权限原则单独声明对应只读权限（如 `metadata:read`、`downloader:read`）。
> - 宿主通过 `InitRequest.host_features` 与 `GET /host/v1/capabilities` 宣告能力标识 `hook.episode_remap.v1`（Go SDK 常量 `pluginsdk.HostFeatureEpisodeRemapHook`）。
> - 若同期使用 `transfer.rename`（`POST /_internal/hook/transfer-rename`，能力标识 `hook.transfer_rename.v1`），两者同样遵循 `manifest.hooks` 声明、按 `manifest.order` 升序链式执行与超时熔断跳过原则。

#### 批量请求体：`EpisodeRemapRequest`

```json
{
  "scene": "transfer",
  "items": [
    {
      "index": 0,
      "title": "Sample.Anime.S01E13.1080p.WEB-DL.mkv",
      "subtitle": "第13话",
      "path": "/downloads/Sample.Anime.S01E13.1080p.WEB-DL.mkv",
      "media_type": "电视剧",
      "tmdb_id": 12345,
      "tvdb_id": 67890,
      "imdb_id": "tt1234567",
      "douban_id": "34567890",
      "bangumi_id": "400001",
      "media_title": "示例番剧",
      "year": "2025",
      "subscribe_id": 42,
      "target_season": 2,
      "episode_group": "",
      "publish_time": "2025-04-06T12:00:00Z",
      "begin_season": 1,
      "end_season": 1,
      "season_list": [1],
      "begin_episode": 13,
      "end_episode": 13,
      "episode_list": [13],
      "total_episode": 1
    }
  ]
}
```

| 字段 | 类型 | 说明 |
|---|---|---|
| `scene` | `string` | 触发场景枚举（空值时宿主默认按 `"search"` 处理）：<br>- `"search"`：主动搜索候选解析阶段<br>- `"rss"`：RSS 定时刷新候选解析阶段<br>- `"subscribe"`：订阅搜索、订阅匹配与追更阶段<br>- `"transfer"`：自动整理、手动整理、整理预览、目录监控整理、工作流整理与 MCP 整理阶段<br>- `"recognize"`：独立识别阶段（协议保留枚举） |
| `items` | `EpisodeRemapItem[]` | 待修正候选/文件列表（宿主单批最多发送 `200` 条，超量自动分片串行请求） |
| `items[].index` | `int` | 批次内条目的唯一索引，响应体必须原样回传用于精确回写 |
| `items[].title` | `string` | 原始种子标题或待整理文件名 |
| `items[].subtitle` | `string` | 可选，种子副标题或上下文提示 |
| `items[].path` | `string` | 可选，整理场景下的待整理源路径 |
| `items[].media_type` | `string` | 可选，规范媒体类型（如 `电视剧` / `电影`） |
| `items[].tmdb_id` / `tvdb_id` | `int` | 可选，已识别的 TMDB / TVDB 数值 ID |
| `items[].imdb_id` / `douban_id` / `bangumi_id` | `string` | 可选，已识别的 IMDb / 豆瓣 / Bangumi 标识 |
| `items[].media_title` / `year` | `string` | 可选，已识别标准作品名与首播年份 |
| `items[].subscribe_id` | `int64` | 可选，关联订阅 ID |
| `items[].target_season` | `*int` | 可选，当前订阅或整理请求的目标季号（支持 `0` 表示特别篇） |
| `items[].episode_group` | `string` | 可选，关联剧集组 ID |
| `items[].publish_time` | `string` | 可选，种子或候选发布时间 |
| `items[].begin_season` / `end_season` / `season_list` | `*int` / `int[]` | 可选，宿主当前已解析的起始季、结束季与季列表 |
| `items[].begin_episode` / `end_episode` / `episode_list` | `*int` / `int[]` | 可选，宿主当前已解析的起始集、结束集与集列表 |
| `items[].total_episode` | `int` | 可选，宿主当前统计的总集数 |

#### 批量响应体：`EpisodeRemapResponse`

```json
{
  "results": [
    {
      "index": 0,
      "updated": true,
      "source": "MyEpisodeRemapPlugin",
      "begin_season": 2,
      "end_season": 2,
      "season_list": [2],
      "begin_episode": 1,
      "end_episode": 1,
      "episode_list": [1],
      "total_episode": 1,
      "segments": [
        { "season": 2, "episodes": [1] }
      ],
      "skip": false
    }
  ]
}
```

| 字段 | 类型 | 说明 |
|---|---|---|
| `results` | `EpisodeRemapResult[]` | 仅需返回实际修正的条目；未修正条目可省略或设置 `updated: false` |
| `results[].index` | `int` | 对应请求中的 `items[].index`；未命中或 `updated: false` 时宿主自动忽略 |
| `results[].updated` | `bool` | 是否应用本次修正 |
| `results[].source` | `string` | 可选，修正来源标识（留空时宿主自动补填为插件 `manifest.id`） |
| `results[].begin_season` / `end_season` / `season_list` | `*int` / `int[]` | 修正后的季号范围或季列表（宿主自动双向互推归一化） |
| `results[].begin_episode` / `end_episode` / `episode_list` | `*int` / `int[]` | 修正后的集号范围或集列表（宿主自动双向互推归一化） |
| `results[].total_episode` | `*int` | 可选，修正后的总集数（未显式提供时按归一化 `episode_list` 或 `segments` 总集数自动推导） |
| `results[].segments` | `EpisodeRemapSegment[]` | 可选，跨季结构化片段（每项 `{season, episodes[]}`，如 S01E01-E24 拆分为 S01E01-E12 与 S02E01-E12）；存在有效 `segments` 时优先级高于标量字段，若存在 `target_season` 且命中某片段则收敛到目标季，同时保留完整跨季映射表 |
| `results[].skip` | `bool` | 可选，为 `true` 时表示跳过该候选（如订阅/搜索链路主动排除不匹配的错季候选） |

#### 宿主执行语义、超时熔断、链式叠加与防二次偏移规则

1. **零开销快路径**：无运行中声明 `episode.remap` 的插件时，宿主 O(1) 直接返回空结果，不发起任何 UDS I/O。
2. **分片与超时预算**：宿主按单批上限 `200` 条自动分片调用，单批超时预算为 `max(HookTimeout, 2s)`（宿主默认 `HookTimeout = 800ms`，故默认单批硬超时 `2s`），并始终尊重上游 `ctx` 截止时间。
3. **失败静默回退**：单插件超时、UDS 通信失败、返回非 `2xx`、`404`/`405` 或解析异常时，宿主仅写入 `WARN` 日志并立即熔断跳过该插件（保留上游已完成修正），绝不阻塞搜索/RSS/订阅/整理主流程；Go SDK `pluginsdk.EpisodeRemapPlugin` 返回 `err != nil` 时同样静默返回空 `EpisodeRemapResponse{}`。
4. **数值护栏与归一化（`NormalizeEpisodeRemapResult`）**：季号与集号允许 `0`（S00/E00 特别篇），硬上限 `5000`；负数或越界数值自动清洗丢弃，所有字段均无有效变更时回退为 `updated: false`。
5. **多插件链式执行与部分字段叠加（`MergeEpisodeRemapResult`）**：
   - 多插件按 `manifest.order` 升序、同序按 `manifest.id` 字典序稳定串行执行；
   - 上游插件产生有效修正后，宿主立即将最新季集回写到当前批输入上下文并透传给下游插件；
   - 若下游插件仅修正集维度（或仅修正季维度），宿主通过 `MergeEpisodeRemapResult` 自动继承上游已修正的另一维度，防止下游部分修正覆盖丢失上游成果；若下游返回 `skip: true` 或非空 `segments`，则以下游决策为准并保留非空 `source`。
6. **防 `EpisodeOffset` 二次偏移**：经 `episode.remap` 插件修正的候选/文件会被标记 `EpisodeRemapped = true`；在订阅匹配与自动整理链路中，已修正的条目会自动跳过订阅配置的 `EpisodeOffset` 偏移公式，避免插件修正后再被二次偏移导致集号错位。

Go SDK 服务端接入示例：

```go
func (p *MyPlugin) OnEpisodeRemap(ctx context.Context, req pluginsdk.EpisodeRemapRequest) (pluginsdk.EpisodeRemapResponse, error) {
	var results []pluginsdk.EpisodeRemapResult
	for _, item := range req.Items {
		if item.TMDBID == 12345 && item.BeginEpisode != nil && *item.BeginEpisode > 12 {
			s := 2
			e := *item.BeginEpisode - 12
			results = append(results, pluginsdk.EpisodeRemapResult{
				Index:        item.Index,
				Updated:      true,
				BeginSeason:  &s,
				BeginEpisode: &e,
			})
		}
	}
	return pluginsdk.EpisodeRemapResponse{Results: results}, nil
}
```

---

## 5. 宿主侧能力桥端点总表（`/host/v1/*`）

通过 `MP_HOST_SOCKET`（Unix Domain Socket）访问，所有请求必须携带 `X-Plugin-Token: <MP_HOST_TOKEN>`。旧版 `/host/*` 已完全移除。

### 5.0 宿主运行时能力探测（推荐用于向下兼容优雅降级）

| 端点 | Go SDK 方法 | 所需权限 | 说明 |
|---|---|---|---|
| `GET /host/v1/capabilities` | `HostClient.GetHostCapabilities` / `HasHostFeature` | 无（仅需合法 `X-Plugin-Token`） | 返回当前宿主 `core_version`、`api_version`、已装配的 `features` 特性标识清单（如 `hook.episode_remap.v1`、`hook.transfer_rename.v1`、`metadata.tmdb_episodes.v1`、`download.context.v1`、`site.fetch.api.v1`、`subscribe.skip_notify.v1`、`library.lite.v1`、`ui.esm_css.v1`）以及本插件当前已获授权的 `granted_permissions`。宿主同时会在 `POST /_internal/init` 的 `InitRequest.host_features` 中预先下发同一清单。对不支持该端点的老版本宿主，`GetHostCapabilities` 返回包装 `ErrUnsupportedCapability` 的错误，`HasHostFeature` 自动降级返回 `false`，使插件可在不抬高 `min_core_version` 的前提下优雅降级可选能力。 |

### 5.1 存储、KV 与配置

| 端点 | 所需权限 | 说明与约束 |
|---|---|---|
| `GET /host/v1/kv/{key}` | `kv:read` | 读取本插件命名空间 KV，返回 `{"key":"...","found":true,"value":...}` |
| `PUT /host/v1/kv/{key}` | `kv:write` | 写入 `{"value": ...}`（最大 8 MB） |
| `DELETE /host/v1/kv/{key}` | `kv:write` | 删除键 |
| `GET /host/v1/config` | `config:read` | 读取 `PluginConfig:<ns>` 字典 |
| `PUT /host/v1/config` | `config:write` | 保存插件配置字典（最大 4 MB） |

### 5.2 目录映射与文件存储（海拉鲁级能力）

| 端点 | 所需权限 | 参数 / 响应与安全约束 |
|---|---|---|
| `GET /host/v1/directories` | `storage:read` | 返回已配置的本地下载目录与本地媒体库目录（仅路径，无任何凭据） |
| `GET /host/v1/storage/list?path=...` | `storage:read` | 列出本地目录条目；**硬约束**：路径必须位于已配置的本地媒体库根之内，拒绝 `..` 与越界访问 |
| `GET /host/v1/storage/read?path=...` | `storage:read` | 流式读取本地文件内容，**完整支持 `Range` 请求头**（如音频抽轨调轴），路径必须位于已配置本地媒体库根之内 |
| `POST /host/v1/storage/write` | `storage:write` | 写入字幕、封面、NFO 等伴生文件。支持 `multipart/form-data` 或 JSON（含 base64 `content`）指定 `target`（仅 `library_local`）与 `path`。**安全护栏**：仅允许白名单扩展名（`.srt .ass .ssa .vtt .sup .sub .idx .jpg .png .webp .nfo`）、单文件 ≤ `20 MB`、拒绝 `..`、必须在已配置本地媒体库根内 |

### 5.3 媒体识别、元数据、整理历史、站点与媒体服务器

| 端点 | 所需权限 | 说明与安全约束 |
|---|---|---|
| `POST /host/v1/media/recognize` | `media:recognize` | 调用宿主 NeoLex v2 识别文件名/路径/标题，返回结构化解析结果与匹配媒体信息 |
| `GET /host/v1/metadata/tmdb/{type}/{id}` | `metadata:read` | `type` 取 `movie` 或 `tv`，复用宿主 TMDB 缓存与代理，不返回 TMDB API Key |
| `GET /host/v1/metadata/tmdb/tv/{id}/episodes` | `metadata:read` | 逐集 TMDB TV 只读查询（能力标识 `metadata.tmdb_episodes.v1`）。支持可选 `?season=<n>`（非负整数，支持 `season=0` 特别篇；省略时返回全剧各季，最多 50 季、并发上限 4 且单季错误隔离记入 `partial_errors`）与可选 `?language=<lang>`。复用宿主 TMDB 缓存与代理，返回脱敏公开元数据（`tmdb_id`、`name`、`original_name`、`season`、`total_seasons`、`truncated`、`seasons[]`、`episodes[]` 含 `id`/`season_number`/`episode_number`/`name`/`air_date`/`overview`/`runtime`/`still_path`/`vote_average`），严禁暴露 TMDB API Key 或上游代理凭据。错误码：`400`（非法 `id`/`season`）、`403`（未授权 `metadata:read`）、`404`（不存在）、`503`（元数据网关不可用）。 |
| `GET /host/v1/transfer/history?since_id=0&limit=50` | `transfer:read` | 按单调递增 `id > since_id` 游标分页查询整理历史（含 `id`、`src`、`dest`、`dest_storage`、`date`、`download_hash`、`tmdbid`、`title`、`seasons`、`episodes`、`status`），供事件漏收补偿 |
| `GET /host/v1/transfer/safety-index` | `transfer:read` | 分页获取已成功整理的本地安全记录 |
| `GET /host/v1/sites` | `site:read` | 返回脱敏站点列表（`id`、`name`、`domain`、`is_active`），**严禁包含 Cookie、UA、Token、代理** |
| `POST /host/v1/mediaserver/refresh` | `mediaserver:write` | 请求体 `{"server":"","mode":"by_path\|item\|library\|scheduled_task","path":"...","item_id":"...","library_id":"...","task_name":"ScanExternalTrackTask"}`；API Key 留在宿主 |
| `GET /host/v1/mediaserver/emby/servers` | `mediaserver:read` | 查询 Emby 服务器、用户与媒体库目录 |
| `GET /host/v1/mediaserver/emby/user` | `mediaserver:read` | 查询单个 Emby 用户 |
| `POST /host/v1/mediaserver/emby/user/{create\|update\|delete}` | `mediaserver:write` | Emby 用户管理 CRUD |

### 5.4 下载器、订阅、本地用户、通知、事件与跨插件 RPC

| 端点 | 所需权限 | 说明 |
|---|---|---|
| `GET /host/v1/downloaders` | `downloader:read` | 下载器任务与空间快照 |
| `GET /host/v1/download/context?hash=<download_hash>` | `downloader:read` | 按 `hash` 精确查询单条脱敏下载上下文（能力标识 `download.context.v1`，禁止无 `hash` 全表导出）。`hash` 必填且限 `1~128` 位 `[A-Za-z0-9_-]`，复用宿主 `downloadhistory`（兼容 SQLite 与 PostgreSQL 17）。仅白名单返回 `download_hash`、`title`、`year`、`type`、`tmdbid`、`seasons`、`episodes`、`torrent_name`、`torrent_description`、`date`、`created_at`、`media_category`；自动对标题/描述中夹带的 `passkey=`/`authkey=`/`token=`/`sign=`/`cookie=` 等凭据与私有下载链接做掩码脱敏；**严禁返回**宿主机本地路径（`path`/`src`/`dest`）、下载器名称/地址/密码、私有站点域名/URL、种子下载链接及任何凭据明文。错误码：`400`（缺失或非法 `hash`）、`403`（未授权 `downloader:read`）、`404`（查无记录）、`503`（下载上下文网关未配置） |
| `POST /host/v1/downloaders/delete` | `downloader:write` | 删除指定种子 |
| `GET /host/v1/subscribes` | `subscribe:read` | 查询活跃订阅 |
| `POST /host/v1/subscribes/{exists\|add\|history\|delete}` | `subscribe:read` / `subscribe:write` | 订阅查重、提交、归档与清理 |
| `GET /host/v1/users` / `POST /host/v1/users/{status\|rename\|delete}` | `user:read` / `user:write` | 本地非超管用户管理 |
| `POST /host/v1/notify/{send\|edit\|tg-approvers}` | `notify:send` | 发送/编辑通知与校验 TG 审批人 |
| `POST /host/v1/events/emit` | `event:emit` | 向宿主 EventBus 广播事件 |
| `POST /host/v1/plugins/{target}/call/{action}` | `plugin:call:<target>` | 跨插件 RPC；校验被调方 `exports` 白名单；宿主注入 `X-MP-Caller-Plugin`；调用深度上限 `4`；单次超时 `30s` |

#### 5.4.1 Go SDK 只读上下文调用示例（TMDB 逐集与脱敏下载上下文）

```go
// 1. 查询 TMDB TV 逐集（需 manifest.permissions 声明并获授权 metadata:read）
season := 1
epResp, err := host.GetTMDBTVEpisodes(ctx, 12345, &season) // 传入 nil 获取全剧各季逐集
if err == nil {
	for _, ep := range epResp.Episodes {
		_ = fmt.Sprintf("S%02dE%02d %s (%s)", ep.SeasonNumber, ep.EpisodeNumber, ep.Name, ep.AirDate)
	}
}

// 2. 按 download_hash 查询脱敏下载上下文（需 manifest.permissions 声明并获授权 downloader:read）
dlCtx, err := host.GetDownloadContext(ctx, "0123456789abcdef0123456789abcdef01234567")
if err == nil {
	_ = fmt.Sprintf("%s | %s (%s)", dlCtx.TorrentName, dlCtx.TorrentDescription, dlCtx.Date)
}
```

`GET /host/v1/metadata/tmdb/tv/{id}/episodes` 响应示例：

```json
{
  "tmdb_id": 12345,
  "name": "示例番剧",
  "original_name": "Sample Anime",
  "total_seasons": 2,
  "seasons": [
    {
      "season_number": 1,
      "name": "第 1 季",
      "air_date": "2025-01-05",
      "episode_count": 12,
      "episodes": [
        {
          "id": 9001,
          "season_number": 1,
          "episode_number": 1,
          "name": "第 1 话",
          "air_date": "2025-01-05",
          "overview": "首播简介",
          "runtime": 24
        }
      ]
    }
  ],
  "episodes": [
    {
      "id": 9001,
      "season_number": 1,
      "episode_number": 1,
      "name": "第 1 话",
      "air_date": "2025-01-05",
      "overview": "首播简介",
      "runtime": 24
    }
  ]
}
```

`GET /host/v1/download/context?hash=...` 响应示例：

```json
{
  "download_hash": "0123456789abcdef0123456789abcdef01234567",
  "title": "示例番剧",
  "year": "2025",
  "type": "电视剧",
  "tmdbid": 12345,
  "seasons": "S01",
  "episodes": "E13",
  "torrent_name": "[SubGroup] Sample Anime - 13 [1080p].mkv",
  "torrent_description": "第13话 简繁日内封字幕",
  "date": "2025-04-06 20:00:00",
  "created_at": "2025-04-06 20:00:00"
}
```

### 5.5 轻量只读媒体库聚合、文件目标与沙箱安全封面

> **当前范围说明（轻量只读最小集）**：本组接口直接复用宿主现有成功整理记录（`transferhistory`）与既有 `mediaserveritem` 元数据/封面补全（纯数据库与内存聚合，普通请求绝不触发磁盘递归扫盘或逐作品远程刮削）。**不包含**全盘递归扫盘索引引擎、异步刷新任务队列、快照版本锁、`/host/v1/library/changes` 增量游标、媒体库变更事件总线或跨 iframe 前端查询缓存协议。

| 端点 | Go SDK 方法 | 所需权限（Grant） | 参数 / 响应与安全边界 |
|---|---|---|---|
| `GET /host/v1/library/media` | `HostClient.ListLibraryMedia` | `metadata:read` | 参数：`type`（`movie`\|`tv`\|`""`）、`query`（标题/年份）、`page`（默认 `1`）、`page_size`（默认 `30`，上限 `100`）。按作品聚合稳定分页返回 `media_id`（有 TMDB ID 时优先 `tmdb:<type>:<id>`，无 TMDB ID 时按类型+规范化标题+年份确定性生成 `work:<type>:<hash>`，不伪造元数据）、`title`、`year`、`tmdb_id`、`imdb_id`、`poster_url`、`backdrop_url`、`artwork_ref`、`file_count`、`season_count`、`seasons`、`updated_at` 及 `source`。**安全红线**：列表响应严禁泄露任何物理文件路径，并实时按当前授权目录边界过滤。 |
| `GET /host/v1/library/media/{id}/targets` | `HostClient.ListLibraryTargets` | `storage:read` | 参数：`season`（可选按季筛选）、`page`（默认 `1`）、`page_size`（默认 `100`，上限 `200`）。返回作品在当前授权目录内的本地文件目标（`file_id`、`storage`、`path`、`file_name`、`size`、`season`、`episode`、`transfer_id`、`updated_at`），支持多季/多集/同集多版本；`path` 可直接传给 `HostClient.ReadStorageStream`。**安全红线**：目录或权限撤销后立刻不可见，绝不越权返回缓存路径。 |
| `POST /host/v1/library/artwork/resolve` | `HostClient.ResolveLibraryArtwork` | `metadata:read` | 请求体 `{"artwork_ref":"...","poster_url":"...","kind":"poster\|backdrop","width":500}`，返回 `{"url":"/api/v1/plugin/artwork?token=...","expires_at":...}`。将合法 TMDB 图片路径或宿主 `mediaserveritem` 已存在的受控媒体服图片引用解析为短时（默认 20 分钟）HMAC-SHA256 签名只读代理 URL，供无 `allow-same-origin`、无 Cookie 的社区沙箱 iframe 直接 `<img src>` 加载。**安全红线**：无图或无匹配媒体服条目时安全返回空 URL；严禁暴露 TMDB Key、媒体服 Key、Cookie 或内网地址；拒绝任意外部非法 URL、SSRF 目标与路径穿越（返回 `403`）；代理端点仅放行安全 `image/*`（拒绝 SVG/HTML）并强制附带 `X-Content-Type-Options: nosniff`、`Cross-Origin-Resource-Policy: cross-origin` 与 `Cache-Control: private, max-age=...`。 |

---

## 6. 异步事件模型（至多一次 + 游标补偿）

### 6.1 标准事件 DTO

宿主订阅 L1 `eventbus`，按 `manifest.events` 白名单经每插件独立有界队列（容量 `64`，单次投递超时 `2s`）异步推送到插件 UDS `POST /_internal/event`：

```json
{
  "seq": 42,
  "id": "evt-01abc",
  "type": "transfer.complete",
  "source": "transfer",
  "trace_id": "tr-98f1a2",
  "timestamp": "2026-12-11T12:00:00Z",
  "payload": {
    "transfer_id": 108,
    "title": "星际穿越",
    "year": "2014",
    "type": "电影",
    "tmdbid": 157336,
    "src": "/downloads/Interstellar.mkv",
    "dest": "/media/外语电影/星际穿越 (2014)/星际穿越.mkv",
    "dest_storage": "local"
  }
}
```

支持的公共事件类型：`transfer.complete`、`subscribe.matched`、`download.added`、`media.scraped`（以及 `message.action`）。

### 6.2 可靠消费模式（必读）

> **投递语义为「至多一次」（Best-Effort）**：当插件正在重启、崩溃熔断或有界队列（64）满时，实时推送的事件可能丢失。
> **推荐做法**（海拉鲁自动字幕队列范式）：
> 1. 收到 `transfer.complete` 后完成处理，并将 `last_transfer_id` 持久化到 `/host/v1/kv/last_transfer_id`；
> 2. 在插件启动完成 `Init` 后及 Cron 定时任务中，调用 `GET /host/v1/transfer/history?since_id=<last_transfer_id>&limit=50` 补拉所有遗漏的整理记录，幂等处理并推进游标。

---

## 7. HTTP 透明代理与短时签名 URL

### 7.1 透明代理契约

- 外部入口：`ANY /api/v1/plugin/proxy/{id}/{rest...}`
- 转发目标：插件 UDS `/_proxy/{rest}`（流式 `httputil.ReverseProxy`，天然支持大体积 `multipart/form-data` 上传、SSE 与二进制文件流）
- 鉴权：默认要求管理员；若 `manifest.http_proxy.routes` 中有匹配 `/{rest}` 的前缀规则且 `min_role: user`，则放宽至普通登录用户；亦支持通过 `?sig=` 携带短时签名令牌免 Bearer 头访问。
- 体积与并发限制：`http.MaxBytesReader` 限制请求体（默认 `64 MB`，上限 `256 MB`，超限返回 `413`）；每插件并发上限默认 `8`（超限返回 `429`）。
- **入站头清洗**：宿主转发前**强制剥离** `Authorization`、`Cookie` 及全部客户端伪造的 `X-MP-*` 头，然后由宿主重新注入：
  - `X-MP-Plugin-Token`: 当前插件 Scoped Token
  - `X-MP-Actor`: 当前操作用户名
  - `X-MP-Role`: `admin` 或 `user`
  - `X-MP-Trace-ID`: 链路追踪 ID
- **响应头加固**：宿主对代理响应强制附加 `X-Content-Type-Options: nosniff`、`Content-Security-Policy: sandbox`；若 `Content-Type` 包含 `text/html`，强制改写 `Content-Disposition: attachment` 防止存储型 XSS。

### 7.2 短时签名令牌（供 `<img>`、`<audio>`、浏览器直接下载）

浏览器原生标签无法附带 `Authorization: Bearer` 头。前端可调用：

- `POST /api/v1/plugin/proxy-sign`
  - 请求体：`{"plugin_id": "HyruleSubtitleStarter", "path": "/preview/123.srt"}`
  - 响应：`{"success": true, "data": {"sig": "...", "url": "/api/v1/plugin/proxy/HyruleSubtitleStarter/preview/123.srt?sig=...", "expires_at": 1765454460}}`
- 令牌默认有效期 **60 秒**，强绑定 `plugin_id + path + actor + role + expires_at`，过期或篡改返回 `401/403`。

---

## 8. 前端自定义 UI 两种挂载方式

主站自动为插件静态资产附加版本参数 `?v=<version>-<sha8>` 防 HTTP 缓存命中旧版；`resolvePluginEsmUrl` 严格拒绝 `http://`/`https://` 远程脚本，仅允许 `/api/v1/plugin/assets/<id>/...`。

### 8.1 `official` / `verified`：同源 Shadow DOM（`mount(container, ctx)`）

ESM 模块需导出 `mount(container: HTMLElement, ctx: PluginMountContext): void | (() => void)`（或返回带 `unmount()` 的句柄）：

```ts
export interface PluginMountContext {
  pluginId: string
  trustLevel: 'official' | 'verified' | 'community'
  proxyBaseUrl: string           // 如 "/api/v1/plugin/proxy/HyruleSubtitleStarter"
  portalRoot: HTMLElement        // ShadowRoot 内部的弹层挂载容器（供 Vue <Teleport> / React Portal）
  theme: 'dark' | 'light'
  onThemeChange: (cb: (theme: 'dark' | 'light') => void) => () => void
  fetch: (subPath: string, init?: RequestInit) => Promise<Response> // 仅限 proxyBaseUrl 前缀内
  signUrl: (subPath: string) => Promise<string>                     // 返回带 ?sig= 的 60s 短链
  toast: { success(m: string): void; error(m: string): void; info(m: string): void }
  navigate: (to: string) => void
}
```

> **Shadow DOM 已知限制（插件前端必读）**：
> 1. **`@font-face`**：浏览器规范不允许在 ShadowRoot 内声明有效全局 `@font-face`，自定义字体必须依赖宿主声明或系统字体栈。
> 2. **Tailwind CSS v4 / CSS 变量**：将样式中的 `:root` 替换或映射为 `:host`，否则变量无法命中 ShadowRoot 内部元素。
> 3. **弹窗 / Dropdown / Tooltip 传送门**：Vue `<Teleport :to="ctx.portalRoot">` 或 React `createPortal(node, ctx.portalRoot)` 必须显式指定 `ctx.portalRoot`；若默认传送到 `document.body`，将会丢失 ShadowRoot 内的样式。

### 8.2 `community`：隔离 `sandbox` iframe + `postMessage` 桥

宿主渲染：

```html
<iframe
  sandbox="allow-scripts allow-forms"
  src="/api/v1/plugin/assets/<id>/ui/index.html?v=<version>-<sha8>"
/>
```

- **不含 `allow-same-origin`**：iframe 处于独立 opaque origin，无法访问主站 `localStorage`、Cookie 或父页面 DOM，亦不会跨文档继承宿主 `<html>` 上的 CSS 自定义属性。
- **同插件静态子资源自动签名通行**：宿主在加载 `.html` 入口时透明签发插件作用域短时资产令牌，重定向至 `/api/v1/plugin/assets-signed/{token}/{id}/...` 并附带 `Access-Control-Allow-Origin: *` 与 `Cross-Origin-Resource-Policy: cross-origin`（不含 `Access-Control-Allow-Credentials`）。HTML 内相对引用的 `./assets/*.mjs`、`./style.css`、字体与图片均自动继承 `{token}`，无需修改构建产物源码。
- **官方 Bridge 客户端 SDK 与设计令牌自动同步**：宿主在 `/api/v1/plugin/bridge.js` 提供零构建依赖的客户端脚本（同源源码与 TS 类型定义见 `docs/plugin-sdk/bridge.js` 与 `docs/plugin-sdk/bridge.d.ts`）。引入后会自动发送 `ready`、挂载 `ResizeObserver` 持续上报 `resize`（消除加载超时遮罩），并暴露 `window.mpPluginBridge`（`fetch` / `signUrl` / `toast` / `navigate` / `getTheme` / `getTokens` / `openLogModal` / `onThemeChange`）。
  - 宿主在握手初始化与每次明暗主题/强调色切换时，会自动通过 `postMessage` 将主站 `web/src/design-system/tokens.css` 当前生效的全部 CSS 自定义属性（`--bg-*`、`--fg-*`、`--border-*`、`--accent-*`、`--status-*`、`--tone-*` 等）推送至沙箱 iframe。
  - 客户端 `bridge.js` 对变量名（仅限 `--[a-z0-9-]+`）与样式值执行严格白名单校验后，直接通过 `document.documentElement.style.setProperty(...)` 写入根节点并同步更新 `document.documentElement.dataset.theme` 与 `document.documentElement.style.colorScheme`（严禁注入 `<style>` HTML 或放宽 `sandbox`），社区插件**零改动**即可直接使用 `var(--bg-surface)`、`var(--fg-primary)`、`var(--border-hairline)` 等主站语义令牌；Canvas/图表类插件亦可调用 `bridge.getTokens()` 同步获取当前生效令牌的浅拷贝。
  - **面板可用高度**：宿主通过同一通道下发 `--mp-panel-available-height`（像素值），表示从 iframe 顶部到页面内容区底部的剩余高度，随窗口和布局变化更新。需要铺满内容区的插件可在内容根节点使用 `min-block-size: var(--mp-panel-available-height, 0px)`，允许详情按内容继续展开。若需从长详情缩回列表，使用 `ResizeObserver` 观察内容根节点并通过 `bridge.reportHeight` 上报实测高度，避免把 iframe 自身高度作为内容下限。
  - **兼容旧版宿主建议**：若插件需向下兼容尚未下发 `tokens` 或未暴露 `getTheme` / `getTokens` 的旧版宿主，建议对方法做特性探测（`typeof bridge?.getTheme === 'function'`、`typeof bridge?.getTokens === 'function'`）并为异步调用附加 `.catch(...)` 兜底，同时在插件 CSS 中保留基础回退色值（如 `color: var(--fg-primary, #181a22)`）。
- **`postMessage` 协议**（双向 `mp-plugin-bridge` v1 通道）：
  - iframe -> 宿主请求：`{ channel: 'mp-plugin-bridge', version: 1, type: 'request', id, method: 'fetch' | 'signUrl' | 'toast' | 'navigate' | 'getTheme' | 'getTokens' | 'openLogModal', payload }`
  - 宿主 -> iframe 响应：`{ channel: 'mp-plugin-bridge', version: 1, type: 'response', id, ok: true, data }` 或 `{ ..., ok: false, error }`
  - iframe -> 宿主就绪/高度：`{ channel: 'mp-plugin-bridge', version: 1, type: 'ready' }`、`{ channel: 'mp-plugin-bridge', version: 1, type: 'resize', height }`
  - 宿主 -> iframe 主题与设计令牌推送：`{ channel: 'mp-plugin-bridge', version: 1, type: 'theme', theme: 'dark' | 'light', colorScheme: 'dark' | 'light', tokens: Record<string, string> }`
  - 文件上传：`fetch` payload 支持 `headers: { 'Content-Type': 'multipart/form-data; boundary=...' }` + `body: '<base64>'` + `bodyEncoding: 'base64'`，由宿主还原二进制 `ArrayBuffer` 代发至 `/api/v1/plugin/proxy/<id>/...`，返回 `{ status, statusText, ok, headers, body, bodyEncoding: 'text' | 'base64' }`。

最小可用社区插件 `ui/panel.html` 示例（约 35 行，直接复用宿主自动注入的设计令牌并兼容旧版宿主）：

```html
<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <script src="/api/v1/plugin/bridge.js"></script>
  <style>
    body {
      margin: 0;
      padding: 16px;
      font-family: var(--font-sans, system-ui, sans-serif);
      background: var(--bg-surface, #181a20);
      color: var(--fg-primary, #f4f4f6);
    }
    .card {
      padding: 12px;
      border-radius: 10px;
      background: var(--bg-canvas, #121418);
      border: 1px solid var(--border-hairline, rgba(255, 255, 255, 0.085));
    }
  </style>
</head>
<body>
  <div class="card">
    <h3 style="margin:0 0 8px">社区插件沙箱面板</h3>
    <pre id="out">加载中...</pre>
    <button id="ping">测试代理请求</button>
  </div>
  <script>
    const bridge = window.mpPluginBridge
    if (typeof bridge?.getTheme === 'function') {
      bridge.getTheme().catch(() => 'dark')
    }
    bridge?.onThemeChange?.((theme) => {
      const tokens = typeof bridge.getTokens === 'function' ? bridge.getTokens() : {}
      console.debug('theme synced:', theme, tokens['--accent-primary'])
    })
    async function loadStatus() {
      const res = await bridge.fetch('/status')
      document.getElementById('out').textContent = await res.text()
    }
    document.getElementById('ping').onclick = async () => {
      await loadStatus()
      await bridge.toast.success('已刷新插件状态')
    }
    loadStatus().catch((e) => {
      document.getElementById('out').textContent = String(e)
    })
  </script>
</body>
</html>
```

---

## 9. 工作流节点与 MCP 工具挂点

### 9.1 工作流节点

- `manifest.yaml` 中的 `workflow_actions` 自动注册为节点类型 `plugin.<ID>.<ActionID>`，并实时合并到 `GET /api/v1/workflow/actions`。
- **失效保护**：若画布引用了未安装、已停用、崩溃熔断或权限缺失的插件节点，正式执行与 `/api/v1/workflow/simulate` 模拟推演均返回明确错误 `插件 <ID> 未启用`（或未安装），前端画布标红提示。

### 9.2 MCP 工具

- `manifest.yaml` 中的 `mcp_tools` 自动挂载为 `plugin_<id>_<tool>`（宿主自动将非法字符规范为 `_` 并截断/校验 ≤ 64 字符，满足 `^[a-zA-Z0-9_-]{1,64}$`）。
- MCP `initialize` 返回 `capabilities.tools.listChanged = true`；每当插件启停、重载、安装或卸载时，宿主实时刷新工具表并向活跃客户端发送 `notifications/tools/list_changed`。
- **权限裁剪**：插件 MCP 工具默认 `adminOnly = true`；仅当 `read_only: true` 且管理员在授权快照中显式开放后，普通个人 MCP 令牌（`mpm_`）才可见并调用。

---

## 10. 去中心化分发（`registry.json`）与开发者 CLI

### 10.1 `registry.json` 规范

```json
{
  "schema_version": 1,
  "name": "MoviePilot Community Plugin Registry",
  "updated_at": "2026-12-11T12:00:00Z",
  "verified_publishers": [
    {
      "id": "hyrule-team",
      "name": "Hyrule Team",
      "registry_url": "https://raw.githubusercontent.com/example/mp-plugins/main/registry.json",
      "public_key": "<64-char-hex-ed25519-pub>"
    }
  ],
  "plugins": [
    {
      "id": "HyruleSubtitleStarter",
      "name": "海拉鲁字幕工坊示例",
      "version": "1.0.0",
      "api_version": 1,
      "min_core_version": "2.0.0",
      "description": "...",
      "author": "CommunityDev",
      "permissions": ["kv:read", "storage:read", "storage:write"],
      "artifacts": {
        "linux/amd64": {
          "url": "https://github.com/.../HyruleSubtitleStarter-1.0.0-linux-amd64.tar.gz",
          "sha256": "<64-hex>",
          "size": 12345678
        },
        "linux/arm64": { "url": "...", "sha256": "...", "size": 12000000 },
        "linux/arm/v7": { "url": "...", "sha256": "...", "size": 11500000 },
        "darwin/arm64": { "url": "...", "sha256": "...", "size": 12100000 }
      }
    }
  ]
}
```

- 签名文件：`registry.json.sig` 为对 `registry.json` 原始字节流的 Base64 编码 ed25519 签名。
- 拉取安全策略：宿主拉取 `registry.json` **默认直连**，仅在直连失败时回退加速代理并在 UI 标注「索引经代理获取」；安装包本身可走加速代理，下载后强制校验 `sha256` 与二进制 ELF/Mach-O 架构头。

### 10.2 开发者 CLI 工具链（`mp-plugin-pack` / `mp-neo plugin`）

推荐使用零前端/零数据库依赖的轻量独立二进制 `CGO_ENABLED=0 go build ./cmd/mp-plugin-pack`（与 `mp-neo plugin <subcmd>` 共用同一实现 `internal/pluginhost/pluginctl`）：

- `mp-plugin-pack validate [--build] <dir>`：
  1. 校验 `manifest.yaml`（`api_version`、ID、权限合法性、路径安全、MCP 工具名长度等）；
  2. 打印权限风险分级报告（高/中/低危项）；
  3. 调用 `pkg/pluginsdk/conformance` 真实拉起插件进程，验收 `/_internal/health`、init、HTTP 透明代理回显、事件投递及 `MP_PARENT_WATCH=stdin` EOF 优雅退出（未预先编译二进制时附带 `--build`）。
- `mp-plugin-pack pack <dir>`：
  - 支持交叉编译 `linux/amd64`、`linux/arm64`、`linux/arm/v7`、`darwin/arm64`，打包 `.tar.gz`（自动打入 `ui/dist/index.mjs` 与自包含样式 `ui/dist/style.css`）、计算 `sha256`、生成/更新 `registry.json`，并支持 `--sign-key <ed25519-priv-hex-or-base64-or-file>` 生成 `registry.json.sig` 及 `--verify-official-key` 签名前官方公钥一致性校验。
- `mp-plugin-pack keygen [--out-priv <file>] [--out-pub <file>]`：
  - 生成用于去中心化插件源签名的 Ed25519 密钥对。
- `mp-plugin-pack verify-key --sign-key <key>`：
  - 校验 Ed25519 私钥派生公钥是否命中宿主内置官方信任公钥集合，避免发布流水线出现密钥漂移。
- `mp-plugin-pack dev <dir>`：
  - 开发热重启模式：监听源码与 `manifest.yaml` 变更，自动重新编译并触发本地运行中宿主热重载（或本地拉起验证）。
- Reusable GitHub Action：仓库 `.github/workflows/plugin-pack.yml` 封装轻量 `mp-plugin-pack`，第三方仓库可通过 `uses:` 直接构建多架构压缩包与已签名 `registry.json` 并上传为 Workflow Artifacts（再交由各自 Release 步骤发布）。
- 离线验签缓存：宿主拉取官方插件源验签通过后会原子持久化缓存至 `<CONFIG_DIR>/plugin_registry_cache/official.cache.json`；当远端不可达时优先回退最新本地已验签缓存，再回退二进制内嵌兜底快照。
- 第三方 `go test` 集成：在插件测试中引入 `github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk/conformance` 即可在 CI 自动运行官方一致性测试套件。
- 独立子模块发布说明：`pkg/pluginsdk` 为独立 Go 子模块（`github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk`），对外正式发布时需在公开主仓库打 `pkg/pluginsdk/v1.x.y` 前缀 Tag，第三方插件即可在 `go.mod` 中直接 `require github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk v1.x.y`。
- `plugin pack` 同时保留插件根目录的可选 `LICENSE` / `LICENSE.*`、`COPYING` / `COPYING.*`、`NOTICE` / `NOTICE.*`、`THIRD_PARTY_NOTICES` / `THIRD_PARTY_NOTICES.*` 常规文件；不跟随符号链接。上游许可证及来源声明应放在这些分发资产中。

---

## 11. 元数据与资源季集修正扩展

插件须声明并获授权 `metadata:read`，同时在 `hooks` 中声明 `metadata.tmdb` / `media.correct`。宿主按插件 `order`、ID 稳定串联；未启用或未授权插件不参与。每个插件最多 30s，父请求取消立即生效。异常或非法输出保留当前上游结果并记录警告。

`InitRequest.host_hooks` 广告宿主支持的精确 Hook 名称。依赖这些能力的插件必须检查名称成员关系；旧核心缺少此字段，不应仅凭核心版本号宣称修正已启用。

- `TMDBMetadataPlugin.OnTMDBMetadata` 接收 `TMDBMetadataHookRequest{tmdb_id,resource,season,episode,metadata}`，返回 `{updated,metadata}`。`resource` 为 `tv|season|episode`，`metadata` 为 TMDB API 原始 JSON。不存在的虚拟季/集也会调用 Hook，此时原始数据可为空。`tv.id`、季号、集号必须与请求一致；重复或非法季集号被拒绝。宿主缓存仅保存原始数据，每次返回（含缓存命中）应用 Hook 后再归一化，停用插件不会遗留虚拟季。
- `MediaCorrectionPlugin.OnMediaCorrection` 接收 `MediaCorrectionRequest`，返回 `{updated,season,season_end,episode,episode_end,reason}`。入参含 `tmdb_id,media_type,title,subtitle,publish_date,stage,season,season_end,episode,episode_end,explicit_season,original_season,original_season_end,original_episode,original_episode_end,episode_group,apply_words`；`stage` 为 `recognize|search|subscribe|transfer`。缺失季号默认为 1，不等同于真正特别篇 S00。原始坐标保留跨阶段不变，输出直接用于搜索匹配、订阅覆盖与整理计划。
- `episode_group` 为当前请求选中的 TMDB 剧集组 ID（宿主优先取 `ParsedMedia.EpisodeGroup`，为空时回退 `MediaInfo.EpisodeGroup`）；非空时插件不得再套用标准分季表。`apply_words` 为宿主已应用到资源的自定义识别词规则列表；其中包含 `>>` / `<>` 季集偏移表达式时，插件必须跳过修正以避免二次偏移。
- 整理可附带 `download_history`：`original_torrent_range,target_torrent_range,original_file_range`，每个范围为 `{begin:{season,episode},end:{season,episode}}`。宿主只使用原始种子/文件名与持久化下载时目标快照构造，不将自定义识别词、集数偏移或下载日期伪装为原始证据。`publish_date` 保存原种子发布时间；历史记录缺失时为空。

以下 `HostClient` 方法均通过受授权 UDS `metadata:read` 能力调用。宿主凭据、Token、代理地址绝不出宿主：

- `TMDBRaw(ctx,resource,tmdbID,season,episode)` 返回原始 JSON。`resource` 为 `movie|tv|season|episode`；路径分别为 `/host/v1/metadata/tmdb/movie/{id}/raw`、`/host/v1/metadata/tmdb/tv/{id}/raw`、`/host/v1/metadata/tmdb/tv/{id}/season/{season}/raw`、`/host/v1/metadata/tmdb/tv/{id}/season/{season}/episode/{episode}/raw`。原始桥及插件调用识别/元数据桥具有请求级旁路，避免递归；正常宿主请求仍执行 Hook。
- `TVDBReference(ctx,tvdbID)`：`/host/v1/metadata/tvdb/{id}/reference`，返回 `{source_url,name,seasons:[{season_number,episode_count,name,air_date,episodes:[{episode_number,air_date,name}]}]}`，完整读取官方分页。未配置或不完整的数据是明确错误，不假装空参照成功。
- `BangumiReference(ctx,title)`：`/host/v1/metadata/bangumi/reference?title=...`，返回同类 `seasons` 及 `subjects`；保留条目的 `id,name,name_cn,date,platform,total_episodes,eps,relations` 和分集原始 `sort,ep`，供连续集号/同编号续篇判定。

`MediaCorrectionRequest` 还提供 `anime` 与 `media_title`：`anime` 仅依据宿主实际 TV 元数据中的动画类型 16 判定（不要求日本来源），不能从资源标题猜测；缺少证据时为 false。分季参照元数据改写仍仅对日本来源动画或 CureTMDb 显式条目生效。`media_title` 是规范作品标题，`title` 仍为原始资源标题。两者可用于记录参照服务故障，不得据此制造成功的季集修正。

`source_url` 是去除 userinfo/query/fragment 的实际宿主端点。TVDB 使用宿主配置端点与凭据；插件自定义端点须与之匹配。Bangumi 桥只使用宿主配置端点和代理，不提供任意 URL 的低权限代理。插件自定义 Bangumi 端点可在明确直连模式访问；代理模式应要求配置匹配的宿主端点并明确报告限制。

## 12. 常见错误码与排障速查

| HTTP 状态码 | 场景 | 排查要点 |
|---|---|---|
| `401 Unauthorized` | 缺少或无效 `X-Plugin-Token` / `?sig=` 过期 | 检查插件是否正确透传 `MP_HOST_TOKEN`，或前端签名短链是否超过 60s |
| `403 Forbidden` | 权限未声明、未授权（待授权）、路径越界或扩展名不在白名单 | 检查 `manifest.yaml` `permissions` 与管理员授权快照 `PluginGrants:<id>`；确认目标路径在已配置媒体库根内 |
| `413 Payload Too Large` | 代理请求体超 `http_proxy.max_body_mb` 或 `storage/write` 超 20 MB | 调整 `http_proxy.max_body_mb`（上限 256）或拆分文件 |
| `429 Too Many Requests` | 超过插件 `http_proxy.max_concurrency` | 降低前端并发或等待退避重试 |
| `502 Bad Gateway` | 插件未运行、熔断（`circuit_open`）或 UDS 通信失败 | 查看 `plugin:<id>` 日志板块，确认未触发内存超限或连续崩溃熔断 |
| `504 Gateway Timeout` | 跨插件 RPC 超 30s、事件投递超 2s 或同步 Hook 超 800ms | 优化耗时操作改为异步队列处理 |
