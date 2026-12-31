# LoopForge Desktop 客户端设计方案（云端优先、API 驱动）

状态：设计提案（尚未实施）。日期：2026-12-28。基线：`86bcbcd7`（v0.4.6）。

## 1. 背景、核心定位与非目标

开发者使用 LoopForge 的核心场景是「派发任务给云端 Coding Agent → 异步跟进执行 → 审批放行或退回 → 在本地 IDE 继续审阅代码」。当前全量体验沉淀在浏览器中，带来几个高频痛点：

- 浏览器标签页易混、缺乏独立应用与原生窗口切换体验，终端与编辑快捷键（如 `Ctrl+W`、`Ctrl+N`、`Cmd+K`）容易被浏览器劫持。
- 异步交付依赖「运行完成/待审批」提醒，浏览器关页后收不到系统级通知；开着页面又容易被淹没。
- 账号会话容易过期反复重登，且多个自托管云端实例之间来回切 URL 繁琐。
- 云端生成的分支和未推送改动与本地 IDE（VS Code / Cursor / JetBrains）割裂，无法一步拉回本地审阅或修改。

同时，`local/` 中的 `LoopForge Local` 已被标记为计划下线：维护两套离线工作流引擎与资产成本过高。桌面端必须**坚持云端算力为主、绝不复刻第二套平台引擎**，严格遵守 `AGENTS.md` 的单一平台架构边界。

### 为何明确放弃「Web 套壳 / iframe 嵌入」

不采用 Electron/Tauri 直接加载远端 `web/index.html` 并嵌套 `iframe` 的方式，原因如下：

1. **多层 iframe 带来的体验与架构裂痕**：`web/index.html` 中主对话 `#chatNextFrame` 与编排助手 `#aiOrchestratorFrame` 均以 `<iframe>` 挂载 `chatbot/`，内部再嵌 `vscode-web`，存在焦点争夺、快捷键穿透困难与重绘卡顿。
2. **OAuth 与浏览器绑定 Cookie 脆弱**：如 `internal/httpapi/knowledge_oauth.go` 依赖 `loopforge_kb_oauth_nonce` Cookie 与 `/knowledge-oauth-done.html` 中的 `BroadcastChannel('agentflow-knowledge-oauth')`；代理或部分弹窗走系统浏览器直接断链；而在远端页面注入 Preload 桥接，又容易暴露 Native 能力给第三方 OAuth 页面。
3. **沙箱预览安全边界冲突**：`web/workbench.js` 中通过沙箱 `<iframe>` 渲染用户生成的 HTML/原型页面，若为穿透子 Frame 放开跨帧脚本能力会扩大攻击面。
4. **通知重复风险**：`web/app/approvals.js` 已自带定时查询与网页 `Notification` 提醒，套壳叠加原生通知会造成重复打扰。
5. **差异化不足**：若只是把网页装进独立窗口，与 Chrome/Edge PWA 相比仅多出约 100MB+ 包体和更高常驻内存，投入产出比偏低。

### 确定方向与核心定位

**确定方向：云端算力优先 + API 驱动的独立本地客户端（Local-Bundled Native Client，零 iframe）。**

- **前端本地打包**：客户端本地运行签名校验的 React UI（复用 `chatbot/` 核心组件），直接通过原生网络层调用云端 LoopForge Server 的 HTTP / SSE / WebSocket API。
- **云端承担重计算与真相源**：Docker 沙箱、LOOP 调度、Main Bot 运行时、历史会话、权限、成本统计全部留在云端服务端；笔记本合盖休眠不中断后台任务。
- **Web 端承接低频重型页面**：流程画布编辑、团队治理、定时编排、统计报表等留在 Web；桌面端通过外链直达。

### 非目标（Non-goals）

- 不在桌面端内嵌 MySQL/SQLite 平台后端或重写离线 LOOP 引擎。
- 不在桌面端内置重型管理后台（LOOP 图形画布、角色/规则/MCP 编辑、统计与 RSI 工作台、平台管理、Bot 通道配置、知识库 OAuth 绑定）。
- 不强制使用本机算力；本地 `agentflow-runner` 仅作为可选项且默认关闭。

