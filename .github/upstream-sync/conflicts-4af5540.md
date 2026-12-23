# 上游同步合并冲突

- 上游仓库：https://github.com/4Nest/moviepilot-neo-go
- 上游提交：https://github.com/4Nest/moviepilot-neo-go/commit/4af55403e16cad7048ebc178bb0d2fc455eb21b0
- 运行记录：https://github.com/hanxuts/moviepilot-neo-go/actions/runs/51444019971

需人工或 AI 按 fork 约束解决后手动合入；解决并删除 `sync/upstream-conflict-4af5540` 分支后，工作流会恢复自动同步。

## 冲突文件
```
README.md
cmd/mp-neo/app.go
cmd/mp-neo/strm_wiring.go
docs/wiki/Home.md
internal/api/adapters.go
internal/api/routes_cloud_warp_notify.go
internal/api/routes_strm_manage.go
internal/api/routes_system.go
internal/api/strm_config.go
internal/db/repo_strm.go
internal/indexer/search_engine.go
internal/metadata/aggregator.go
internal/strm/audit.go
internal/strm/mediainfo.go
internal/strm/writer.go
web/src/app/ShortcutModals.tsx
web/src/features/cloud/CloudWorkbenchPage.test.tsx
web/src/features/cloud/CloudWorkbenchPage.tsx
web/src/features/cloud/StrmManagementTab.test.tsx
web/src/features/cloud/StrmManagementTab.tsx
web/src/features/cloud/SyncDeleteTab.tsx
web/src/features/dashboard/DashboardPage.tsx
web/src/features/dashboard/DashboardWidgets.tsx
web/src/features/files/FilesPage.tsx
web/src/features/history/HistoryPage.tsx
web/src/features/history/TransferQueuePanel.tsx
web/src/features/settings/Cloud115QrPanel.tsx
web/src/features/settings/SettingCards.tsx
web/src/features/settings/SettingModals.tsx
web/src/features/settings/SettingsPage.tsx
web/src/features/settings/settingsCatalog.ts
web/src/features/settings/settingsUi.test.tsx
```
