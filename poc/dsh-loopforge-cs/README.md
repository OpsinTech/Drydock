# DSH（Client）+ LoopForge（Server）C/S PoC

零第三方依赖（仅 Node 内置模块）。同一套 SDK 提供三种接入形态：

| 形态 | 入口 | 适用 |
|---|---|---|
| DeepSeek Harness 插件 | `index.js` + `cordis.patch.yml` | 用 DSH 的研发/产品/运维，提供 `/lf` 命令和 6 个 Agent 工具 |
| 独立 CLI | `bin/lf-cs.mjs` | Node 22+ 立刻验证，无需先装 DSH（DSH 需要 Node 24.9+） |
| stdio MCP | `bin/lf-cs-mcp.mjs` | Antigravity / Codex / Trae / Claude Code 等继续留在原 IDE 的同事 |

服务端是**未修改的 LoopForge v0.4.6**，只用到它现成的 REST 接口。

## 1. 启动 Server 并拿 Token

```bash
./start.sh                       # 默认 http://<host>:8090
```

浏览器打开后创建账号，在「接入方式 → 我的 Token」生成 `afp_xxx`。准备一个项目、一个仓库、一条 LOOP（例如把内置「后端交付」复制进项目）。

## 2. 先用 CLI 验证（Node 22+）

```bash
alias lf='node /path/to/LoopForge/poc/dsh-loopforge-cs/bin/lf-cs.mjs'
lf login http://127.0.0.1:8090 afp_xxx <projectId>
lf status
lf sync                     # 团队 Rules/Skills -> ./.dsh/rules、./.dsh/skills
lf inbox                    # 待我审批 / 运行中 / 未完成需求
lf pick <issueId>           # 看产品澄清后的需求
lf verify                   # 当前 git 分支（需已 push）-> 触发云端 LOOP
lf watch <runId>            # 等待结束或等待人工决策
lf feedback <runId>         # 拉回 Review 意见、失败节点和日志
lf approve <runId>          # 或 lf reject <runId> "缺少回归测试" --target implement
```

配置保存在 `~/.loopforge-cs/config.json`（权限 600，Token 只在输出里脱敏显示）。也可用环境变量覆盖：`LOOPFORGE_URL`、`LOOPFORGE_TOKEN`、`LOOPFORGE_PROJECT_ID`、`LOOPFORGE_CS_CONFIG`。

## 3. 挂进 DeepSeek Harness

DSH 需要 Node 24.9+。按角色建 profile，各自挂载：

```bash
dsh plugin --profile dev add -w /path/to/LoopForge/poc/dsh-loopforge-cs
dsh --profile dev --dump-config          # 应能看到 @team/loopforge-dsh-cs 和 loopforge-cs
```

重启 DSH 后：

- `/lf <子命令>` 与上面的 CLI 完全一致。
- DSH 里的 AI 可自动调用工具：`lf_inbox`、`lf_sync_assets`、`lf_read_issue`、`lf_create_issue`、`lf_trigger_verify`、`lf_get_run_feedback`。

> 插件写法对齐仓库已有的 `local/dsh-plugin`（`inject = ['commands','tools']`）。我在本机没有安装 DSH，**挂载这一步需要你实际验证**；CLI/MCP/插件契约已由自动化测试覆盖。

## 4. 其他 IDE 接入（stdio MCP）

```json
{
  "mcpServers": {
    "team-loopforge": {
      "command": "node",
      "args": ["/path/to/LoopForge/poc/dsh-loopforge-cs/bin/lf-cs-mcp.mjs"],
      "env": { "LOOPFORGE_URL": "http://127.0.0.1:8090", "LOOPFORGE_TOKEN": "afp_xxx", "LOOPFORGE_PROJECT_ID": "<projectId>" }
    }
  }
}
```

## 5. 建议的 5 天验证路径

1. 产品：`lf create "标题" --desc "PRD..."`，在 LoopForge 里澄清/出原型，把需求交给研发。
2. 研发：`lf pick` 读需求 → 本地用任意 AI IDE 开发 → push 分支 → `lf verify` → `lf feedback` 把 Review 意见喂回本地 AI。
3. 评审人：`lf inbox` / `lf approve`（飞书/企微卡片同样可批）。
4. 运维：在 LoopForge 里配好只读巡检的定时任务，`lf inspect` 查看，`lf inspect <jobId>` 手动触发。

## 已知限制（PoC 范围外）

- `lf verify` 只能验证**已推送**的分支（服务端在沙箱里拉远端代码），本地未提交改动会给出警告。
- 新建 Issue 固定为平台本地需求（`syncTarget: local`），暂不写回 TAPD/工蜂。
- 没有实现告警 Webhook 入口、SSO、GitLab MR 适配（见方案的后续模块）。

## 测试

```bash
cd poc/dsh-loopforge-cs && npm test
```

测试起一个本地 mock 的 LoopForge（校验 Bearer 头、路径、query、请求体），覆盖 SDK、全部 `/lf` 命令、Cordis 插件契约、CLI 进程和 stdio MCP 进程。
