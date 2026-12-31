# 运行时优化风险与回滚指南（Linux Docker Compose 集群）

本文档面向 Linux Docker Compose 集群运维人员，汇总已完成运行时优化（P0–P2）及后续演进（P3–P4）在集群部署下的主要风险、缓解措施与回滚开关。所有开关均可通过 `.env` 环境变量控制。

## 已完成优化与演进路线

- **P0–P2（已上线）**：持久化节点标识与离线检测、宿主机共享 Git 仓库缓存与后台同步、容器镜像预构建、CoW reflink 模板克隆、项目级共享依赖缓存（默认关闭，需显式开启）、异步容器预热。
- **P3（已完成）**：统一 `WorkspaceRuntime` 抽象（`local` / `remote_worker` / `runner`），收敛浏览器、预览服务、终端、文件写入与工作区回收路由；对外 API 与错误语义保持不变。
- **P4（已完成）**：新增 `runtime_node_id` 字段与双写/回退机制（手动迁移脚本 `migrations/057_run_runtime_node_id.sql`）、`NodeControlTransport` 长连接控制钩子（未连接时自动回退 HTTP 控制通道）、可插拔 `SandboxProviderRegistry`（支持进程级注册与 `Manager.SetProviderRegistry` 隔离覆盖）。

## Linux Docker Compose 集群主要风险与缓解措施

### 1. 持久化节点标识（`.loopforge-node-id`）与多宿主机共享存储

- **风险**：多个 Worker 共享同一个卷/NFS 目录时，若共用同一个节点 ID，会导致 `WorkspaceHost` 归属混淆，跨节点工作区控制与回收误判。
- **缓解**：
  - 共享存储部署时，必须为每个 Worker 显式配置唯一的 `AGENTFLOW_NODE_ID`。
  - 跨节点访问工作区仍要求 API 与所有 Worker 使用相同的 `AGENTFLOW_CONTROL_TOKEN`，且 Worker 公布可从 API 访问的 `AGENTFLOW_CONTROL_URL`。
  - 若仅需单机部署，可保持自动生成（落盘于数据目录 `.loopforge-node-id`），重启后保持一致。

### 2. 宿主机共享 Git 缓存隔离与同步频率

- **风险**：缓存目录若放在 `workspaces/` 内部，可能被挂载进入执行沙箱；同步过频会放大远端 Git 拉取压力与磁盘 IO。
- **缓解**：
  - `AGENTFLOW_REPO_CACHE_DIR` 必须位于 `workspaces/` 之外（`compose.yaml` 默认 `${LOOPFORGE_DATA_DIR}/repo-cache`），禁止挂载进执行容器；**若要启用 CoW reflink 模板克隆，`AGENTFLOW_REPO_CACHE_DIR` 必须与 `workspaces/` 位于同一支持 reflink 的宿主机文件系统**，否则跨卷会自动回退普通拷贝。
  - 通过 `AGENTFLOW_REPO_CACHE_SYNC_INTERVAL` 控制后台同步周期（默认 `5m`）；无后台凭证的私有仓在鉴权失败后会自动退避 `1h` 再重试，拉取压力较大时可调大周期或设为 `off` / `0` 关闭后台同步。
  - 清理或迁移缓存目录前，先停止 Worker 进程，避免读写竞争。

### 3. CoW Reflink 文件系统兼容性

- **风险**：CoW 克隆依赖底层文件系统 reflink 能力；在 ext4 或不支持 reflink 的挂载卷上强制启用会失败。
- **缓解**：
  - 默认 `AGENTFLOW_WORKSPACE_COW=auto`：仅在 XFS（`reflink=1`）或 Btrfs 且模板目录与 `workspaces` 位于同一文件系统/卷时启用，否则自动回退普通拷贝。
  - **切勿**在不支持 reflink 的文件系统（如 ext4）上强行设置 `AGENTFLOW_WORKSPACE_COW=always`。
  - 宿主机探测命令：
    ```bash
    stat -f -c '%T' /data/workspaces
    # XFS 检查 reflink 是否开启
    xfs_info /data | grep reflink
    # 实测同卷 reflink
    cp --reflink=always /data/workspaces/.probe-a /data/workspaces/.probe-b
    ```

### 4. 磁盘空间增长与清理策略

- **风险**：`repo-cache/`、`${AGENTFLOW_REPO_CACHE_DIR}/.templates/` 及项目级 `shared-<projectID>` 目录会持续占用磁盘。
- **缓解**：
  - CoW 模板目录（`${AGENTFLOW_REPO_CACHE_DIR}/.templates/`）与项目共享依赖缓存（`shared-<projectID>`）均默认 7 天未访问自动回收；活跃项目正在使用的共享依赖缓存不会被回收。
  - 磁盘紧张时可关闭 CoW 模板缓存（`AGENTFLOW_WORKSPACE_COW=off`）和共享依赖缓存（`AGENTFLOW_SHARED_DEP_CACHE=off`）。
  - 建议为 `${AGENTFLOW_REPO_CACHE_DIR}`（含 `.templates/`）监控磁盘水位。

