<div align="center">
  <br />
  <img src="web/public/icons/logo.png" width="92" height="92" alt="MoviePilot-Neo-Go" />
  <h1>MoviePilot-Neo-Go</h1>
  <p>安静、轻量的单静态 Go + React 19 自托管影音自动化与多云 302 工作台</p>
  <p>
    <a href="https://github.com/hanxuts/moviepilot-neo-go/releases"><img src="https://img.shields.io/github/v/release/hanxuts/moviepilot-neo-go?style=flat-square&color=6C5AE0" alt="Release" /></a>
    <a href="https://github.com/hanxuts/moviepilot-neo-go/pkgs/container/moviepilot-neo-go"><img src="https://img.shields.io/badge/GHCR-amd64%20%7C%20arm64-2B3137?style=flat-square" alt="GHCR" /></a>
    <img src="https://img.shields.io/badge/License-GPL--3.0-2B3137?style=flat-square" alt="GPL-3.0" />
  </p>
</div>

<br />

**MoviePilot-Neo-Go** 将自托管影音库的整条链路——**找片发现、7 天播出日历、订阅与洗版、下载整理、多云 STRM 入库、302 直链播放与日志排障**——收口进一个零 Python 依赖的单静态二进制与统一 Web / PWA 工作台中。单容器秒级启动，桌面端高密度运维与手机端随时追更兼得。

