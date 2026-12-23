# 上游同步合并冲突

- 上游仓库：https://github.com/4Nest/moviepilot-neo-go
- 上游提交：https://github.com/4Nest/moviepilot-neo-go/commit/c3967f6283beb2febc16ab312da94365c18635a7
- 运行记录：https://github.com/hanxuts/moviepilot-neo-go/actions/runs/51294710336

需人工或 AI 按 fork 约束解决后手动合入；解决并删除 `sync/upstream-conflict-c3967f6` 分支后，工作流会恢复自动同步。

## 冲突文件
```
.github/workflows/check-telegram.yml
Makefile
cmd/mp-neo/app.go
cmd/mp-neo/neowarp_ctrl.go
cmd/mp-neo/strm_wiring.go
cmd/mp-neo/transfer_wiring.go
internal/api/adapters.go
internal/api/routes_strm_manage.go
internal/api/routes_transfer_download.go
internal/api/telegram_bot.go
internal/chain/search.go
internal/cloud115/client.go
internal/cloud115/cookie_list.go
internal/cloud115/http_transport.go
internal/cloud115/multi_playback.go
internal/cloud115/multi_playback_test.go
internal/cloud115/tree_sync.go
internal/cloud115/types.go
internal/cloud115/upload.go
internal/cloud139/client.go
internal/db/repo_strm.go
internal/domain/ports.go
internal/indexer/search_engine.go
internal/indexer/siteauth_reverify_test.go
internal/mediaproxy/cache.go
internal/mediaproxy/config.go
internal/mediaproxy/controller.go
internal/mediaproxy/multi_playback_test.go
internal/mediaproxy/playback.go
internal/mediaproxy/proxy.go
internal/mediaproxy/stream.go
internal/metainfo/groups.go
internal/metainfo/overlay.go
internal/strm/audit.go
internal/strm/mediainfo.go
internal/strm/mediainfo_enrich_test.go
internal/strm/redirect.go
internal/strm/writer.go
pkg/pluginsdk/manifest.go
scripts/telegram_release.py
scripts/test_telegram_release.py
web/src/app/AppShell.tsx
web/src/features/files/FilesPage.tsx
web/src/features/history/HistoryPage.tsx
```