### 5. 项目级共享依赖缓存跨分支污染风险

- **风险**：同项目不同分支复用依赖缓存（如 `node_modules`、Go/Maven 缓存）时，若分支依赖版本差异大，可能触发重装或状态不一致。
- **缓解**：
  - 仅在确认项目内依赖锁文件变化可控时显式设置 `AGENTFLOW_SHARED_DEP_CACHE=true`（默认关闭；开启后按 `shared-<projectID>` 隔离，不会跨项目污染）。
  - 出现依赖异常时，删除对应 `shared-<projectID>` 目录或设置 `AGENTFLOW_SHARED_DEP_CACHE=off` 回退为单工作区独立缓存。

### 6. 后台镜像预构建资源占用

- **风险**：后台定时预构建会占用 Docker 守护进程 IO/CPU 与镜像层磁盘。
- **缓解**：
  - 由 `AGENTFLOW_IMAGE_PREBUILD=true`、`AGENTFLOW_PREBUILD_BROWSER_IMAGE=true` 和 `AGENTFLOW_IMAGE_PREBUILD_INTERVAL=15m` 控制。
  - 若集群资源紧张或需冻结镜像变更，可关闭预构建（`false`）或拉长周期（如 `6h`）。

### 7. 异步容器预热与浏览器内存开销

- **风险**：提前拉起容器与浏览器 sidecar 会提高常驻内存占用，特别是 Chromium 单实例约占用 300–600MB 内存。
- **缓解**：
  - 容器预热（`AGENTFLOW_PREWARM_CONTAINER=true`）内置并发上限 2、超时 2 分钟，仅对已就绪运行时生效。
  - 浏览器预热（`AGENTFLOW_PREWARM_BROWSER`）默认关闭（`false`），仅在内存充足且强依赖秒开浏览器时开启。
  - 内存紧张时可同时关闭两项预热并重启 Worker。

### 8. P3/P4 演进与滚动升级注意事项

- **风险**：跨版本滚动升级时，API 与 Worker 对工作区请求路由和新增字段理解不一致。
- **缓解**：
  - P3 仅收敛内部路由，不改变外部 API、错误码与传输协议，支持 API/Worker 滚动升级。
  - P4 引入 `runtime_node_id` 列时，须按发布说明执行 `migrations/` 中的手动 SQL，再启动新版服务；升级期间保持旧版 Worker 可读兼容。
  - 回滚前先确认是否已写入新列/新格式数据；必要时先降级配置再回退镜像。

## 环境变量与回滚速查表

| 环境变量 | 默认值 | 用途 | 主要风险 | 回滚值 |
| --- | --- | --- | --- | --- |
| `AGENTFLOW_NODE_ID` | 自动生成（`.loopforge-node-id`） | 持久化节点标识 | 多 Worker 共享卷冲突 | 每 Worker 设为唯一 ID |
| `AGENTFLOW_REPO_CACHE_DIR` | `${LOOPFORGE_DATA_DIR}/repo-cache` | 宿主机共享 Git 缓存目录（含 `.templates/`） | 位于 `workspaces/` 内、挂入沙箱或跨卷导致 CoW 失效 | 置于 `workspaces/` 外且同卷目录 |
| `AGENTFLOW_REPO_CACHE_SYNC_INTERVAL` | `5m` | 后台缓存同步周期（私有仓鉴权失败退避 `1h`） | 拉取过频占用带宽/IO | 调大周期或 `off` / `0` |
| `AGENTFLOW_WORKSPACE_COW` | `auto` | CoW reflink 模板克隆策略 | ext4 强制 `always` 会直接报错 | `auto` 或 `off` |
| `AGENTFLOW_SHARED_DEP_CACHE` | `false` | 项目级共享依赖缓存（显式 opt-in） | 跨分支依赖污染/磁盘增长 | `false` / `off` |
| `AGENTFLOW_IMAGE_PREBUILD` | `true` | 后台任务镜像预构建 | 占用 Docker IO/CPU 与磁盘 | `false` |
| `AGENTFLOW_PREBUILD_BROWSER_IMAGE` | `true` | 预构建浏览器镜像 | 额外占用镜像空间 | `false` |
| `AGENTFLOW_IMAGE_PREBUILD_INTERVAL` | `15m` | 预构建检查周期 | 过频触发构建 | 调大周期 |
| `AGENTFLOW_PREWARM_CONTAINER` | `true` | 异步容器预热 | 提高常驻容器与内存占用 | `false` |
| `AGENTFLOW_PREWARM_BROWSER` | `false` | 异步浏览器预热 | Chromium 占用 300–600MB/实例 | `false` |
