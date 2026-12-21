# 插件生态与 MCP 接入

## 1. 开放插件生态 v2 安全模型

每个插件以独立进程运行，通过宿主分配的 Unix Domain Socket（UDS）与宿主通信：
- **权限显式审批**：插件必须在 `manifest.yaml` 声明所需权限（如 `subscribe:write`、`downloader:write`、`mediaserver:read`），安装或升级新增敏感权限时需管理员审批授权。
- **分级超时**：常规插件动作超时 60s，长耗时动作（`/run`、`/dry-run`、`/scan`、`/sync` 等）与定时任务放宽至 10 分钟，Hook 同步拦截限定 800ms 防阻塞主链。
- **UI 沙箱**：插件前端为标准 ESM 模块，复用主站 Design System 与共享 Tailwind CSS，内置 URL 与 CSP 校验，并在主站设置页清晰区分「进程运行状态」与「插件业务开关」。

## 2. 官方插件（经官方插件商店签名分发、按需安装）

| 插件 | 核心功能 | 关键安全护栏 |
| --- | --- | --- |
| **RankSubscribe**（榜单自动订阅） | 支持豆瓣、TMDB、Bangumi 等多源榜单按定时 Cron 自动筛选并建订 | 媒体库核验 **Fail-Closed**（媒体服不可用立即整轮熔断 0 误下单）、跳过部分已入库剧集、单轮新增上限、零下单 **核验试跑（Dry-Run）** |
| **SeedCleaner**（自动删种） | 按做种时长、分享率、标签、红种 Tracker 错误（含 qB 5.x API Key）与磁盘低水位自动清理下载器种子 | **整理入库安全锁**（强校验本地整理成功实证，未确认成品绝不误删）、Dry-Run 预览 |
| **EmbyUserManager**（Emby 用户管理） | 统一管理 Emby 成员账号、过期自动禁用、媒体库权限控制与普通用户求片审批 | 审批并发锁、同步拦截普通用户求片、超管自动豁免 |
| **DoubanRankPlus**（豆瓣榜单Plus） | 支持豆瓣 8 大热门榜与自定义 RSS 路径/类型分流、评分年份过滤、Emby/本地媒体库缺季查重与旧版跨库一键迁移 | 豆瓣限流自动降级、`save_path` 白名单护栏、RSS 抓取协议/重定向护栏（代理模式全量 SSRF 校验）与 Dry-Run 试跑 |
| **WeChatForward**（微信消息转发） | 监听宿主系统通知事件，支持多企业微信应用正则分流转发、长文本分段与订阅额外消息增强 | `notify:read` 权限门禁、宿主保留事件防伪造、防环保护、禁重定向建连期 SSRF 校验与单应用 Token 串行刷新 |
| **SmartRename**（智能重命名） | 通过 `transfer.rename` 同步链式拦截整理与预览重命名，支持二级分类/TMDB ID 分组模板、12 字段分隔符、`customization` 连接符与 PCRE 前后瞻正则词替换 | 800ms Hook 超时熔断降级、50ms ReDoS 正则超时保护、受限 Pongo2 模板沙盒与实时沙盒试跑 |

如需开发第三方插件，请参阅仓库内完整规范 [`docs/plugin-sdk/PLUGIN_SDK_SPEC.md`](../plugin-sdk/PLUGIN_SDK_SPEC.md) 及脚手架 `docs/plugin-sdk/templates/hyrule-starter/`。

## 3. MCP 服务端接入（`/api/v1/mcp`）

MoviePilot-Neo-Go 内置标准 Streamable HTTP MCP 服务端，可供支持 MCP 的 AI 客户端直接查询媒体库、搜索资源、管理订阅与推送下载：

1. 进入 **个人资料（Profile）→ MCP 个人密钥**，创建一枚以 `mpm_` 开头的个人密钥并按需勾选权限（`read` / `subscribe` / `download` / `admin`）。
2. 在你的 MCP 客户端中配置端点：
   - **URL**：`http://<host>:<port>/api/v1/mcp`
   - **Header**：`Authorization: Bearer mpm_<your_key>`（亦兼容 `X-API-KEY`）
3. 所有 MCP 调用均遵循与 Web 用户一致的归属隔离与权限边界（例如普通用户密钥不可操作他人订阅）。
4. **工具命名规范与平滑兼容**：
   - `tools/list` 对外暴露的全部内建工具名与插件动态工具名均采用下划线规范（满足 `^[a-zA-Z0-9_-]{1,64}$`，如 `media_search`、`subscribe_list`、`torrent_search`、`download_add`）。
   - 历史 22 个旧版点号工具名（如 `media.search`、`download.add`）在 `tools/call` 与 REST `/tools/call`、`/tools/{name}` 中保持透明别名兼容并执行同一套权限校验。
