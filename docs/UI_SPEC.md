# MoviePilot Neo 全站与插件 UI 统一规范

> 本文档是 MoviePilot Neo 主站前端（`web/src/`）与官方/社区插件面板（`moviepilot-neo-go-plugins`）的**唯一工程落地规范**，与根目录 [`DESIGN.md`](../DESIGN.md) 设计令牌互为真源。所有页面、弹窗、抽屉与插件 UI 必须严格遵守本规范。

---

## 1. 设计原则（The Quiet Workbench）

1. **哑光实色四阶层次**：暗色默认使用四阶炭黑（`Sidebar` → `Canvas` → `Surface` → `Elevated`），亮色素纸主题严格语义映射。静态卡片在暗色模式下**零投影、零外发光、零镜面高光**。
2. **反卡片套娃**：顶层区块使用 `Surface`（L2，1px `--border-hairline`），内部子分区一律使用无边框凹槽 `Well` / `SettingRow` / 瓦片（L3），严禁在 `Surface` 内嵌套带边框阴影的次级卡片。
3. **单一强调色克制法则**：强调色仅用于主操作按钮、激活导航/开关、选中态和焦点环；小号彩色文字与图标必须使用提亮后的 `--accent-text`，严禁把实底按钮专用色 `--accent-primary` 直接当正文色，**严禁使用已废弃变量 `--accent` / `--accent-subtle` 或任何硬编码十六进制色值**。
4. **首屏低决策负载**：每个页面/插件面板的首屏工具栏恒定 **≤ 4 个主决策点**，低频运维操作收归「更多」菜单或折叠区。

---

## 2. 颜色与语义令牌（严格消费 CSS 变量）

| 语义层级 | CSS 变量 | 适用场景 | 禁止用法 |
| --- | --- | --- | --- |
| L0 侧栏 | `--bg-sidebar` | 侧边栏、画布缩略图 | 禁作卡片底 |
| L1 画布 | `--bg-canvas` | 页面主背景 | — |
| L2 容器 | `--bg-surface` | `Surface`、`DataTable`、弹窗主体 | 禁内嵌套娃 |
| L3 浮层 | `--bg-elevated` | 下拉菜单、Popover、Tooltip | — |
| 内嵌凹槽 | `--surface-recessed` | `Well`、`SettingRow`、表头底 | 禁加实线硬框 |
| 交互瓦片 | `--tile-bg` / `--tile-hover-bg` | 次级按钮、`ChoiceChip`、行悬停 | — |
| 输入槽 | `--field-bg` / `--field-hover-bg` | `Input`、`Select`、`Textarea` | — |
| 三级文字 | `--fg-primary` / `--fg-secondary` / `--fg-muted` | 主正文 / 次要信息 / 辅助说明 | 禁硬编码灰阶 |
| 强调体系 | `--accent-primary` / `--accent-text` / `--accent-soft` | 主按钮实底 / 紫字图标 / 柔底徽章 | 禁 `--accent`、`--accent-subtle` |
| 状态四色 | `--status-{info,ok,warn,err}` + `-soft` | 状态点、`Badge`、`InlineNote`、`MetricTile` | 禁硬编码绿/红/黄 |
| 发丝边框 | `--border-subtle` / `--border-hairline` / `--border-strong` | 行分隔 / 卡片轮廓 / Outline 按钮 | 禁 `border-white/*` 散写 |

---

## 3. 排版阶梯（Typography Scale）

全局字体栈：中文无衬线走 `--font-sans`，代码/路径/正则/日志走 `--font-mono`（已在 `ui-monospace` 前挂载现代黑体，防 Windows 宋体回退）。

| 层级 | 字号 / 行高 | 字重 / 字距 | 标准类名 / 组件 | 使用场景 |
| --- | --- | --- | --- | --- |
| Hero 展示标题 | `24px` / `32px` | `700` / `-0.02em` | `.mp-type-hero` | 仅影视/人物详情页 Hero 主标题 |
| 页面主标题（H1） | `20px` / `28px` | `600` / `-0.02em` | `PageHeader`（`text-[20px] font-semibold tracking-[-0.02em] leading-7`） | 仅主站顶层页面（插件页由宿主渲染，插件内部**禁止**再写 `<h1>`） |
| 弹窗/抽屉标题 | `16px` / `24px` | `600` / `-0.01em` | `DialogTitle` / `text-base` | `Dialog`、`Drawer` 标题 |
| 分区标题（H2） | `14px` / `20px` | `600` / `-0.01em` | `SectionHeader` / `text-sm` | 卡片内部分组头、插件区块头、卡片主标题 |
| 正文与控件 | `13px` / `20px` | `400`（激活/按钮 `500`） | `text-[13px]` / `.mp-text-body` | 列表主文本、输入值、按钮文案 |
| 表单标签与说明 | `12px` / `18px` | `Label` `500`，说明 `400` | `Label`、`text-xs` | 字段标签、副标题、空态描述、错误提示 |
| 功能微标与表头 | `11px` / `16px` | `500` | `.mp-text-ui`、`Badge`、`DataTable` 表头 | 胶囊标签、状态微标、表头、时间戳 |
| 指标数值 | `20px` / `28px` | `600` + `tabular-nums` | `MetricTile` | KPI 概览大数（必须 `tabular-nums`） |
| 等宽代码/日志 | `12px` / `20px` | `400` + `font-mono` | `CodeBlock`、`font-mono text-xs` | Cron、正则、Webhook URL、路径、ID |

