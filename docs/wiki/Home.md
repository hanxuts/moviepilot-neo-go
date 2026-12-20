<div align="center">
  <img src="https://raw.githubusercontent.com/4Nest/moviepilot-neo-go/main/web/public/icons/logo.png" width="72" height="72" alt="MoviePilot-Neo-Go" />
  <h1>MoviePilot-Neo-Go Wiki</h1>
  <p>单静态 Go + React 19 媒体自动化与多云 302 播放引擎官方文档</p>
</div>

---

## 文档目录

| 章节 | 涵盖主题 |
| --- | --- |
| [快速部署与数据库配置](01-Quick-Start.md) | Docker Compose、Docker CLI、SQLite 与 PostgreSQL 17 选型、初始密码与版本升级 |
| [多云存储指南（115 &amp; 移动云盘）](02-Cloud-Storage-115-and-139.md) | 115 OpenAPI/Cookie 双通道、CloudGuard 防风控、`/TempStream` 多端并发播放、移动云盘 `u139` 新旧版配置与 15 天自动续期 |
| [STRM 与 Neo-Warp 302 播放](03-STRM-and-Neo-Warp-302.md) | 清爽 `/redirect` URL 与 HMAC 签名、防误删 `sync_clean`、5ms MediaInfo、Neo-Warp Emby/Jellyfin 302 反代与媒体服联动 |
| [订阅、分类与自动整理](04-Subscribe-and-Transfer.md) | `category.yaml` 二级分类、多版本订阅、洗版替旧、添加订阅后自动弹编辑开关、BDMV 原盘与伴生字幕 |
| [插件生态与 MCP 接入](05-Plugins-and-MCP.md) | `RankSubscribe`、`SeedCleaner`、`EmbyUserManager`、`DoubanRankPlus`、`WeChatForward`、`SmartRename` 六款官方插件说明、UDS 隔离安全模型与 `/api/v1/mcp` 接入 |
| [安全护栏与运维排障](06-Security-and-Operations.md) | Webhook Fail-Closed、SSRF/CORS/本地目录保护、日志作用域、PostgreSQL 维护与常见问题排查 |

## 仓库与容器镜像

- **开源仓库**：`https://github.com/hanxuts/moviepilot-neo-go`
- **GHCR 镜像**：`ghcr.io/hanxuts/moviepilot-neo-go:latest`
- **架构支持**：`linux/amd64`、`linux/arm64`
- **版本发布记录**：[GitHub Releases](https://github.com/hanxuts/moviepilot-neo-go/releases)