## 2. 三层职责架构与全量模块拆解

```text
┌──────────────────────────────┐        ┌──────────────────────────────┐
│   LoopForge Desktop (本地)   │        │    LoopForge Web (浏览器)     │
│  聚焦：个人日常 80% 编码交付  │        │  聚焦：团队 20% 编排/治理/报表 │
│  • AI 工作台 (Main Bot)      │        │  • LOOP 可视化流程画布        │
│  • 待我审批 (Human Gate)     │        │  • 角色/技能/规则/MCP/沙箱配置 │
│  • 需求 & Run 实时跟进       │  外链  │  • 定时任务编排 & 共享市场    │
│  • 云端 Diff / 终端 / 产物   │───────►│  • 研发效能统计 / RSI 进化    │
│  • 本地 IDE / Worktree 联动  │  直达  │  • 团队权限 / Bot 通道 / OAuth│
│  • 托盘 / 通知 / ⌥Space 派单 │        │  • 平台管理 / 凭据 / 访问密钥  │
└──────────────┬───────────────┘        └──────────────┬───────────────┘
               │ HTTPS / SSE / WS (Bearer)             │ HTTPS / SSE / WS (Cookie)
               └───────────────────┬───────────────────┘
                                   ▼
               ┌───────────────────────────────────────┐
               │      LoopForge Server (云端/自托管)     │
               │  唯一真相源 & 统一算力底座              │
               │  • LOOP 状态机引擎 & 租约调度           │
               │  • Docker 沙箱 / 云端 Worker / 检出交付 │
               │  • Main Bot 运行时 & 历史会话存储       │
               │  • MySQL 持久化 / 权限校验 / 成本计量   │
               │  • IM 通知渠道 & Runner 调度平面       │
               └───────────────────────────────────────┘
```

### 全量模块功能拆解表

| 模块 / 能力 | 桌面端（Desktop） | Web 端 | 云端服务端（Server） | 拆解理由 |
|---|---|---|---|---|
| **Main Bot 对话工作台** | **核心主场**（复用 `chatbot/` React 19 组件，零 iframe） | 完整保留 | 会话持久化、模型调用、沙箱执行 | 开发者最高频入口，桌面端秒开、不断流、支持全局快捷键唤起 |
| **待我确认（Human Gate / 外部写入）** | **核心主场**（托盘角标 + 原生通知 + 一键批准/退回） | 完整保留 | 审批权限校验、状态推进、审计记录 | 云端异步交付的关键闭环，桌面端负责及时叫醒人并高效拍板 |
| **需求与运行跟进（Issues / Runs）** | **轻量高频版**（看我的需求、发起 LOOP、看节点进度/日志/产物） | 全量列表、批量筛选、历史回溯 | 状态机、Artifact 存储、PR/MR 同步 | 桌面端聚焦「发起 + 盯进度 + 验收」，避免超长表格与复杂表单 |
| **代码 Diff / 终端 / 编辑器** | **内置轻量 Diff + 终端 + 一键本地 VS Code/Cursor（Worktree/Patch）** | 内置 `vscode-web` | `/workspace/*` 文件/Diff/PTY WS | 桌面端放弃 `vscode-web` iframe，重编辑交给本机真 IDE |
| **全局交互与系统集成** | **桌面端专属**（`⌥Space` 极速派单、多 Server 切换、OS 通知、Deep Link、本地缓存） | 无 | 补薄接口（设备登录换票 + `/api/stream/inbox`） | 浏览器无法稳定提供操作系统级常驻与全局唤起体验 |
| **本机个人执行机器（Runner）** | **桌面端可选开关**（默认关闭；按需托盘托管 `cmd/agentflow-runner`） | 机器列表与配额管理 | `/api/runners/*` 调度与二进制分发 | 默认 100% 走云端算力；需复用本机 CLI 登录态时零终端一键接入 |
| **LOOP 流程图设计器** | **仅引用与触发**（选已发布模板发起运行；编辑跳 Web） | **专属主场** | 流程定义、修订历史、发布校验 | 拖拽连线画布偏低频且吃大屏，留在 Web 控制维护成本 |
| **角色 / 技能 / 规则 / MCP / 沙箱** | **只读消费**（对话 `@` 引用、选模型与执行机） | **专属主场** | Catalog 存储与版本管理 | 团队资产配置留在 Web，桌面端只消费不负责增删改 |
| **定时任务（AI Schedules）** | **结果接收端**（执行完成通知、直接打开产出的会话/运行） | **配置与共享市场主场** | Cron 调度与触发 | 编排 Cron 与发布市场低频，查看结果与审批高频 |
| **统计效能 / 业务领域报表 / RSI 进化** | 不内置（外链直达 Web） | **专属主场** | 聚合查询、成本核算、诊断进化 | 偏复盘与管理视角，无需挤占编码客户端 |
| **平台治理 / 团队权限 / OAuth / Bot 通道 / 访问密钥** | 不内置（登录走系统浏览器回调，管理跳 Web） | **专属主场** | 认证授权、成员管理、IM 机器人 | 避开知识库 OAuth 弹窗、企业配置等繁杂页面，保持客户端克制 |

