# 上游同步合并冲突

- 上游仓库：https://github.com/4Nest/moviepilot-neo-go
- 上游提交：https://github.com/4Nest/moviepilot-neo-go/commit/caebe671e87a79c2ab3d0b96a31a6350330365bf
- 运行记录：https://github.com/hanxuts/moviepilot-neo-go/actions/runs/51228726062

需人工或 AI 按 fork 约束解决后手动合入；解决并删除 `sync/upstream-conflict-caebe67` 分支后，工作流会恢复自动同步。

## 冲突文件
```
.github/workflows/check-telegram.yml
internal/api/routes_transfer_download.go
internal/chain/search.go
internal/cloud115/client.go
internal/cloud115/http_transport.go
internal/cloud115/multi_playback_test.go
internal/cloud115/types.go
internal/cloud115/upload.go
internal/domain/ports.go
internal/indexer/search_engine.go
internal/indexer/siteauth_reverify_test.go
pkg/pluginsdk/manifest.go
scripts/telegram_release.py
scripts/test_telegram_release.py
web/src/app/AppShell.tsx
web/src/features/files/FilesPage.tsx
web/src/features/history/HistoryPage.tsx
```
