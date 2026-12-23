# Docker Compose：可选的 Linux 宿主更新助手

**默认不安装、不授权。** 没有助手时 AMKR 仅可检查主程序版本。容器中的 Web 操作不替换主程序文件，也不能直接调用 Docker。安装助手不是安装新版 AMKR 的前置条件；不支持的部署请继续使用原有的人工发布流程。

## 可更新范围

- Linux rootful Docker + Compose V2，`/usr/bin/docker`、GNU `/usr/bin/tar`、systemd；本地 daemon，架构等于助手的 GOARCH。官方镜像必须已提供这一平台，不能用 QEMU 兜底。需要 **当前和候选** 两版都支持本协议与 `/health/update-ready`。旧部署首次升级仍须人工完成。
- 本实现只接受一个宿主预置的单服务项目、一个实例、`host` 网络、只读根、AMKR 以官方 UID 10001 直接作容器 PID 1，固定回环健康端口。唯一持久写入是 `/data` 对应的独占 local 命名卷（默认 `/var/lib/docker/volumes`）。另只读挂入 `/run/amkr-update` 目录，不挂 Docker socket、SSH 凭据、宿主根、可写脚本或控制状态。不要把健康探针经代理暴露到外网。
- 不支持本地派生、可写程序覆盖、第三方仓库、无平台证明、rootless、用户命名空间重映射、多副本、多服务、外部 env 文件、额外挂载和任意 Compose 扩展。**不要为了通过检查拆掉现网隔离或改写原部署**。助手不自动迁移这些部署，也不改代理或重启依赖服务。
- 固定官方 `Sparrived/auto-model-key-router` GitHub Release 和 `ghcr.io/sparrived/auto-model-key-router`。仅正式三段版本，严格同 major/minor、patch 递增。预拉取前核对公开正式 Release、GHCR 平台索引与宿主批准的子 manifest SHA-256；拉取后核对镜像配置摘要、平台、版本、来源和旧镜像可用性。公开拉取不使用 PAT、第三方在线更新服务或 CI Runner。GHCR 标签不含 `v`。单独的 `latest`、本地标签、无法解析平台的裸 manifest 均不能授权。
- **宿主白名单是上限，不是网页设置。** 镜像标签不能证明数据可逆。管理员必须对候选版本、平台摘要、旧版本及反向兼容性做明确审核；可一次预置多个批准的版本对。未审核的下一版只提示，不自动加入白名单。不可逆迁移、旧版不能读取新账本/凭据、Worker 协议或组件不兼容时不要授权。仅从 AMKR 报告的实际运行 Worker 集合验收，不推断某个未运行实例应该启动。

## 在专用测试主机安装

下面是全新隔离项目示例，不能直接在已有生产目录覆盖。要求根目录及所有父目录归 root 且对组和其他用户不可写；辅助程序、Compose、策略及 systemd 单元只从经核验的源码/制品安装。以下命令在仓库根按顺序运行，安装阶段由宿主管理员执行。不要从 AMKR 持久卷取部署脚本。

```sh
build=$(mktemp -d)
CGO_ENABLED=0 go build -trimpath -o "$build/amkr-compose-update" ./cmd/amkr-compose-update
sudo install -D -m 0755 "$build/amkr-compose-update" /usr/local/libexec/amkr-compose-update
rm "$build/amkr-compose-update" && rmdir "$build"
sudo install -d -m 0700 /etc/amkr-compose-update /var/lib/amkr-compose-update
sudo install -m 0644 deploy/compose-update/amkr-compose-update.tmpfiles /etc/tmpfiles.d/amkr-compose-update.conf
sudo systemd-tmpfiles --create /etc/tmpfiles.d/amkr-compose-update.conf
sudo install -m 0644 deploy/compose-update/*.service deploy/compose-update/*.timer /etc/systemd/system/
sudo install -m 0600 deploy/compose-update/compose.example.json /etc/amkr-compose-update/compose.yaml
sudo install -m 0600 deploy/compose-update/policy.example.json /etc/amkr-compose-update/policy.json
sudo systemctl daemon-reload
```