### 桌面端信息架构与视觉对齐

- **一级导航仅保留 4 个高频入口**：
  1. **对话（Work）**：Main Bot 工作台 + 会话侧栏 + 右侧轻量 Diff / 变更 / 产物抽屉；
  2. **待我确认（Inbox）**：聚合所有 Human Gate 与对话外部写入确认，支持单条批准/退回与批量确认；
  3. **需求与运行（Runs）**：按项目过滤的进行中/待处理需求与 LOOP 运行，查看节点日志与产物；
  4. **快捷设置**：多 Servers 切换、主题、代理与自签证书、本地仓库映射、IDE 偏好、可选本机 Runner、跳转 Web 管理端外链。
- **设计规范对齐 `design.md`**：
  - 延续 `--hui-*` 语义令牌、浅色/深色/跟随系统三段主题（共享键 `agentflow.theme.v3`）、Harness UI 图标与动效语义（减少动态效果遵循 `prefers-reduced-motion`）。
  - 模型品牌图标、状态胶囊（`.hui-badge`）、操作权限文案沿用现有语义，不引入额外视觉规范分支。

## 3. 客户端技术选型（Tauri v2 vs Electron）

在转为「本地打包 UI + 原生层直连云端 API、零 iframe、零 `vscode-web` 嵌入」后，此前限制 Tauri v2 的 WebView 兼容与远端 Origin 隔离问题均已消失：

| 维度 | Tauri v2（**推荐**） | Electron（备选） |
|---|---|---|
| 安装包体 | ~10–15 MB | ~90–120 MB |
| 常驻内存 | ~50–80 MB | ~180–260 MB |
| 网络与代理/自签证书 | Rust `reqwest` 统一控制系统代理、自定义 CA、长连接 SSE 重连 | Node.js/Chromium 配置分散，打包体积大 |
| 跨平台原生能力 | 系统托盘、全局快捷键、Keychain、Deep Link、`Command::new` 原语齐全 | 生态成熟但依赖主/渲染进程多套抽象 |
| 安全边界 | 前端为本地签名资产，无远端网页注入 IPC 风险 | 需严格管理 `contextIsolation` 与远端分区 |
| 团队维护成本 | 需具备 Rust 维护能力（核心逻辑体量可控） | 纯 TypeScript，上手门槛更低 |

**选型结论**：首选 **Tauri v2（Rust 原生层 + React 19 本地打包前端）**。仅当团队明确不具备 Rust 维护能力时，才退化为 Electron，且仍须坚持「本地打包 UI + Transport 适配层 + 零 iframe」原则，不得回退到远端 URL 套壳。

## 4. 前端共享与 `chatbot/` 组件解耦方案

仓库中的 `chatbot/src/` 已沉淀完整的 React 19 编码工作台组件，具备极高复用价值：

