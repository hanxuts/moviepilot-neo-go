# 安全护栏与运维排障

## 1. 生产安全配置清单

| 检查项 | 默认行为与建议 |
| --- | --- |
| **`SECRET_KEY`** | 必须在环境变量固定为 32+ 字节随机值，防止重启后 JWT 与资源签名失效 |
| **`API_TOKEN` 与 Webhook** | `POST /api/v1/webhook` 为 **Fail-Closed**：未配置 `API_TOKEN` 或 token 不匹配直接返回 `401` 拒绝执行 |
| **本地存储路径保护** | 自动封禁 `ConfigDir`（如 `/config`）、`.initial_admin_password`、SQLite 文件及系统目录，严禁通过存储 API 删除或重命名受保护目录及其祖先目录 |
| **内置 OpenAPI 3.0.3 规范** | `GET /api/v1/openapi.json`（及别名 `GET /openapi.json`）实时输出与当前运行版本一致的 REST API 规范与 `x-auth-level` 鉴权边界，强制登录鉴权（支持用户/管理员 Bearer JWT 或 `X-API-KEY` / `?apikey=`，匿名访问返回 `401` JSON，严禁匿名暴露接口面） |
| **SSRF / XSS / CORS** | 图片代理、`/api/v1/system/nettest`、插件 `/host/v1/net/fetch`、Telegram 封面抓取均强制每跳重定向 SSRF 校验；图片代理与站点图标拒绝 `image/svg+xml` 并附加 `CSP: sandbox` + `nosniff`；CORS 默认仅放行同源（跨域请显式配置 `CORS_ALLOW_ORIGINS`） |
| **多因子登录与隐私模式** | 支持 Passkey（WebAuthn）与 TOTP 二步验证；顶栏一键开启隐私模糊（`mp-privacy`）隐藏片名、海报、路径、手机号、OTP 二维码与凭据 |

## 2. 日志系统与排障入口

日志按功能作用域独立落盘于 `/config/logs/`，并在 Web UI **日志中心** 与页面顶栏快捷日志弹窗实时流式展示（内置凭据/Token/Cookie/Bot Token 自动脱敏）：
- `all`：全局汇总日志
- `subscribe`：订阅搜索、多版本择优与洗版决策
- `transfer`：自动/手动整理与替旧清理
- `mediaserver`：Emby / Jellyfin / Plex 刷新与入库联动
- `workflow` / `plugin:<ID>`：工作流与各插件独立日志

## 3. PostgreSQL 17 日常运维

- **回收历史 `workflow` 表空间**（从早期版本升级且曾执行过数万次工作流的用户）：
  ```bash
  docker exec <pg-container> psql -U moviepilot -d moviepilot -c "VACUUM FULL workflow;"
  ```
- **定期逻辑备份**：
  ```bash
  docker exec <pg-container> pg_dump -U moviepilot -Fc moviepilot > moviepilot_$(date +%F).dump
  ```

## 4. 常见问题速查

1. **Emby 入库后未自动刷新？**
   - 检查 `mediaserver` 日志：若出现 `unmatched_paths` 告警，说明目录规则的目标路径落在了 Emby 媒体库根目录之外，调整 **设置 → 目录** 的目标路径与 Emby 媒体库根一致即可。
2. **存储 API 删除/重命名/移动返回 `403`？**
   - 检查是否使用了 `API_TOKEN`：出于安全限制，`API_TOKEN` 禁止操作本地存储删除、重命名与移动接口；请改用管理员交互式登录会话，并确认目标路径位于已配置媒体库/下载根目录内。
3. **整理后媒体服务器未刷新？**
   - 检查目录规则的 `library_path` 是否位于媒体服务器已配置的媒体库根目录内，并查看 `mediaserver` 日志确认刷新结果。
