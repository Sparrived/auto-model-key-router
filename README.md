<p align="center">
  <img src="docs/screenshots/amkr-route.svg" width="100%" alt="AMKR · Auto Model Key Router — daily → north / main, north / backup, south / main">
</p>

<h1 align="center">一个模型名，多个上游</h1>

<p align="center">换供应商、轮换 Key，客户端仍然请求 <code>daily</code>。</p>

<p align="center">
  <a href="https://github.com/Sparrived/auto-model-key-router/releases/latest"><img alt="GitHub Release" src="https://img.shields.io/github/v/release/Sparrived/auto-model-key-router?style=flat-square&amp;color=a34f3d&amp;label=AMKR"></a>
  <a href="https://github.com/Sparrived/auto-model-key-router/actions/workflows/ci.yml"><img alt="CI" src="https://img.shields.io/github/actions/workflow/status/Sparrived/auto-model-key-router/ci.yml?style=flat-square&amp;label=CI"></a>
  <a href="go.mod"><img alt="Go" src="https://img.shields.io/github/go-mod/go-version/Sparrived/auto-model-key-router?style=flat-square&amp;color=426961"></a>
  <a href="LICENSE"><img alt="MIT" src="https://img.shields.io/badge/license-MIT-69544a?style=flat-square"></a>
</p>

<p align="center">
  <b>简体中文</b> · <a href="README_EN.md">English</a>　 /　 <a href="#安装">安装</a> · <a href="#首次调用">首次调用</a> · <a href="#路由策略">路由策略</a> · <a href="#文档">文档</a>
</p>

**Auto Model Key Router** 是用 Go 编写的本地模型网关。一个可执行文件内置 HTTP 代理和 Web 控制台。把 OpenAI 兼容客户端指向 `http://127.0.0.1:8000/v1`，就能在控制台管理上游凭据、调整路由、查看用量与成本。

![模型路由：daily 按优先级绑定三个目标](docs/screenshots/model-routes.png)

<p align="center"><sub>当前控制台 · 演示配置。图中有三个目标，第一次接入只需一个。</sub></p>

## 安装