- 对话与执行追踪：`App.jsx`、`ActivityTrace.jsx`、`SubagentSession.jsx`、`TurnNavigator.jsx`、`RichContent.jsx`、`MessageHistory.jsx`
- 变更与产物：`ChangesPanel.jsx`、`ArtifactPanel.jsx`、`SopRunPanel.jsx`、`NativeApprovalPanel.jsx`
- 选择器与基础控件：`ModelPicker.jsx`、`ExecutionMachinePicker.jsx`、`SandboxPicker.jsx`、`PermissionPicker.jsx`、`MentionPicker.jsx`、`HarnessSelect.jsx`、`HarnessIcon.jsx`
- 统一请求层：`chatbot/src/api.js`（目前已收口 `api()`、`write()`、`sessionPath` 等）

### 共享包与 `Transport` 抽象

抽取 `packages/workbench-ui/`（由 `chatbot/` 与 `desktop/` 共同依赖）：

```ts
export interface WorkbenchTransport {
  request<T>(path: string, init?: RequestInit): Promise<T>;
  openEventStream(path: string, handlers: {
    onMessage: (event: { event: string; data: string; id?: string }) => void;
    onOpen?: () => void;
    onError?: (err: Error) => void;
  }): () => void;
  openWebSocket?(path: string): WebSocketLike;
  openExternal?(url: string): void;
}
```

- **Web 形态（`WebTransport`）**：继续使用同源 `credentials: "same-origin"` fetch、原生 `EventSource` 以及 `window.parent.postMessage` 与宿主 `web/index.html` 通信，**对现有 Web 行为零破坏**。
- **Desktop 形态（`TauriTransport`）**：所有 HTTP/SSE/WS 经由 Rust 原生层发送，自动携带 `baseURL + Authorization: Bearer <desktopSessionToken>`，统一复用系统/自定义代理与企业自签证书信任；Web 形态独有的 `postMessage` 宿主桥接在桌面端直接替换为本地状态调用。
- **内置编辑器替换**：Web 端保留 `chatbot/src/WorkspaceIDE.jsx` 的 `vscode-web` iframe；桌面端彻底移除该 iframe 依赖，改为直接调用后端工作区 API（`/api/runs/:id/workspace/tree|file|diff|search|terminal/stream`）渲染轻量 Diff 与终端，并把「重编辑 / 本地调试」交给本机 IDE 桥接（见 6.1）。

## 5. 服务端最小增量设计（遵循 `AGENTS.md`）

服务端坚持最小侵入原则，严格遵守 `AGENTS.md`：

- 不向 `Store` 或 `Server` 新增领域方法；新增鉴权挂在 `authHandlers` / `tokenHandlers`，事件流挂在 `streamHandlers`。
- 代码不做数据迁移或 seed；新增持久化一律通过 `migrations/NNN_desktop_sessions.sql` 显式 SQL 管理。

### 5.1 桌面端登录与设备会话

当前浏览器登录依赖 `agentflow_user` HttpOnly Cookie（有效期 7 天，见 `internal/httpapi/auth.go` 中 `authSessionTTL`），且 `POST /api/auth/tokens` 签发的密钥会直接出现在用户的「访问密钥」中。为兼顾企业 SSO、可撤销设备会话与不污染用户手建密钥，设计如下：

1. **系统浏览器 PKCE / 一次性换票登录**（由 `authHandlers` 承载）：
   - 桌面端生成 `code_verifier` / `code_challenge` 与 `state`，打开系统浏览器访问 `GET /api/auth/desktop/start?...`；
   - 用户在浏览器内完成现有账号密码或企业网关 SSO 登录，确认授权后服务端签发一次性短时效 `authCode`（如 60 秒有效、绑定 `code_challenge`），并重定向至 `loopforge://auth/callback?code=...&state=...`；
   - 桌面端捕获回调后调用 `POST /api/auth/desktop/exchange`，校验 PKCE 与 `state` 并换取长期桌面设备令牌（存入系统钥匙串）。
2. **独立设备会话存储**：
   - 新增显式迁移 `migrations/NNN_desktop_sessions.sql`（归属 `TokensRepo`），按设备记录 `deviceId`、`hostname`、`platform`、`tokenHash`、`expiresAt`、`lastUsedAt`、`revokedAt`；
   - 与用户「访问密钥」界面隔离，支持在 Web「个人配置 → 登录设备」查看并单独吊销某台设备，避免卸载/重装产生孤儿密钥；
   - 请求认证复用 `deps.requestUser(r, true)` 链路：任何时刻账户被停用（`stored.Disabled()`）或设备会话被吊销，后续请求立即返回 401。