示例版本号、摘要均为占位符，不代表版本已发布。先在可信 Docker 主机独立查阅发布说明、审计升级与回退路径，用下列命令列出两个版本的平台摘要，核对 `linux/amd64` 对应的 **子清单**，不要选 `unknown/unknown` 签名附件或整个索引。不要以页面传入的摘要代替宿主审核。

```sh
docker buildx imagetools inspect ghcr.io/sparrived/auto-model-key-router:8.1.2
docker buildx imagetools inspect ghcr.io/sparrived/auto-model-key-router:8.1.3
```

在 `/etc/amkr-compose-update` 下只放三个文件，权限 `root:root 0600`：

1. `compose.yaml` 使用示例的严格 JSON 子集（也是合法 YAML）。将示例镜像改成当前官方镜像的 `仓库@sha256:64位小写十六进制`；默认只监听宿主回环，若调整端口，应同时修改 AMKR 和策略，避免端口冲突。可保留受支持的自定义环境、命令、日志、健康检查、标签等，禁止动态插值。不要使用容器可写配置作为 Compose 参数。
2. `compose.override.yaml` 仅保存固定镜像行。按照下面的模板原样写入，服务名应匹配基础文件；不能设置其他覆盖项。更新时原子替换此文件，标准 `docker compose up` 会自动加载它。**不要只传 `-f compose.yaml`**，不要设置 `COMPOSE_FILE` 等覆盖路径的环境变量。
3. `policy.json` 修改平台、项目名、服务名、正式版本号、端口、卷名和两枚摘要。`compose_sha256` 填 `sha256sum compose.yaml` 得到的 64 位十六进制值，`compatible_from` 只列出已审计可后退的精确起始版本。保留 `enabled:false` 进行初次演练。

```sh
# 以管理员身份在专用测试主机运行；替换摘要，不使用现有项目/卷。
cd /etc/amkr-compose-update
umask 077
printf 'services:\n  amkr:\n    image: ghcr.io/sparrived/auto-model-key-router@sha256:%s\n' 'REPLACE_CURRENT_MANIFEST' > compose.override.yaml
sha256sum compose.yaml
docker compose config --hash amkr
docker volume create amkr-lab-data
docker compose up -d --no-deps amkr
curl -fsS http://127.0.0.1:8000/health/update-ready
systemctl enable --now amkr-compose-update.service amkr-compose-recover.timer
/usr/local/libexec/amkr-compose-update dry-run 8.1.3
```

使用新卷、独立端口、无真实账号的配置。确保卷允许 UID 10001 写入，配置非空独立管理员密钥。机器重启前请确认 tmpfiles 已安装，服务停止或重启时不得删除或重建已挂载的 `/run/amkr-update` 目录。固定 `group_add: ["10001"]` 用于访问 root:10001 的 0660 Unix socket。助手需要控制本机 Docker，属特权组件；systemd 限制可写目录及能力并不能让 Docker API 变成低权限接口。

## 操作与演练

