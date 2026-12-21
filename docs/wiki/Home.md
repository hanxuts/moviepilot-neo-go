<div align="center">
  <img src="https://raw.githubusercontent.com/4Nest/moviepilot-neo-go/main/web/public/icons/logo.png" width="72" height="72" alt="MoviePilot-Neo-Go" />
  <h1>MoviePilot-Neo-Go Wiki</h1>
  <p>单静态 Go + React 19 媒体自动化与本地整理工作台官方文档</p>
</div>

---

## 文档目录

| 章节 | 涵盖主题 |
| --- | --- |
| [快速部署与数据库配置](01-Quick-Start.md) | Docker Compose、Docker CLI、SQLite 与 PostgreSQL 17 选型、初始密码与版本升级 |
| [存储与目录配置](02-Storage-and-Directories.md) | 本地 / WebDAV / 阿里云盘 / OpenList / Rclone / SMB 存储实例、目录规则与路径安全护栏 |
| [整理与媒体服务器联动](03-Transfer-and-Media-Server.md) | 本地整理模式、BDMV 原盘、伴生字幕同步、后台队列与 Emby / Jellyfin / Plex / 绿联媒体服务器刷新 |
| [订阅、分类与自动整理](04-Subscribe-and-Transfer.md) | `category.yaml` 二级分类、多版本订阅、洗版替旧、添加订阅后自动弹编辑开关、BDMV 原盘与伴生字幕 |
| [插件生态与 MCP 接入](05-Plugins-and-MCP.md) | `RankSubscribe`、`SeedCleaner`、`EmbyUserManager`、`DoubanRankPlus`、`WeChatForward`、`SmartRename` 六款官方插件说明、UDS 隔离安全模型与 `/api/v1/mcp` 接入 |
| [安全护栏与运维排障](06-Security-and-Operations.md) | Webhook Fail-Closed、SSRF/CORS/本地目录保护、日志作用域、PostgreSQL 维护与常见问题排查 |

## 仓库与容器镜像

- **开源仓库**：`https://github.com/hanxuts/moviepilot-neo-go`
- **GHCR 镜像**：`ghcr.io/hanxuts/moviepilot-neo-go:latest`
- **架构支持**：`linux/amd64`、`linux/arm64`
- **版本发布记录**：[GitHub Releases](https://github.com/hanxuts/moviepilot-neo-go/releases)