3. **兼容旧版服务端降级**：若目标 Server 尚未实现桌面端点（如 `v0.4.6`），客户端自动退回「账号密码直传换取会话」或手动粘贴访问令牌模式。

### 5.2 用户级聚合事件流（`GET /api/stream/inbox`）

沿用 `internal/httpapi/stream.go` 中 `streamHandlers` 已有的 SSE 与 `heartbeat` 机制，新增用户级 SSE 端点：

- **鉴权**：复用 `requestUser(r, true)`，支持桌面设备令牌，确保只推送当前用户可见/有权审批的事件。
- **事件类型（紧凑 JSON，不夹带大正文）**：
  - `approval.pending` / `approval.resolved`：Human Gate 新待处理或已处理（严格遵循 `web/app/flows.js` 的角色/指定确认人权限解析口径，避免误报不归自己的审批）；
  - `chat.native_approval`：Main Bot 对话中的外部写入确认；
  - `run.status_changed`：名下 LOOP 状态变更（完成/失败/等待确认）；
  - `chat.turn_finished`：Main Bot 异步轮次完成。
- **可靠性**：支持 `Last-Event-ID` 增量补发最近窗口事件；配合 15 秒心跳与客户端退避重连。
- **旧版 Server 兼容**：服务端未提供该端点时自动退回自适应轮询（活跃 10s / 空闲 30s / 窗口聚焦时由前端同步），且客户端抑制内置重复提醒。

### 5.3 跨版本能力协商与优雅降级

自托管部署中桌面端与 Server 版本可能长期不同步（甚至同时连接多个不同版本的实例）。依托现有 `GET /api/platform/release` 与 `GET /api/capabilities`（`internal/httpapi/server.go`）：

- 在 `/api/capabilities` 中显式声明桌面端依赖的能力位（如 `desktopAuth`、`inboxStream`、`workspaceDiff`、`runnerBindCode`）。
- 客户端建立连接时缓存能力矩阵，按能力位决定：
  - 是否启用浏览器 PKCE 换票还是退回密码/Token 登录；
  - 是否使用 `/api/stream/inbox` 还是退回轮询；
  - 是否展示「本地 IDE 应用未推送补丁」等依赖接口的按钮。
- 旧版 Server **不报错、不出现死按钮**，只做确定性降级。

## 6. 桌面原生关键能力设计

### 6.1 云端产出 ↔ 本地 IDE / Git 桥接

这是区别于浏览器的核心提效能力，必须同时覆盖「已推远端」与「尚未 Push 的云端沙箱改动」两种真实阶段：

- **本地仓库映射**：在设置中维护 `github:owner/repo`（或 Git 克隆地址）→ 本地目录映射；首次调用时弹出目录选择器并询问是否记住。
- **已推送分支 / PR**：
  - 在 Run 详情或对话交付卡片点击「在本地 IDE 打开」；
  - 默认采用**安全 Worktree 模式**（不干扰开发者当前未提交改动）：执行 `git fetch origin <branch>`，在 `~/.loopforge-desktop/worktrees/<repo>/<branch>` 创建独立 worktree 并用指定 IDE（VS Code / Cursor / JetBrains / Terminal）打开；提供一键清理临时 worktree；
  - 当目标目录工作区干净且用户显式选择「直接切换」时，才允许在当前目录 checkout 分支。
- **未推送的云端沙箱版本（对话中 / Human Gate 待审）**：
  - 从 `GET /api/runs/:id/workspace/diff` 拉取补丁；
  - 直接在临时本地 worktree 应用该补丁供本地 IDE 细看或继续修改（一审完可丢弃或建临时分支）；
  - 或在客户端内置轻量 Diff 阅读器中直接浏览（无需启动 `vscode-web`）。

### 6.2 系统托盘、OS 原生通知与防打扰

