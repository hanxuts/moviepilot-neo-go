# MoviePilot-Neo-Go 开发与协作规范

本规范适用于所有人类贡献者与 AI 辅助开发工具，目标是保持 `4Nest/moviepilot-neo-go` 代码结构清晰、五层架构不腐化、双人并行开发低冲突。

---

## 1. Git 分支与 PR 流程

### 1.1 分支策略（轻量 GitHub Flow + 多 Agent 协同）
- **`main` 是唯一受保护主干（SSOT）**，始终保持可构建、可测试、可部署状态（禁止删分支、禁止强推）。
- **协作者与自动化 PR 代理（如 Orca Bot）**：统一在独立特性分支开发并通过 PR 合入 `main`（CI 自动校验 `Web & Plugin UI Gates` 与 `Go & Corpus Quality Gates`）；推荐优先使用 **Squash and merge** 保持 `main` 历史线性干净，合并后自动删除远端分支。
- **Orca Bot / 并发 AI Agent 隔离铁律与 4-Bot 协同流水线**：
  1. **单总控防冲突分工**：
     - `neo-go-reviewer`（唯一 GitHub 事件总控）：Issue 准入审批 → 隔离修复提 PR → 静态审查/脱敏/供应链审计 → 并行派发门禁与 QA 复测 → 五项全绿自动合并并清分支；
     - `neo-go-gatekeeper`（只读代码门禁）：执行五层架构、`go vet`、`pkg/pluginsdk`、`-race`、语料门禁、前端构建与 `DESIGN.md` 校验；
     - `neo-go-qa-verifier`（只读 Issue 实盘复测官）：对照关联 Issue 全文与评论拆解验收清单，在隔离临时 worktree 中执行真实场景/API/边界/UI 双主题复测并输出 `PASS` / `PARTIAL` / `FAIL`（详见 `docs/qa/ISSUE_QA_VERIFICATION.md`）；若为 `FAIL` 则硬阻塞合并并打回自动返修；
     - `neo-go-bug-finder`（按需缺陷前置复现与根因定位）；
     - 除 `neo-go-reviewer` 外，其余 Bot 不单独绑定 GitHub 事件，彻底消除多 Bot 抢跑与重复评论冲突。
  2. **工作区隔离**：自动化修复与复测代理必须在独立 `git worktree` 或独立克隆目录中执行，**严禁在开发者主工作目录直接 `git checkout` 切分支**，防止污染未提交修改；
  3. **一 Issue 一 PR**：同一 Issue 调整思路或重做时，先关闭旧 PR 再开新 PR，禁止并存多个重复 PR；
  4. **用完即清**：PR 合并、关闭或复测完成后及时移除临时 worktree 并清理本地已合并分支，保持主仓分支表干净；
  5. **职责边界**：自动化代理只负责修 Issue / 提 PR / 跑测试 / 复测验收 / 按指令合并，**严禁擅自改版本号、打 `v*` Tag、建 Release、触发正式镜像构建或操作生产 Unraid 容器**。
- **仓库管理员本地主仓（含协同主 Agent）**：主目录常驻 `main`；每次改代码、跑测试、热推 Unraid 或推送前先 `git fetch origin --prune` 自动同步 `origin/main`（干净用 `--ff-only`，有本地改动用 `--rebase --autostash`），推送遇并发提交自动 `rebase` 后重推。

### 1.2 分支与提交命名
- **分支命名**：`<type>/<short-topic>`（全小写、短横线分隔），例如：
  - `feat/cloud139-batch-upload`
  - `fix/subscribe-episode-offset`
  - `refactor/indexer-rss-parser`
  - `plugin/wechatforward-retry`
  - `docs/dev-guidelines`
- **Commit 规范（Conventional Commits）**：`<type>(<scope>): <简明摘要>`
  - `type`：`feat` / `fix` / `perf` / `refactor` / `style` / `test` / `docs` / `chore` / `ci`
  - 示例：`fix(strm): reject non-container fake media files`、`feat(ui): add resizable desktop sidebar`

### 1.3 PR 粒度与防冲突铁律
- **一个小目标一个 PR**：功能、性能重构、新插件、前端样式调整尽量拆开，避免单 PR 跨上百文件混合变更。
- **开工前先同步主干**：
  ```bash
  git checkout main && git pull --rebase origin main
  git checkout -b feat/your-topic
  ```
- **不要夹带无关改动**：严禁在业务 PR 中顺手全仓格式化、大面积调整无关缩进或提交与本 PR 无关的临时文件。

---

## 2. 目录边界与严禁入库清单

### 2.1 仓库目录归属

