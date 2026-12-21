# 存储与目录配置

## 1. 存储实例

MoviePilot-Neo-Go 支持本地存储以及 WebDAV、阿里云盘、OpenList、Alist、Rclone、SMB 等存储实例。进入 **设置 → 存储与目录** 可维护存储实例与容量监控，目录浏览器仅允许访问已配置的媒体库与下载根目录。

## 2. 目录规则

在 **设置 → 存储与目录** 配置多条目录规则：

- `download_path`：下载器映射后的本地源目录；
- `library_path`：整理后的本地媒体库目标目录；
- `media_type` / `media_category`：媒体类型与二级分类子目录；
- `monitor_type`：自动整理触发方式，支持 `downloader`（下载器监控）、`monitor`（目录监控定时扫描）、`manual`（仅手动整理）或空值（不整理）；
- `transfer_type`：整理模式（硬链接 / 软链接 / 复制 / 移动）。

### 目录监控说明

- 「目录监控（定时扫描）」由内置定时任务「目录监控整理」（`directory_monitor`）轮询执行，默认每 2 分钟扫描一次；
- 新文件需静置超过 30 秒稳定窗口后才会入库，防止整理写入中的文件；
- 当前不提供 inotify 实时监听模式，也没有 `monitor_mode` 配置项。

## 3. 路径安全

- 所有存储操作遵循 `internal/domain/pathguard.go`，拒绝空字节、相对路径、`..` 路径穿越与受保护目录；
- 自动保护 `ConfigDir`、SQLite 数据库、`.initial_admin_password`、系统目录及已配置媒体库/下载根目录；
- `API_TOKEN` 禁止操作本地存储删除、重命名与移动接口，相关操作必须使用管理员交互式登录会话。
