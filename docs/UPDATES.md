# AMKR 双通道更新与故障恢复

## 首次启用

1. **人工安装一次包含本功能的 AMKR**。旧版没有此任务协议。先备份配置、凭据、SQLite（停写备份或 SQLite backup）、镜像摘要/旧程序、Worker 及其清单。不要在其他 AMKR 实例、容器或外部程序并发使用相同的凭据和可执行目录。不要让不可信用户写入安装、状态、临时和配置目录。
2. 原生部署保留可执行文件旁的 `amkr-cpa-worker`（Windows 加 `.exe`）。Docker 挂载 `/data`，保证 UID 10001 能写入并执行，支持硬链接、原子重命名和文件锁。默认配置目录为 `/data/auto-model-key-router`；自定义配置时持久化其**整个父目录**。容器启动仅在 `.component` 为空时从镜像内已有 Worker 初始化，绝不以镜像版本覆盖持久 Worker。若旧容器曾把文件放在可写层，重建前应停服导出二进制、清单和历史备份，经核实放入 `cpa-workers/.component/`。官方主程序镜像不保证附带 Worker，没有组件时用管理页显式安装。不要将 `.component` 设为 `noexec`。
3. 配置非空主密钥。进入「订阅管理 → 运行组件」或「设置 → 主程序更新」。先用**仅检查**；新旧用户两个通道均默认 `off`，不额外联网，不改变旧手动检查偏好。仅需独立 Worker 更新时不用装主程序助手。主程序在 Docker 无助手时仅检查，需按 [Compose 手册](COMPOSE_UPDATE.md) 单独安装、预演、批准可逆版本对。原生自动安装受 [systemd 用户服务要求](NATIVE_UPDATE.md) 限制；非受管系统沿用原手动方式。
4. 核对实际 SDK、平台、协议、候选与摘要。确认所有托管流量只经该 AMKR、受管端口没有外部或本机直连，且已持久化，才开启 Worker 独占声明。否则禁用在线切换；存在运行 Worker 时也不发起主程序自动重启。声明是管理员保证，并不能探测其他进程的未来直连。
5. 保存各自策略：`off` 关闭、`check` 仅检查、`patch` 自动安装同 major/minor 的更高稳定补丁。初次调度随机延后约 3–30 秒，间隔默认 10 分钟，可配 5–1440 分钟；失败指数退避（最长一天）。可选时区与跨夜窗口，例如 `Asia/Shanghai` 23:30–03:00，左闭右开。延后时间为绝对时间。锁定暂停升级，仍可检查；切回 `off` 保存即可停止后续调度。维护窗口约束自动切换，不阻止管理员显式确认的手动维护。保存无需重启，任务冲突请刷新后重试。见 [API 示例](API.md#cpa-账号资源接口)。

## 各版本的含义与可信度

`v8.1.1` 是主程序发行，随附包资产号也可为 `8.1.1`，而它的 Go 依赖可能是 CPA SDK `8.1.36`。`cpa-worker-v8.1.36` 是独立发行，资产 `amkr-cpa-worker_v1_8.1.36_linux_amd64` 的 `v1` 指引导协议。**同 SDK 不因摘要不同自动重装**。旧清单不推断 SDK；读取本地 Go 编译信息，遇到替代模块、未知身份或冲突时由管理员核实。独立包目前仅 Linux amd64，其他平台继续使用适配的正式随附包。`/releases/latest` 只用于主程序及随附包。独立列表按数值比较，最多 12 页、每页 50 条，支持 ETag，短时间去重，遇到限流或不完整结果延后。校验只依赖固定官方仓库、GitHub HTTPS、精确资产、SHA-256 和模块身份，**不是独立签名**；不要在不能信任仓库发布权限的环境打开自动安装。

仓库的定时 SDK 工作流只负责发布。合并不等于上线，未发布资产不会变成候选。minor 通过 PR 审查后，维护者如需独立发布，应在已审查的合并提交确认 `worker/cpa/go.mod`、启动协议及兼容性，按 `cpa-update.yml` 的验证步骤在干净环境运行独立模块验证、测试、Linux amd64 构建，附上对应 SDK 的 `CLIProxyAPI-LICENSE.txt`，用 `sha256sum` 生成 `checksums.txt`，再由维护者以该提交为目标创建 `cpa-worker-vX.Y.Z` 正式 Release（`--latest=false`）。未完成审核或 major 迁移不应发布。不得用 master 构建物直连生产。

## 维护、回滚与数据边界

- 原随附包手动按钮仍要求所有实例已停止。独立协调路径先下载校验，维护期间拒绝相关新请求，等待已接入的推理响应体、SSE、通过 WebSocket 代理的上游调用和管理连接释放。主程序还等待整个代理 WebSocket 关闭。排空最长 45 秒；超时延后，不以强杀清空。Worker 更新不停止外部 CPA，不要求真实账号或付费验证。切换和稳定观察期间有短暂不可用窗口。
- 下载前先检查安装目录可写、非只读/非 `noexec` 且剩余空间满足备份余量（不低于本地二进制大小的 4 倍且至少 128 MiB），不满足直接延后，不发起大文件下载。只有纯下载阶段的瞬断（网络连接失败/超时、HTTP 408/429/5xx、响应流中途断开或空响应）会在同一任务内最多尝试 3 次（间隔 0.2s、0.5s），全程只写临时文件；仍失败记为 `deferred` 并按原检查周期重试，不增加 `Failures` 退避、不触发回滚或隔离。HTTP 4xx（如 403/404）、SHA-256/SDK 冲突、本地写盘或 fsync 失败、调用方取消均不盲目重下，直接失败并展示具体原因（摘要/SDK 冲突仍隔离候选）。所有展示到面板、`.amkr-updates` 状态文件和日志的错误摘要都会剥除 URL query 签名、userinfo、`Bearer` 与常见密钥字段。
- 进程通过 stdin 引导，停止用原管道 EOF，按原 ID 和端口恢复原运行集合。逐个校验进程证明和管理面，连续三次观察；无人运行时用空目录临时实例自检。任一失败整组回退。`*.versions.json` 兼容 `Current/Previous`，历史最多保留三份已核对的备份 `*.previous-<sha256>`。`*.transaction.json` 记录阶段和原运行意图，启动先处理未完成事务；`*.quarantine.json` 记录隔离。手动回滚不恢复旧凭据。状态、检查历史和主程序交接意图保存在配置目录 `.amkr-updates/`。不要在运行中编辑这些文件。
- `deferred`：检查占用、挂载、窗口、授权或网络。`rolled_back`：已恢复，先调查再解除隔离。`rollback_failed`：停止反复安装，保留日志和备份；人工核实磁盘、权限、Worker 端口、旧文件与清单摘要，停止冲突进程后再重启恢复。不能安全自动恢复时，在停止服务、备份最新数据并核对来源后，用可信上一版及配套清单恢复程序，再核查版本、Worker 集合和健康，**不要用历史快照覆盖现有账号或数据库**。主程序助手有单独恢复步骤，见上述两个手册。主程序重启期间由独立助手确认真实版本和集合；页面看到 `restarting` 并不表示成功。

## 本地复现（无真实账号）

```sh
# 仓库根目录；用本地临时 vendor 模块编译带不同 SDK 身份的测试程序，所有 GitHub 响应由假 transport 给出。
AMKR_UPDATE_DRILL=1 go test -count=1 -v ./internal/cpaworker -run 'TestWorkerReleaseDrill|TestSharedWorkerTransaction|TestRecoverInterruptedSwap|TestPostSwitchWriteFailure'
go test -race ./internal/autoupdate ./internal/cpaworker ./internal/server ./internal/api ./internal/upstream ./internal/updatecheck ./internal/nativeupdate ./internal/composeupdate
# 独立模块依赖须事先可用；测试只启动临时目录下的 SDK，管理接口使用模拟凭据，不发起模型推理。
tmp=$(mktemp -d)
go -C worker/cpa build -mod=readonly -o "$tmp/worker" .
AMKR_TEST_CPA_WORKER="$tmp/worker" go test -count=1 -v ./internal/api -run '^TestRealCPAWorker$'
rm "$tmp/worker" && rmdir "$tmp"
```

预期从 8.1.35 升到 8.1.36；模拟 8.1.37 第二个实例拒绝启动时回到 8.1.36，第三个保持停止。Docker 真实切换请在一次性 Linux 测试机遵循 [隔离演练](COMPOSE_UPDATE.md#操作与演练)；单元测试不会调用真实 Docker。发布者在 `web/` 执行 `npm ci && npm run typecheck && npm test && npm run build`，核对 `webui/` 后再编译宿主；单独 `go build` 不会同步前端源码。