- 关闭主窗口默认最小化到系统托盘 / 菜单栏（可在设置改为退出），托盘图标与 Dock 角标展示当前「待我审批数」。
- 收到 `approval.pending` / `chat.native_approval` / `run.failed` / `chat.turn_finished` 时弹出 OS 原生通知，点击直接聚焦窗口并路由到对应 Run 节点或对话会话。
- **防打扰规则**：主窗口处于聚焦状态且在该任务页面时不弹系统通知；提供专注模式（全局静音）与单项目静音，单调处理完毕自动减去角标。

### 6.3 全局快捷键与极速派单浮窗（Quick Ask）

- 可配置全局快捷键（默认 `⌥Space` / `Alt+Space`）：关闭窗口或任意应用前台时呼出并聚焦主窗口。
- **极速派单浮窗（Mini Composer）**：输入需求描述，选择目标项目与默认模型/执行机，按 `⌘/Ctrl+Enter` 直接通过云端 API 创建新会话并发送首条消息，随后自动隐藏浮窗，让开发者继续留在当前 IDE 编码。

### 6.4 可选本机 `agentflow-runner` 托管（默认关闭）

- 默认 0 本机计算、0 守护进程。
- 用户在设置中主动开启「将本机作为可选执行机器」后：
  1. 调用已有 `POST /api/runners/bind-codes` 获取一次性绑定码；
  2. 从当前 Server 下载同版本二进制（`GET /runners/agentflow-runner`、`GET /runners/agentflow-gate-mcp`，见 `internal/httpapi/server.go`）到应用数据目录并校验；
  3. 作为受托管子进程运行（复用 `cmd/agentflow-runner/main.go` 的启动与更新逻辑），在桌面端提供启停开关、状态指示与日志查看，平台升级时跟随同版本热更新。

### 6.5 多环境 Profile、企业代理与自签 HTTPS 证书

- 支持保存多个 LoopForge Server（如团队云端、个人测试、内网实例），配置名、URL、代理、证书指纹与设备会话完全隔离。
- 显式提供「跟随系统代理 / 自定义 HTTP(S)、SOCKS 代理」。
- 遇到自签 HTTPS 证书时，展示证书主体与 SHA-256 指纹供用户显式确认并持久化信任（类似 SSH Host Trust），严禁提供粗暴的全局关闭 TLS 校验开关。

### 6.6 休眠唤醒与弱网恢复

- 监听系统电源休眠/唤醒与网络切换事件；唤醒后立即探测 `/api/health`，若连接失效则重连 `/api/stream/inbox` SSE、刷新待审批与当前会话快照，并重启活跃的终端 WebSocket，避免长驻桌面端出现「假死连接」。

## 7. 安全边界与合规

- **本地签名 UI 与 CSP**：所有渲染资源随安装包签名分发并启用严格 CSP，禁止加载任意远端可执行脚本。
- **凭据保护**：桌面设备令牌、自签证书指纹全部存入操作系统钥匙串（macOS Keychain / Windows Credential Manager / Linux Secret Service），不明文落地。
- **进程调用防注入**：所有 `git`、IDE CLI 启动命令与可选 Runner 均通过 `Command::new`（参数数组）调用，严禁 shell 字符串拼接；校验分支名（拒绝 `-` 开头与控制字符）及路径（拒绝 `..` 穿越）。
- **外链白名单**：跳转系统浏览器前仅放行 `http://` 与 `https://` 协议（拒绝 `file://`、`javascript:` 等危险 scheme）。
- **开源许可合规**：复用 `chatbot/` 中的 Grasp / Harness UI 素材与组件时，按 `design.md` 与 `AGENTS.md` 保留对应 MIT 许可与来源说明。

## 8. 仓库目录规划、构建与签名发布策略