版本发布与更新记录：[GitHub Releases](https://github.com/hanxuts/moviepilot-neo-go/releases)。

## 核心能力

- **一体化单二进制工作台**：Go 1.27（`CGO_ENABLED=0`）内嵌 React 19 + Tailwind v4 前端，提供 `linux/amd64` / `linux/arm64` 镜像；原生支持 SQLite（WAL）与 PostgreSQL 17，配备可自由拖拽/显隐的 12 列 Bento 仪表板与移动端 PWA。
- **可解释的识别、订阅与洗版**：自研 NeoLex 词法解析与四源元数据聚合（TMDB / 豆瓣 / Bangumi / AniList）；支持 `category.yaml` 二级分类、多版本订阅隔离、媒体库查重防重、洗版自动替旧，以及每轮可追溯的**决策记录**。
- **多云原生存取（115 & 移动云盘）**：原生打通 **115 网盘**（OpenAPI + Cookie 双通道、CloudGuard 阶梯冷却、`/TempStream` 多端并发播放、LifeEvent 增量同步）与 **中国移动云盘（`u139`）**（新旧个人云、SHA256 秒传、15 天令牌自动续期、回收站安全删）。
- **清爽 STRM 与 Neo-Warp 302 秒播**：生成零冗余参数的清爽 `.strm` 尾段路径（HMAC-SHA256 验签），本地伴生字幕无损跟随，入库 5ms MediaInfo 预探测，内置 Emby / Jellyfin 302 反代与两级预热，联动 Emby / Jellyfin / Plex 局部刷新与同步删片。
- **工作流、插件隔离与 MCP**：内置拖拽式可视化工作流、独立子进程 + Unix Socket 权限隔离插件生态（官方插件商店提供 `RankSubscribe`、`SeedCleaner`、`EmbyUserManager`、`DoubanRankPlus`、`WeChatForward`、`SmartRename` 六款签名认证 Go 插件按需安装与升级），提供个人密钥细粒度授权的 `/api/v1/mcp` 接入，以及 Passkey / TOTP、多作用域实时日志与全站一键隐私模糊。

## 快速开始

镜像由本仓构建工作流发布到 GitHub Container Registry（GHCR）：

- GHCR：`ghcr.io/hanxuts/moviepilot-neo-go:latest`（`linux/amd64` / `linux/arm64`）

```bash
mkdir -p moviepilot-neo-go && cd moviepilot-neo-go
curl -fsSLO https://raw.githubusercontent.com/hanxuts/moviepilot-neo-go/main/docker-compose.yml
# 按需修改 docker-compose.yml 中的目录挂载、SECRET_KEY 与 API_TOKEN
docker compose up -d
```

启动后访问 `http://<server-ip>:3000`，默认超管为 `admin`；若未配置 `SUPERUSER_PASSWORD`，首次启动会自动生成随机强密码并写入 `/config/.initial_admin_password`。

## AI 迁移助手

从既有 MoviePilot v2 或旧 Python 实例迁移时，21 张核心数据表（SQLite / PostgreSQL 17）与 `app.env` 均保持原生兼容，可随时无损回滚。将下方 Prompt 交给具备终端或文件读写能力的 AI 助手（Claude Code、Codex、Cursor 等），先核对盘点清单再自动执行切换：

<details>
<summary>展开复制 AI 迁移 Prompt</summary>

```markdown
你是一名严谨的自托管运维与容器迁移工程师。请帮我将现有的 MoviePilot（v2 或旧 Python 版）安全、无损迁移到单静态 Go 重写版 **MoviePilot-Neo-Go**（https://github.com/hanxuts/moviepilot-neo-go）。

## 一、安全与备份铁律
1. **先只读盘点，确认后再动手**：先收集现有容器配置（兼容 Docker Compose、Unraid/群晖模板或 `docker run`）、网络模式、挂载路径、数据库类型、环境变量、`/config/app.env` 键清单和端口，输出「迁移方案与字段变更对照表」，待我回复确认后再停止或重建容器。
2. **按数据库类型执行一致性备份**：
   - 先备份原 `docker-compose.yml`（或 `docker inspect <旧容器名>`）；
   - **SQLite**：必须**先停旧容器（`docker stop`）再完整备份 `/config`**（包含 `user.db`、`user.db-wal`、`user.db-shm`、`app.env`、`category.yaml`），杜绝在写入期间热拷贝导致 WAL 备份损坏；
   - **PostgreSQL**：先执行 `pg_dump -Fc` 全量逻辑导出，再停旧容器。
3. **零破坏与零泄密**：严禁改动下载目录与媒体库文件；输出中对所有密码、Cookie、`SECRET_KEY`、`RESOURCE_SECRET_KEY`、`API_TOKEN` 与云盘凭据脱敏。
4. **保留一键回滚**：旧容器仅 `stop` 并建议重命名为 `-legacy-backup`，不直接删除；同时给出精确回滚命令（停新容器 → 还原备份的 `/config` 或 `pg_restore` → 重启旧容器）。

## 二、MoviePilot-Neo-Go 字段与兼容性规范
1. **镜像与网络模式**：切换至 `ghcr.io/hanxuts/moviepilot-neo-go:latest`（`amd64`/`arm64`）。单二进制已内嵌前端，不再需要独立前端容器或内部 Nginx。**默认沿用原容器的网络模式与自定义 Docker network**（若旧环境通过 bridge 容器名互访 `postgres`、`qbittorrent`、`emby` 等，切勿擅自改为 `network_mode: host`）。
2. **端口收敛与外部调用排查**：容器入口按环境变量 `MP_NEO_PORT` > `NGINX_PORT` > `PORT`（默认 `3000`）监听，且不会使用 `app.env` 中的 `NGINX_PORT`/`PORT`。请同时核查容器环境变量与 `/config/app.env` 的 `NGINX_PORT`/`PORT`，统一收敛并在容器环境变量显式设置 `PORT=<原对外 Web 端口>`，移除旧 `PORT=3001`/`NGINX_PORT`；启用内置 Neo-Warp 302 时按需放行反代端口（默认 `8097`，若已自定义则按实际配置端口放行）。请同时提醒排查反向代理、Emby/Telegram Webhook、`.strm` `/redirect` 及本地 CookieCloud 客户端是否曾直连旧后端 `:3001`。
3. **核心引导字段（优先级：容器环境变量 > `/config/app.env` > 默认值）**：
   - `CONFIG_DIR=/config`、`TZ=Asia/Shanghai`、`PUID`、`PGID`、`UMASK`
   - `SECRET_KEY` / `RESOURCE_SECRET_KEY` / `API_TOKEN`：**务必同时核查容器环境变量与 `/config/app.env`**。若 `app.env` 中已有旧值则直接沿用，**严禁在容器环境变量中随意生成新随机串覆盖旧值**（否则重启后 JWT 与既有 `.strm` `/redirect` HMAC 签名将报 `403`，`/api/v1/webhook` 将因默认 Fail-Closed 返回 `401`）；仅当两者均缺失时才生成并固定 32+ 字节随机串。
   - `SUPERUSER`（存量库原有密码自动继承，**切勿配置或重置 `SUPERUSER_PASSWORD`**）；数据库保留 `DB_TYPE=sqlite`（`DB_WAL_ENABLE=true`）或 `DB_TYPE=postgresql` + `DB_POSTGRESQL_{HOST,PORT,DATABASE,USERNAME,PASSWORD,SSLMODE}`（21 张存量核心表原样兼容，无需迁表）。
   - 推荐新增：`GOMEMLIMIT=384MiB`；跨域名反代时可通过容器环境变量 `CORS_ALLOW_ORIGINS` 提供兜底白名单（系统配置显式覆盖后以数据库运行期值为准）。
4. **旧业务环境变量交叉核对（防静默丢失）**：
   - 原 `/config/app.env` 无需手动改写，首启会自动只读吸收有效业务配置进数据库 `systemconfig`（不修改原文件）并忽略废弃项；
   - **重要**：自动吸收仅读取 `/config/app.env`，**不吸收旧容器 `environment:` 中的非引导业务变量**（如 `PROXY_HOST`、`TMDB_API_KEY`、`COOKIECLOUD_*`、`MOVIE_RENAME_FORMAT`、`TV_RENAME_FORMAT`、`RECOGNIZE_SOURCE` 等）。盘点时请将其与 `/config/app.env` 及数据库比对，列出仅写在旧容器 `environment:` 中的有效业务项，提示我在切换后于 Web 端核对补齐。
5. **清理已废弃的旧 Python 字段**：
   - 运行与缓存：`LD_PRELOAD`、`PYTHONPATH`、`BIG_MEMORY`、`BIG_MEMORY_MODE`、`CACHE_BACKEND_*`、`CACHE_REDIS_*`
   - 更新与插件：`MOVIEPILOT_AUTO_UPDATE`、`AUTO_UPDATE_RESOURCE`、`PIP_PROXY`、`CUSTOM_PIP_INDICES`、`PLUGIN_MARKET`、`PLUGIN_MIRROR`、`PLUGIN_AUTO_RELOAD`、`PACKAGE_CACHE_ROOT`、`PLUGIN_STATISTIC_SHARE`、`SUBSCRIBE_STATISTIC_SHARE`
   - 历史扩展与桥接：`RUST_ACCEL*`、`DOH_*`、`CLOAKBROWSER_*`、`EXTERNAL_MUVYO_*`、`MUVYO_BRIDGE_*`、`CIRVEL_*`、`MP_SERVER_HOST`、`MOVIEPILOT_URL`、`MOVIEPILOT_API_KEY`、`PLEX_PROXY_*`、`PLEX_302_ENABLE`、`AI_AGENT_*`、`AI_RECOMMEND_*`、`LLM_*`
   - 其他已移除项：`ANIME_GENREIDS`、`AUTO_DOWNLOAD_USER`、`DOWNLOAD_SUBTITLE`、`MEDIA_RECOGNIZE_SHARE`、`SCRAP_FOLLOW_TMDB`、`LOG_BACKUP_COUNT`、`SITEDATA_REFRESH_INTERVAL`、`SITE_CIRCUIT_BREAKER_COOLDOWN`、`SITE_SENTINEL_ALERT`
6. **挂载与插件**：保留 `/config`、下载与媒体库挂载（保持容器内路径与下载器/媒体服一致），移除旧版 Python 源码绑定；旧 `.py` 插件不再运行（保留不影响启动），官方插件已解耦至签名认证的官方插件商店按需安装与升级（主镜像不再硬塞内置插件），现已提供 **6 款**官方 Go 插件：`RankSubscribe`、`SeedCleaner`、`EmbyUserManager`、`DoubanRankPlus`、`WeChatForward`、`SmartRename`。请列出我原有的 Python 插件并说明替代情况（注：同库原地迁移会自动继承存量库中的 `plugin.<ID>` 配置与 `plugindata` 历史；仅当需从另一台独立旧 MP 实例跨库拉取 `DoubanRankPlus` 配置/历史时，才需使用其面板的 HTTP 一键迁移接口，届时请保持旧实例可被 HTTP 访问）。

## 三、执行与验收
1. **阶段 1（盘点）**：检查我当前的 MoviePilot 容器与配置，输出脱敏摘要、字段变更对照表（含旧容器未进 `app.env` 的业务变量与潜在 `:3001` 外部依赖）、新版编排（Compose 或 Unraid/群晖/`docker run` 变更项）与备份/回滚命令，等待我确认。
2. **阶段 2（切换）**：PostgreSQL 先 `pg_dump -Fc` 再停旧容器；SQLite 先 `docker stop` 旧容器再完整备份 `/config`（含 `-wal`/`-shm`）→ 启动 `MoviePilot-Neo-Go`。
3. **阶段 3（验收）**：校验健康检查返回 `ok`（镜像仅预装 `wget` 无 `curl`，可在容器内执行 `wget -qO- http://127.0.0.1:<PORT>/healthz` 或从宿主机验证）；检查日志无 `ERROR`/`panic` 并确认 `app.env` 只读吸收完成；并列出 Web 端复核项（站点/Cookie、下载器、媒体服、115/移动云盘授权、Webhook `API_TOKEN`、内置本地 CookieCloud `/cookiecloud`、按需在「插件商店」安装官方 Go 插件，以及若存量 `.strm` 报 `403` 或端口变更时于「云盘与 STRM → 参数设置」执行保 `mtime` 的「转换存量 STRM」）。

请先从**阶段 1**开始，询问或检测我的当前 MoviePilot 部署方式、路径与容器名进行只读盘点。
```

</details>

## 文档与开发

- **使用手册**：[文档总览](docs/wiki/Home.md) · [部署与数据库](docs/wiki/01-Quick-Start.md) · [115 & 移动云盘](docs/wiki/02-Cloud-Storage-115-and-139.md) · [STRM 与 302 反代](docs/wiki/03-STRM-and-Neo-Warp-302.md) · [订阅与整理](docs/wiki/04-Subscribe-and-Transfer.md) · [插件与 MCP](docs/wiki/05-Plugins-and-MCP.md) · [安全与排障](docs/wiki/06-Security-and-Operations.md)
- **扩展开发**：[插件开发者规范](docs/plugin-sdk/PLUGIN_SDK_SPEC.md) · [设计系统 `DESIGN.md`](DESIGN.md)

<details>
<summary>本地从源码构建与验证命令（Go 1.27+ / Node 22+ / pnpm 10+）</summary>

```bash
cd web && pnpm install --frozen-lockfile && pnpm build
for p in embyusermanager seedcleaner ranksubscribe doubanrankplus wechatforward smartrename; do (cd ../plugins/$p/ui && npm run build) || exit 1; done
cd .. && make build-all
CGO_ENABLED=0 go vet ./... && make test-race
CGO_ENABLED=0 go run ./cmd/mp-corpus bench --fail-on-gate
```

</details>

---

<div align="center">
  <sub>基于 <a href="https://www.gnu.org/licenses/gpl-3.0.html">GPL-3.0</a> 免费开源 · 仅限个人合法自托管学习与整理使用，请遵守当地法律法规与平台条款</sub>
</div>