**硬红线**：
- 严禁出现 `< 11px` 微字（禁止 `text-[8px]`、`text-[9px]`、`text-[10px]`、`text-[10.5px]`）；正文与说明不得低于 `12px`（`text-xs`）。
- 所有数字指标、进度、时间、计数、ID 列必须携带 `tabular-nums`。

---

## 4. 间距标尺（4px 严格节奏）

全站与插件仅使用 **4px 基准栅格**，禁止随意混写 `p-1 / p-2.5 / p-3.5 / space-y-0.5 / space-y-2.5 / space-y-3.5 / space-y-5`：

| 场景 | 唯一标准类名 | 实际像素 |
| --- | --- | --- |
| 页面级 / 插件根容器垂直间距 | `space-y-4` | `16px` |
| `Surface` 内部区块垂直间距 | `space-y-4`（大块） / `space-y-3`（紧凑组） | `16px` / `12px` |
| `Well` 内部元素垂直间距 | `space-y-2`（常规） / `space-y-3`（表单块） | `8px` / `12px` |
| 卡片网格（KPI / 规则 / 表单双列） | `gap-3`（紧凑） / `gap-4`（标准表单） | `12px` / `16px` |
| 工具栏 / 按钮组 / 操作行水平间距 | `gap-2` | `8px` |
| 徽章组 / 芯片组 / 图标+文字间距 | `gap-1.5` | `6px` |
| L2 卡片内边距 | `<Surface padding="md">`（标准 `16px/20px`）、`<Surface padding="sm">`（紧凑 `16px`） | `16px`–`20px` |
| L3 凹槽内边距 | `<Well padding="sm">`（`12px`）、`<Well padding="md">`（`16px`） | `12px` / `16px` |

---

## 5. 圆角与阴影阶梯（Shapes & Elevation）

| 元素类型 | 标准圆角 | 标准类名 / 组件 |
| --- | --- | --- |
| `Badge`、`xs` / `icon-sm` 按钮 | `6px` | `rounded-md` |
| `Button`、`Input`、`Select`、`ChoiceChip`、导航项 | `8px` | `rounded-lg` |
| `InlineNote`、`.mp-tab-groove` 凹槽底座 | `9px` | `rounded-[9px]`（原语内置） |
| `Well`、`SettingRow`、`CodeBlock`、下拉菜单 | `10px` | `rounded-[10px]`（原语内置） |
| `Surface`、`DataTable`、主卡片 | `12px` | `rounded-xl`（原语内置） |
| `Dialog`、`Drawer` | `14px` / `16px` | 原语内置 |
| `Switch`、`StatusDot`、`ProgressBar` | `9999px` | `rounded-full` |

**硬红线**：
- 严禁使用裸 `rounded`（4px）或 `rounded-[5px]` 混搭圆角；
- 暗色静态元素严禁添加 `shadow-sm` / `shadow-md` / `shadow-lg` / `shadow-xs`（阴影仅由设计原语在悬停与浮层通过 `--card-hover-shadow` / `--menu-shadow` / `--overlay-shadow` 控制）。

---

## 6. 标准组件矩阵（主站 `@/design-system` 与插件 `sdk.ui` 完全同源）