| 目录 | 职责边界 |
| --- | --- |
| `cmd/mp-neo/`、`cmd/mp-corpus/`、`cmd/mp-plugin-pack/` | 二进制入口、装配、语料压测 CLI 与轻量独立插件打包工具，不堆积核心业务算法 |
| `internal/` | 后端核心代码，**严格遵守五层单向 DAG**（见第 3 节） |
| `pkg/pluginsdk/` | 对外公开的独立插件 Go SDK 子模块（含 `conformance` 一致性套件），**零依赖 `internal/*`** |
| `plugins/` | 兼容镜像目录（仅保留 `registry.json(.sig)`；官方插件源码与四架构分发已迁至独立仓 `4Nest/moviepilot-neo-go-plugins`） |
| `web/` | 主站 React 19 + Vite 6 + Tailwind v4 前端（遵循根目录 `DESIGN.md`） |
| `docs/` | 架构/接口/SDK/QA 复测规范（`docs/qa/ISSUE_QA_VERIFICATION.md`）与 Wiki（`docs/bugs/` 仅限本地排障记录，不纳入正式功能 PR） |
| `scripts/`、`testdata/` | 发布脚本与脱敏测试语料/夹具 |

### 2.2 严禁提交到 Git 的内容
- 任何真实凭据、Cookie、Token、API Key、域名白名单私有配置（`.env`、`app.env`、`*.db`、`*.key`、`cookies*.json` 等）。
- 编译产物与运行期缓存（`mp-neo`、`bin/`、`dist/`、`web/dist/`、`plugins/*/ui/dist/`、`node_modules/`、`tmp/`、`*.log`）。
- 个人调试脚本、临时截图、未清理的 `docs/bugs/` 过程草稿或第三方 IDE 私有配置（`.impeccable/`、`.vscode/`、`.idea/`）。

---

## 3. 后端五层架构红线（由 `internal/arch_test.go` 强制门禁）

任何新增或修改的 Go 包必须遵守以下依赖方向，违者 `TestArchitectureFiveLayerDAG` 直接失败：

```text
L4 接入装配层   api / mcp / cmd/*                    -> 可导入 L0 ~ L3
L3 业务编排层   chain / workflow / scheduler         -> 可导入 L0 ~ L2 及自身子包
L2 纯能力引擎层 auth / metainfo / filter / indexer /
               downloader / cloud115 / cloud139 /
               strm / mediaproxy / mediaserver /
               metadata / notify / pluginhost        -> 仅可导入 L0 / L1 及自身子包（严禁 L2 兄弟包互导）
L1 基础设施层   config / db / cache / eventbus /
               logging / keylock                     -> 仅可导入 L0
L0 领域契约层   domain / pkg/pluginsdk / web         -> 零基础设施依赖（严禁导入 sql / net/http / sqlite / pgx）
```

- 新增 `internal/<pkg>` 顶层包前，需先确认职责无法归入既有包，并同步登记在 `internal/arch_test.go` 的 `internalPackageLayer`。
- **禁止 `CGO` 依赖**：全仓必须保持 `CGO_ENABLED=0` 可静态编译（单测 `-race` 除外）。
- **路径与安全边界**：涉及文件读写/删除/STRM/插件路径/Webhook 必须走 `internal/domain/pathguard.go` 与对应安全校验；外部 URL 拉取须走 SSRF 校验。
- **兼容性**：SQLite 与 PostgreSQL 17 双库方言兼容，新增表/列需具备幂等迁移，严禁破坏存量用户数据。

---

## 4. 前端与 UI 开发规范

- **设计系统唯一真值**：所有页面、组件与交互样式必须遵循根目录 `DESIGN.md` 及 `web/src/design-system/` 原语与 CSS 变量，严禁随手硬编码裸色值或破坏亮/暗双主题对比度。
- **隐私模糊模式（`.mp-privacy` / `.mp-privacy-media`）**：新增展示个人身份、凭据、路径、站点域名、网盘容量、下载速率、媒体统计等敏感字段时，必须同步接入隐私脱敏类，且避免被父容器 `overflow: hidden` 硬切边缘。
- **依赖管理**：统一使用 `pnpm`（`pnpm-lock.yaml`），严禁混用 `npm install` 在 `web/` 下生成 `package-lock.json`；新增第三方依赖需在 PR 中说明理由与包体积影响。

---

## 5. 插件开发与独立发布规范

完整协议见 `docs/plugin-sdk/PLUGIN_SDK_SPEC.md`，参考模板见 `docs/plugin-sdk/templates/hyrule-starter/`。