```text
packages/workbench-ui/            # 从 chatbot/src 抽离的共享 React 组件与 Transport 抽象
desktop/                          # Tauri v2 独立客户端工程
├── src-tauri/
│   ├── src/
│   │   ├── main.rs               # 单实例锁、Deep Link 注册、生命周期
│   │   ├── profiles.rs           # 多 Server Profile 管理
│   │   ├── secrets.rs            # OS Keychain 封装
│   │   ├── transport.rs          # reqwest / SSE / WS + 代理 + 自签证书信任
│   │   ├── auth.rs               # 浏览器 PKCE 换票与降级登录
│   │   ├── inbox.rs              # /api/stream/inbox 订阅、轮询降级、去重
│   │   ├── tray.rs               # 托盘菜单、角标、全局快捷键、Quick Ask
│   │   ├── ide_bridge.rs         # 本地仓库映射、git worktree、未推补丁应用
│   │   ├── runner_manager.rs     # [可选] 本机 agentflow-runner 下载与托管
│   │   └── power_net.rs          # 休眠唤醒与网络切换重连
│   └── icons/                    # 复用 web/favicon.svg 体系生成各平台图标
└── src/
    ├── App.tsx                   # 对话 / 待审批 / 需求与运行 / 设置 四入口壳
    └── pages/
        ├── InboxPage.tsx         # 待我确认轻量列表与快捷批审
        ├── RunsPage.tsx          # 需求与运行跟进 + 轻量 Diff / 终端
        └── SettingsPage.tsx      # 多环境、代理/证书、本地仓库、可选 Runner
.github/workflows/desktop.yml     # tag 触发跨平台构建、签名与发布
```

### 代码签名与分发前提

- **macOS**：必须完成 Apple Developer ID 签名与公证（Notarization），否则新系统 Gatekeeper 会拦截未签名 `.dmg` 并提示「已损坏」。
- **Windows**：建议配置代码签名证书，否则 SmartScreen 会拦截 `.exe`。
- **更新机制**：集成 Tauri updater 指向 GitHub Releases，支持内网部署通过配置关闭自动更新或切换自托管更新源。
- **过渡期说明**：在正式签名证书就绪前，不对外分发未签名公共安装包；如需低成本先验证「脱离浏览器标签页」习惯，可临时为现有 Web 补齐 PWA（Manifest + 图标）作为过渡。

## 9. 分阶段实施路线图与验收标准

### 阶段划分

| 阶段 | 交付内容 | 预计周期 |
|---|---|---|
| **Phase 0：底座解耦与薄后端** | 抽离 `packages/workbench-ui/` 与 `Transport` 抽象（Web 回归零破坏）；补齐 `authHandlers` 桌面换票 + `migrations/NNN_desktop_sessions.sql`；`streamHandlers` 新增 `/api/stream/inbox`；`/api/capabilities` 新增能力位与单测 | 1 周 |
| **Phase 1：MVP（v0.1）** | Tauri v2 工程与多环境 Profile；系统浏览器 PKCE 登录（含旧 Server 降级）；对话（Main Bot）与待我确认双核心页面；内置轻量 Diff 与终端；已推分支本地 IDE Worktree 打开；系统托盘角标与原生通知；休眠唤醒恢复 | 2 周 |
| **Phase 2：体验闭环（v0.2 / v1.0）** | `⌥Space` 极速派单浮窗；未推沙箱 Diff 应用至本地 worktree；本地 SQLite/IndexedDB 秒开缓存；`loopforge://` Deep Link；可选本机 `agentflow-runner` 托管；CI 签名公证、自动更新与正式发布 | 2 周 |

### 验收重点

- **登录与多环境**：浏览器 PKCE 登录可同时跑通本地密码与企业 SSO 回调；连接旧版 `v0.4.6` Server 可自动降级登录与轮询；多 Server 会话与配置互不串扰。
- **吊销与停用即时生效**：吊销某台桌面设备或停用用户账号后，该客户端后续所有 API 与 SSE 请求立刻返回 401 并引导重登。
- **审批权限准确无重复**：托盘角标与通知严格匹配角色/指定确认人规则，不应推送他人审批；主窗口聚焦时不重复弹系统通知。
- **云端到本地安全联动**：`git worktree` 操作不污染用户主工作区未提交改动；异常分支名/路径参数被拒绝；未推送补丁可直接拉取审阅。
- **弱网与休眠恢复**：合盖休眠数小时后唤醒，SSE、终端连接与角标状态自动恢复。
- **安全与回归**：外链携带非 `http(s)` scheme 被拦截；Web 端现有测试与 `chatbot` 单测全部通过，无视觉与行为回退。