1. 先验证未安装时仅检查，且没有 socket 的普通容器不能操作。安装后由管理员在 AMKR 页面执行检查，在宿主执行上述 `dry-run`。协议使用 `/run/amkr-update/control.sock`，由内核 `SO_PEERCRED` 双向核验：宿主只接受正确 UID **且 PID 等于当前目标容器 init PID** 的请求，客户端只认 root 服务端。通过 `docker exec curl`、Worker 子进程或另一同 UID 进程连接都应失败。
2. 意图仅包含随机 32 位小写 hex ID、目标版本和固定 `patch`，不接受额外内容。每次 dry-run/prepare 用新 ID，commit/cancel 必须匹配当前任务。摘要、项目和路径不走网页。`dry-run` 只查授权、部署、旧镜像和远端发行，不拉取、不停服；不证明实际重建一定成功。将目标摘要改错、去掉兼容声明或把目标设为跨 minor，验证检查不通过且容器 ID 未变。恢复可信策略后 `systemctl restart amkr-compose-update.service`。
3. 完成审计后再设宿主 `enabled:true` 并重启助手，在页面允许范围内请求更新。准备阶段只预拉取锁定摘要并保存受信配置。准备成功后有 3 分钟提交窗口；应用先排空，再由宿主复查 `draining=true`、`active_requests=0`、版本、原进程、Worker 指纹和启动配置。保持长请求可验证排空失败时不切换。
4. 接受提交后宿主独立执行：停止原容器并检查退出码，确认卷未被其他容器使用，归档停写后的整个卷（含 SQLite/WAL、账号和 Worker），再以 `up -d --no-deps --no-build --pull never --force-recreate <service>` 重建。**单实例切换有短时中断**，需事先预留完整卷备份空间和维护窗口。连续三次确认实际镜像、版本、健康、无异常重启、原运行 Worker 集合一致后才记成功。可用 `docker compose config --images` 和 `docker inspect` 对照镜像，普通 `docker compose up -d` 不应退回旧版。
5. 仅在隔离机测试中断：在 `verifying` 时 `systemctl kill --signal=SIGKILL --kill-whom=main amkr-compose-update.service`，助手重启应把未确认事务回退；或在新容器启动后停止该测试容器，使验收超时。失败应恢复旧 digest、保留当前卷、验收旧版本和 Worker；**不会覆盖轮换后的账号数据**。若连旧版也无法启动则 `rollback_failed` 锁定，禁止自动连续尝试。

状态位于 `/var/lib/amkr-compose-update/state.json`；任务目录按 ID 保存初始 Compose、override、策略及停写快照 `data.tar`、`data.tar.sha256`。历史 ID 目录也是防重放凭证，请勿删除；不要把备份放进容器。监控磁盘并在独立安全归档后清理旧快照，保留空 ID 目录和最近可用回滚材料。`journalctl -u amkr-compose-update`、`systemctl status amkr-compose-recover.timer` 可检查服务情况。恢复定时器只协调未完成事务，不负责查版本或安装新镜像；与助手共用排他文件锁。

## 禁用、恢复与卸载

等待事务结束后先在 AMKR 禁用更新，再将策略设为 `enabled:false` 并重启助手。仅禁用网页不能修改宿主策略。**任务中不要人工修改项目、切换镜像、清理旧镜像或调整策略**。需要人工处理时先核对状态、当前镜像及 `sha256sum -c data.tar.sha256`，确保只有一套凭据刷新进程；备份最新数据，再排查异常。恢复旧镜像应使用记录的旧摘要和最新卷。不要自动解包旧数据，更不能以 root 在宿主解包来自容器的非可信归档。

```sh
# 仅在无进行中或待恢复事务时卸载；保留受信配置、镜像选择和备份。
sudo systemctl disable --now amkr-compose-recover.timer amkr-compose-update.service
sudo systemctl stop amkr-compose-recover.service
sudo rm -f /etc/systemd/system/amkr-compose-update.service /etc/systemd/system/amkr-compose-recover.{service,timer}
sudo rm -f /usr/local/libexec/amkr-compose-update /etc/tmpfiles.d/amkr-compose-update.conf
sudo systemctl daemon-reload
```

在下一次人工维护时从基础 Compose 中移除控制目录挂载和专用组，保留 `.override.yaml` 的已确认摘要。无需为卸载删除数据卷或用户配置。没有 Docker 的开发环境可运行 `go test ./internal/composeupdate`；Linux 还会运行宿主授权、平台、重放、持久化和故障恢复测试。单测不连接真实 Docker、账号或发布服务，不能替代上述实际隔离演练。