- **隔离红线**：插件**严禁**导入 `internal/*`、直连宿主数据库或读取宿主 `app.env`/Cookie/密钥，所有受权能力必须经由 UDS `/host/v1/*` 能力桥按最小权限申请。
- **官方插件独立仓与零主程序发版**：
  - 全部官方插件源码、CI、多架构分发包与已签名 `registry.json(.sig)` 均托管在独立仓库 `4Nest/moviepilot-neo-go-plugins`，主程序 `v1.0.5+` 直接从独立插件仓在线拉取并原子热更新，**常规插件更新（修 Bug、调 UI、上新官方插件）不再需要主程序改代码或重新发版**；
  - 新增官方插件由官方源 Ed25519 验签自动授予 `trust_level=official`，**严禁再往主仓 `isBuiltinOfficialPlugin` 或前端 `OFFICIAL_BUILTIN_PLUGINS` 追加硬编码插件 ID**；
  - 插件前端样式鼓励自包含打包（输出 `ui/dist/style.css` 或运行期内联样式），宿主已同时在 Shadow DOM 与 `legacy_react` 模式自动探测加载，不再依赖主站 `tokens.css` 手工白名单；
  - 当插件需要依赖宿主新增的可选桥接能力时，优先通过 `InitRequest.HostFeatures` 或 `GET /host/v1/capabilities` 做运行时能力探测与优雅降级，避免为单个增强特性一刀切抬高 `min_core_version`；
  - 本地或独立仓 CI 打包统一使用轻量独立工具 `CGO_ENABLED=0 go build ./cmd/mp-plugin-pack`（零 `web/dist` 与数据库依赖），不再需要编译完整主程序 `mp-neo`。
- **关于主仓兼容快照**：主仓 `internal/pluginhost/builtin_official_registry.json(.sig)` 仅作为极少数完全离线冷启动兜底（线上运行态优先回退 `<CONFIG_DIR>/plugin_registry_cache/official.cache.json`），日常插件小版本发版**不需要**再回主仓提 PR 同步索引快照。

---

## 6. 提交前本地必跑验证清单

按改动范围运行对应检查，确保 CI 一次通过：

```bash
# 1. Go 架构守卫、静态检查与竞争测试
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test -v ./internal -run TestArchitecture
CGO_ENABLED=1 go test -race -p 4 -count=1 ./...

# 2. 若修改了 pkg/pluginsdk
(cd pkg/pluginsdk && CGO_ENABLED=0 go vet ./... && CGO_ENABLED=1 go test -race -count=1 ./...)

# 3. 若修改了识别/词法/RSS 解析（internal/metainfo / internal/indexer）
CGO_ENABLED=0 go run ./cmd/mp-corpus bench --fail-on-gate

# 4. 若修改了前端
cd web && pnpm typecheck && pnpm test && pnpm build
```

---

## 7. 发版 5 步闸门与 CI 边界（管理员专属）

- **禁止在业务 PR 中擅自修改版本号、打 `v*` 标签或调整发布流水线**：推送 `v*` Tag 会自动触发当前仓库的 GHCR 双架构镜像推送，不再发送 Telegram 公告。
- **版本号递增规范**：正式版默认每次仅递增 `0.0.1`（patch 位，如 `v1.0.3` → `v1.0.4`），除非管理员明确要求升级次版本或主版本。
- **正式发版 5 步标准流程（防漏合 Bot/协作者提交）**：
  1. **确认合并窗口**：核查 `gh pr list --state open`，等在途必要 PR 合完或明确排到下一版，发版窗口内暂停合入新 PR；
  2. **强对齐 `origin/main`**：执行 `git fetch origin --prune && git pull --ff-only origin main`，确保本地 `HEAD == origin/main`；
  3. **核心与插件独立发版**：官方插件在 `4Nest/moviepilot-neo-go-plugins` 独立构建发布，不阻塞主程序发版；仅当主程序大/中版本需要刷新离线兜底快照时，才按需同步一次 `builtin_official_registry.json(.sig)`；
  4. **合并态全量体检**：基于最终 `HEAD` 执行第 6 节全套验证（Go/SDK `-race` + NeoLex 语料门禁 + 前端构建）；
  5. **创建 Release 与 Tag**：更新 `Makefile` 默认 `VERSION` 推送 `main` → 创建 `v1.0.x` GitHub Release（同时生成 `v1.0.x` Tag）→ 盯防 `Build moviepilot-neo-go Image` 全绿并核验 `ghcr.io/<仓库所属账号>/moviepilot-neo-go` 的双架构镜像。
- `.github/workflows/ci.yml` 故意不开启 `on.push` 以节约编译资源，**不要重新加回 `push: branches: [main]`**。
- 修改 `Dockerfile` 或 `.github/workflows/*` 时，须单独说明并由管理员复核。