从 [Releases](https://github.com/Sparrived/auto-model-key-router/releases/latest) 下载适合系统的二进制文件（Windows、macOS、Linux，支持 amd64 和 arm64），重命名为 `amkr` 或 `amkr.exe`，放入 `PATH`。macOS / Linux 需先执行 `chmod +x amkr`。也可选下面任一方式。

<details>
<summary><b>安装脚本 · Install scripts</b> · Windows / macOS / Linux</summary>

脚本下载发布文件并校验 SHA-256。可先查看 [PowerShell 脚本](scripts/install.ps1) 或 [Shell 脚本](scripts/install.sh)。安装后按提示更新 `PATH` 或重开终端。

**Windows · PowerShell**

```powershell
irm https://raw.githubusercontent.com/Sparrived/auto-model-key-router/master/scripts/install.ps1 -OutFile "$env:TEMP\amkr-install.ps1"
& "$env:TEMP\amkr-install.ps1"
```

**macOS / Linux**

```sh
curl -fsSL https://raw.githubusercontent.com/Sparrived/auto-model-key-router/master/scripts/install.sh | sh
```

</details>

<details>
<summary><b>Docker</b> · linux/amd64</summary>

```sh
docker run -d --name amkr -p 127.0.0.1:8000:8000 -v amkr-data:/data ghcr.io/sparrived/auto-model-key-router:latest
docker exec amkr amkr --show-api-key
```

容器已启动，直接登录下方控制台。`/data` 卷保存配置、指标和日志，端口只绑定宿主机回环地址。

</details>

<details>
<summary><b>从源码构建</b> · Go 1.24.2+</summary>

在仓库根目录执行 `go build ./cmd/amkr`，运行 `./amkr`（Windows 用 `.\amkr.exe`）。仓库已包含 [内嵌前端](webui/)。如修改了 [前端源码](web/)，先在 `web/` 执行 `npm ci` 和 `npm run build`，再重新构建 Go 程序。

</details>

## 首次调用

### 1 · 启动并登录

```sh
amkr --serve-foreground
```

保持进程运行，在另一个终端执行 `amkr --show-api-key`，用输出的本地管理 Key 登录 [控制台](http://127.0.0.1:8000/ui/)。首次启动会生成配置和随机 Key，供应商与模型列表默认为空。

> [!WARNING]
> 管理 Key 可以修改配置。不要把它或供应商 Key 发给客户端。为每个应用单独创建访问密钥。

### 2 · 配一条名为 `daily` 的路由

1. **供应商** → 添加供应商，填写上游地址并添加 Key。保存后查看探测结果，记下一个支持聊天的上游模型名。
2. **模型路由** → **添加模型**。模型名称填 `daily`，选择「优先级」，绑定刚才的供应商和 Key。**上游模型名**填真实名称，例如 `gpt-4o-mini`；留空会把 `daily` 原样发给上游。
3. **访问密钥** → 新建并启用一把密钥，允许的模型只选 `daily`。复制密钥，供下一步使用。

### 3 · 验证模型，再发消息

在 Bash 中运行。第一条请求的 `data` 应包含 `daily`；第二条会实际调用上游，可能产生费用。

```bash
read -rsp "AMKR access key: " AMKR_KEY; echo
BASE=http://127.0.0.1:8000/v1

curl -sS "$BASE/models" -H "Authorization: Bearer $AMKR_KEY"

curl -sS "$BASE/chat/completions" \
  -H "Authorization: Bearer $AMKR_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"daily","messages":[{"role":"user","content":"Reply with OK"}]}'
```

> [!TIP]
> 可在 **模型路由 → daily → 试验场试跑** 验证目标。若试跑成功但客户端看不到模型，检查访问密钥的供应商和模型范围。别名需要单独勾选。

## 路由策略

每个目标由 **供应商、Key 和上游模型名** 组成。给 `daily` 加上第二个目标后，按使用场景选择模式：

| 需求 | 模式 | 如何选目标 |
| :--- | :--- | :--- |
| 主用一把，另一把备用 | 优先级 `priority` | 按顺序尝试，优先使用排在前面的可用目标 |
| 多把 Key 分担请求 | 轮询 `round_robin` | 在可用目标间轮换起点 |
| 只让第一条生效 | 首 Key `only_first` | 保留其他配置，但不参与本组选择 |

例如，`north / main` 返回 `429` 时，如果允许重试且还有预算，优先级模式可以接着尝试 `north / backup`。连续失败的 Key 可进入冷却。并非所有失败都会重发：媒体适配器提交生成请求后若超时，结果不确定，自动重发可能导致重复扣费。

### 除了切换 Key，还能做什么？

- **按接口选模型**：启用 `unified-model`，让对话和向量请求共用一个名称，分别走不同的端点计划。也可以只给 `daily` 单独配置嵌入模型。
- **固定任务参数**：用任务路由为摘要等任务指定模型、备选模型和参数。客户端把任务 ID（如 `TASK_000001`）填入 `model`。
- **接入开发工具**：在「集成」预览 Claude Code、Codex 或 Pi Agent 的配置。支持的入口包括 `/v1/messages`、`/v1/responses` 和 `/v1/chat/completions`，实际可用性取决于目标能力。
- **按项目查看用量**：为工作空间分配推理 Key，使用独立面板查看用量。在控制台结合状态监控、用量统计和成本页排查异常。
- **保护对话中的凭据**：在设置中预览脱敏效果，遮蔽或拦截对话和工具记录里的密钥与密码。默认关闭，详见[凭据脱敏](docs/USAGE.md#凭据脱敏)。

<details>
<summary><b>配置与运维速查</b></summary>

`amkr --show-config` 查看配置摘要；`amkr --show-address` 查看服务地址。后台运行用 `amkr --serve`，配合 `amkr --status` 和 `amkr --stop`。指定 `--config` 时，查询命令也要使用同一路径。

默认配置文件名为 `router-config.json`。备份时注意其中包含密钥；[示例配置](router-config.example.json) 仅供查阅字段，不要沿用占位凭据。

- Windows · `%LOCALAPPDATA%\AutoModelKeyRouter`
- macOS · `~/Library/Caches/AutoModelKeyRouter`
- Linux · `${XDG_CACHE_HOME:-$HOME/.cache}/auto-model-key-router`
- Docker · `/data/auto-model-key-router`

</details>

## 文档

[使用教程](docs/USAGE.md) · [命令行](docs/CLI.md) · [HTTP API](docs/API.md) · [媒体适配](docs/MEDIA_ADAPTER.md) · [工作空间](docs/WORKSPACE.md) · [嵌入面板](docs/PANEL.md) · [更新指南](docs/UPDATES.md)

---

[MIT](LICENSE) © Sparrived　·　[更新记录](CHANGELOG.md)　·　[反馈问题](https://github.com/Sparrived/auto-model-key-router/issues)
