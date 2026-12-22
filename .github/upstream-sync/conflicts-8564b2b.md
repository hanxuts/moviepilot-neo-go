# 上游同步合并冲突

- 上游仓库：https://github.com/4Nest/moviepilot-neo-go
- 上游提交：https://github.com/4Nest/moviepilot-neo-go/commit/8564b2b697e1fdccb5c045709825ccfcb56715b0
- 运行记录：https://github.com/hanxuts/moviepilot-neo-go/actions/runs/51017458124

需人工或 AI 按 fork 约束解决后手动合入；解决并删除 `sync/upstream-conflict-8564b2b` 分支后，工作流会恢复自动同步。

## 冲突文件
```
cmd/mp-neo/app.go
cmd/mp-neo/app_test.go
cmd/mp-neo/offline_wiring.go
cmd/mp-neo/strm_wiring.go
docs/plugin-sdk/PLUGIN_SDK_SPEC.md
internal/api/cloud115_config.go
internal/api/cloud115_config_test.go
internal/api/strm_config.go
internal/chain/subscribe.go
internal/db/issue182_safety_test.go
internal/db/migrate.go
internal/db/postgres_ci_integration_test.go
internal/db/repo_entities.go
internal/db/repo_strm.go
internal/filter/compiler.go
internal/filter/dv.go
internal/mediaserver/bug241_242_regression_test.go
internal/mediaserver/webhook.go
internal/metadata/tmdb.go
internal/metadata/types.go
internal/metainfo/fastscan.go
internal/metainfo/probe.go
internal/pluginhost/host_bridge.go
internal/strm/audit.go
internal/strm/generator.go
internal/strm/mediainfo.go
pkg/pluginsdk/hostclient.go
web/src/app/AppShell.tsx
web/src/features/cloud/CloudWorkbenchPage.test.tsx
web/src/features/cloud/CloudWorkbenchPage.tsx
web/src/features/settings/Cloud115QrPanel.tsx
web/src/features/settings/SettingModals.tsx
web/src/features/settings/SettingsPage.tsx
web/src/features/settings/settingsUi.test.tsx
```