| 能力域 | 唯一指定组件 | 严禁替代做法 |
| --- | --- | --- |
| 顶层卡片 | `Surface`（`padding="sm"\|"md"\|"lg"`） | 禁手写 `rounded-xl bg-[var(--bg-surface)] border` |
| 内嵌凹槽 | `Well`（`padding="sm"\|"md"`、`interactive`、`selected`） | 禁在 `Surface` 里套带边框小卡 |
| 分区头 | `SectionHeader`（`title` / `description` / `actions`） | 禁手写 `text-sm font-semibold` 标题 div |
| KPI 概览砖 | `MetricTile`（`label` / `value` / `hint` / `tone` / `icon`） | 禁各自拼不同字号/间距的统计卡片 |
| 开关/配置行 | `SettingRow`（`title` / `description` / `control`） | 禁混用 `mp-switch-card` 与散写 flex 行 |
| 多选/筛选芯片 | `ChoiceChip`（`selected` / `size`） | 禁手写 `<button className="border ...">` 芯片 |
| 动作按钮 | `Button`（6 变体：`primary/tonal/secondary/outline/ghost/danger`，7 尺寸） | 禁手写原生 `<button>` 充当动作按钮 |
| 表单输入 | `Input` / `SearchInput` / `NumberInput` / `Textarea` / `Select` / `Switch` / `Checkbox` / `Label` | 禁手写原生 `<input>` / `<select>` / `<textarea>` |
| 视图切换 | 主站一级页签用 `HeaderTab`；页面内与**所有插件主导航**统一用 `SegmentedControl` | 禁插件内混用 `Tabs` 与 `Button` 条充当主导航 |
| 数据表格 | `DataTable`（内置表头、排序、等宽与空态） | 禁手写样式各异的原生 `<table>` |
| 提示与状态 | `InlineNote`、`Badge`、`StatusDot`、`EmptyState`、`Skeleton`、`ProgressBar`、`CodeBlock` | 禁手写实线框 Alert 或 `animate-pulse` 散块 |
| 弹窗与危险确认 | `Dialog`、`ConfirmDialog`、`DangerConfirmDialog` | 禁 `window.confirm` / `window.alert` |
| 配置未保存守卫 | `UnsavedChangesBar`（吸底统一「保存配置」+「放弃修改」） | 禁同一页面出现多个互不联动的保存按钮 |

---

## 7. 插件面板标准骨架（Plugin Panel Standard Anatomy）

所有官方与社区插件面板运行在宿主 `PluginDetailPage` 下方（宿主已渲染单行页头、启停开关、日志入口与更多运维菜单），插件自身必须遵守以下 5 层标准骨架：

```tsx
<div className="space-y-4">
  {/* 1. 单行顶部工作条：左侧唯一 SegmentedControl 主导航 + 右侧 ≤2 个核心动作 */}
  <div className="flex flex-wrap items-center justify-between gap-2">
    <SegmentedControl value={tab} onValueChange={setTab} options={TAB_OPTIONS} />
    <div className="flex items-center gap-2">
      <Button size="sm" variant="secondary" onClick={refresh}>刷新</Button>
      <Button size="sm" variant="primary" onClick={runNow}>立即执行</Button>
    </div>
  </div>

  {/* 2. 可选异常提示条（仅在告警/前置缺依赖时出现，默认隐藏保持静默） */}
  {warning && <InlineNote tone="warn">{warning}</InlineNote>}

  {/* 3. KPI 概览条（仅在主视图展示，固定 2/4 列等高 MetricTile） */}
  <div className="grid grid-cols-2 lg:grid-cols-4 gap-3">
    <MetricTile label="启用规则" value={3} tone="accent" />
    <MetricTile label="今日成功" value={12} tone="ok" />
  </div>

  {/* 4. 主内容分区：Surface + SectionHeader + (Well / SettingRow / DataTable / EmptyState) */}
  <Surface padding="md" className="space-y-4">
    <SectionHeader title="基础策略" description="定时调度与通知策略" />
    <div className="space-y-2">
      <SettingRow title="启用定时任务" description="按 Cron 表达式自动执行" control={<Switch ... />} />
    </div>
  </Surface>

  {/* 5. 统一未保存吸底栏：任何配置改动均收归此处统一提交/放弃 */}
  <UnsavedChangesBar dirty={dirty} saving={saving} onSave={handleSave} onReset={handleReset} />
</div>
```

### 插件 CSS 共享铁律
- 官方插件 ESM 包共享主站 `web/dist/assets/*.css`，**禁止在插件内发明主站未收录的任意值 Tailwind 类**；
- 优先直接使用 `sdk.ui` 原语组件（其样式已由主站预编译保证 100% 生效）；
- 每次提交插件 UI 前必须运行插件仓 `python3 scripts/check_ui_spec.py` 验证：0 废弃变量、0 硬编码色值、0 `<11px` 微字、0 `shadow-*`、0 缺失 Tailwind 类。

---

## 8. 术语与交互统一清单

- 导航/文案统一：「仪表板」「搜索结果」「整理历史」「设定」「云盘与 STRM」「立即运行」「保存配置」。
- 表格与搜索列表支持 `/` 快捷键聚焦（主站通过 `useSearchShortcut`）。
- 破坏性操作（删种、删用户、删规则、清空历史）一律走 `DangerConfirmDialog` 二次确认。
- 即时生效的单开关/单动作给轻量 Toast 或原地 `✓ 已保存` 微反馈；表单类配置统一走 `UnsavedChangesBar`。
