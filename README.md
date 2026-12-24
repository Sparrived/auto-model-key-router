# Auto Model Key Router (AMKR)

<p align="center">
  <img src="webui/favicon.svg" alt="AMKR Logo" width="84" height="84" />
</p>

<p align="center">
  <b>轻量、高性能的本地多模型与多 API Key 智能路由网关</b><br>
  <i>Single-binary OpenAI / Anthropic / Codex-compatible local router & intelligent proxy gateway.</i>
</p>

<p align="center">
  <a href="README.md"><b>简体中文</b></a> | <a href="README_EN.md"><b>English</b></a>
</p>

<p align="center">
  <img src="https://img.shields.io/badge/Go-1.24+-00ADD8?style=flat-square&logo=go" alt="Go Version" />
  <img src="https://img.shields.io/badge/Release-v8.2.2-blue?style=flat-square" alt="Version" />
  <img src="https://img.shields.io/badge/Platform-Windows%20|%20macOS%20|%20Linux-lightgrey?style=flat-square" alt="Platform" />
  <img src="https://img.shields.io/badge/Docker-GHCR%20Ready-2496ED?style=flat-square&logo=docker" alt="Docker" />
  <img src="https://img.shields.io/badge/License-MIT-green?style=flat-square" alt="License" />
</p>

---

## 📸 运行概览

![AMKR 运行概览控制台](<docs/screenshots/overview.png>)

---

## 💡 为什么选择 AMKR？

> **可选更新**：旧版需先人工升级一次。独立 CPA Worker 和主程序分别默认关闭，可选仅检查或自动安装同系列补丁。Worker 使用持久卷和多实例整体恢复；原生主程序支持受管 Linux systemd 用户服务，容器需要宿主另行授权，不挂载 Docker socket。切换可能短时中断服务。见[更新与回滚](docs/UPDATES.md)、[Compose 助手](docs/COMPOSE_UPDATE.md)和[原生助手](docs/NATIVE_UPDATE.md)。

在大模型开发与日常使用中，开发者常常面临以下痛点：
- **多 Key 轮询与限流**：手头拥有多个供应商或账号的 API Key，手动切换繁琐，遇到上游 `429 Too Many Requests` 或欠费时容易导致业务或客户端中断。
- **协议方言割裂**：Claude Code 使用 Anthropic `/v1/messages` 协议，Codex 使用 `/v1/responses` 协议，标准应用使用 OpenAI `/v1/chat/completions`。
- **团队协作与凭据安全**：不想把完整权限的主 API Key 直接发给同事或测试脚本，需要精细化控制每个人、每个项目能访问的供应商与模型范围。
- **参数控制与治理**：企业或项目中需要固定某些 Prompt 场景的采样温度（Temperature）、Top-P 或思考强度，避免调用方随意覆盖导致结果劣化。

**Auto Model Key Router (AMKR)** 是一个用纯 Go 编写的高性能本地 API 路由器。它是**单个二进制文件**，内置纯 Go SQLite 指标库与完整响应式 WebUI（经 `//go:embed` 打包），运行时**零第三方依赖**（无需 Python、Node.js 或外部数据库）。

---

## ✨ 核心特性

- 🚀 **极简单二进制交付**：Go 编写，内存占用极低、启动毫秒级，配置、WebUI 资产与 SQLite 指标引擎全内置。
- 🔄 **智能轮询与故障转移**：
  - 支持 `round_robin`（轮询）、`priority`（主备优先级）、`only_first` 等路由策略。
  - 遇到 `401/403/429/5xx` 自动重试并切换候选 Key，并在进程内临时冷却异常节点。
  - **欠费智能熔断与恢复**：精准识别 `402`、`insufficient_quota`、`Insufficient Balance`、`欠费` 等余额不足信号，按阶梯窗口（初始 300s，翻倍退避至 30 分钟）自动限流该账号，窗口期满自动半开探测并在恢复时立即重入池，候选全被熔断时安全返回 503 避免无效重试。
  - **并发上限（供应商级 + Key 级）**：用 `providers.<id>.max_concurrency` 限制该供应商所有 Key、所有模型上同时在途的请求数，用 `providers.<id>.keys.<key>.max_concurrency` 限制单把上游 Key 的在途请求数（同一把 Key 被多个模型引用时共用一个计数）；缺省、`null` 或 `0` 表示不限制。达到上限的 Key 与供应商会被硬性排除（不做冷却式软回退），某个模型的所有候选都被挡下时直接返回 `429`，不向上游发出注定失败或排队的请求。
  - **账号额度自动冻结**：账号资源页的额度读数直接参与选路——订阅类供应商或 CPA 实例的 5h / 7d 等窗口耗尽后，对应的上游 Key 自动退出候选（不写回配置的启用开关）；还可配置 5h / 7d 的剩余比例底限，在额度见底前**提前冻结**，并用 `quota_freeze_threshold_whitelist` 让指定模型继续用到额度完全耗尽（硬性耗尽后白名单也失效）。每个 CPA 实例与订阅条目还可通过 `quota_freeze_policies` 单独覆盖底限/白名单或关闭自动冻结，未配置时继承全局默认。每条冻结在首次命中时捕获窗口的刷新时间作为服务端内置计时器，到点自动解冻并落盘，不依赖下一轮巡检或页面刷新；供应商页与账号资源页双向可见，可手工解冻。避免额度用完后仍向上游发送注定失败的请求。
- 🎯 **统一模型名 (`unified-model`)**：客户端固定请求 `unified-model`，路由器按入站端点族（对话、图像、嵌入、语音合成、语音识别、视频、重排）动态分流到预设模型，换模型无需改动客户端代码。
- 📋 **任务路由 (`TASK_XXXXXX`)**：将业务任务抽象为模型名。服务端统一固化主选模型、备选模型与采样参数（`temperature`、`top_p`、`reasoning_effort`、`max_tokens` 等），调用方不可篡改，实现提示词与推理参数集中治理。
- 🏢 **多租户工作空间 (Workspaces)**：
  - 使用 `X-AMKR-Workspace` 请求头彻底隔离任务集合与指标统计。
  - **嵌入式面板 Key**（`amkr_ws_...`）：可将独立空间的任务管理与流向面板通过 `<iframe>` 安全无缝嵌入自研运维后台。
  - **项目专属推理 Key**（`amkr_ik_...`）：直接面向项目代码分发，空间强绑定且支持模型白名单限制，单 Key 泄漏不波及全局。
- 🔑 **受限访问密钥 (Access Keys)**：对外分发细粒度凭据（`amkr_ak_...`），可绑定允许使用的供应商列表与模型白名单；持有者可访问专属的只读用量看板（`/ui/guest.html`）。
- 🌐 **全协议栈与多模态兼容**：
  - OpenAI 兼容：`/v1/chat/completions`、`/v1/models`、`/v1/embeddings`、图像生成/编辑（`/v1/images/*`）、语音合成/转写/翻译（`/v1/audio/*`）、视频（`/v1/videos/*`）、文本重排（`/v1/rerank`）。
  - Claude Code 兼容：Anthropic 原生 `/v1/messages` 接口直通与格式映射。
  - OpenAI Codex 兼容：`/v1/responses` 接口原生转发。
  - 全链路 WebSocket 原生升级代理。
- 🎨 **可配置媒体协议适配 (Media Adapter)**：让只支持 `/v1/chat/completions` 的图片/视频上游（如 Flow2API）直接承接标准 OpenAI `/v1/images/generations`、`/v1/images/edits` 与兼容视频接口。按供应商默认与模型目标逐字段覆盖，支持恢复原生透传；内置通用与 Flow2API 参数/响应预设、SSRF 安全媒体下载、持久化异步视频任务与单请求链路追踪。默认完全原生透传，详见[媒体协议转换指南](<docs/MEDIA_ADAPTER.md>)。
- 📊 **多维监控与成本可视化**：
  - 实时监控 RPM、TPM、成功率、P95/平均延迟、流式首字耗时（TTFT）。
  - 全链路请求桑基流向图（工作空间 → 请求模型 → 真实模型 → 供应商 → 上游 Key → 上游模型）。
  - 状态监控页：按供应商 / 上游模型 / 上游 Key 铺开的健康色块矩阵（固定最近 12 小时、每格 15 分钟，成功率 / 首字延迟 / 缓存率三口径着色），配错误原因归因与模型明细。
  - 按 [LiteLLM](https://github.com/BerriAI/litellm) 与 [models.dev](https://models.dev) 中的原厂分组报价逐次估算 API 等效价值（USD）。
- 🔌 **一键客户端集成**：在 WebUI 中一键将本地 Claude Code、Codex、Pi Agent 接驳至 AMKR，支持无损自动回退。

---

## 🏛️ 系统架构

```text
┌────────────────────────────────────────────────────────────────────────┐
│                              API Clients                               │
│   Claude Code CLI  │  OpenAI SDK / LangChain  │  Codex  │  Web / Apps  │
└───────────────────────────────────┬────────────────────────────────────┘
                                    │ HTTP / WebSocket (Bearer / x-api-key)
                                    ▼
┌────────────────────────────────────────────────────────────────────────┐
│                     Auto Model Key Router (AMKR)                       │
│                                                                        │
│   ┌───────────────────────┐  ┌──────────────────────────────────────┐  │
│   │   Auth & Workspaces   │  │           Protocol Gateway           │  │
│   │  - Local Master Key   │  │  - /v1/chat/completions (OpenAI)     │  │
│   │  - Project Inf Keys   │  │  - /v1/messages (Claude Code)        │  │
│   │  - Guest Access Keys  │  │  - /v1/responses (Codex)             │  │
│   │  - Workspace Header   │  │  - /v1/embeddings, /v1/audio, etc.   │  │
│   └───────────┬───────────┘  └──────────────────┬───────────────────┘  │
│               │                                 │                      │
│               ▼                                 ▼                      │
│   ┌─────────────────────────────────────────────────────────────────┐  │
│   │                      Smart Routing Engine                       │  │
│   │  - Unified Model Resolver       - Task Router (Params Lock)     │  │
│   │  - Round-Robin / Priority       - Error Cooldown & 402 Breaker  │  │
│   └─────────────────────────────────┬───────────────────────────────┘  │
│                                     │                                  │
│         ┌───────────────────────────┴───────────────────────────┐      │
│         ▼                                                       ▼      │
│   ┌──────────────┐  ┌──────────────┐  ┌──────────────┐  ┌───────────┐  │
│   │ Embedded UI  │  │ SQLite Store │  │ Cost Engine  │  │ Health &  │  │
│   │  (WebUI:8000)│  │ (Zero-cgo DB)│  │ (models.dev) │  │ AutoProbe │  │
│   └──────────────┘  └──────────────┘  └──────────────┘  └───────────┘  │
└───────────────────────────────────┬────────────────────────────────────┘
                                    │ Upstream API Requests
                                    ▼
┌────────────────────────────────────────────────────────────────────────┐
│                           Upstream Providers                           │
│   Anthropic API   │   OpenAI API   │   DeepSeek API   │  SiliconFlow   │
└────────────────────────────────────────────────────────────────────────┘
```

---

## 📦 安装指南

推荐从 [GitHub Releases](https://github.com/Sparrived/auto-model-key-router/releases) 获取经过预编译签名的二进制产物（支持 Windows / macOS / Linux，涵盖 amd64 与 arm64）。

### 方式一：一键脚本安装

#### Linux / macOS

```bash
curl -fsSL https://raw.githubusercontent.com/Sparrived/auto-model-key-router/master/scripts/install.sh | sh
```

> 默认安装至 `/usr/local/bin`（若无 root 权限自动降级至 `~/.local/bin`）。支持通过环境变量指定版本与路径：
> ```bash
> curl -fsSL https://raw.githubusercontent.com/Sparrived/auto-model-key-router/master/scripts/install.sh | sh -s -- --version 8.2.2
> ```

#### Windows (PowerShell)

```powershell
irm https://raw.githubusercontent.com/Sparrived/auto-model-key-router/master/scripts/install.ps1 -OutFile "$env:TEMP\amkr-install.ps1"; & "$env:TEMP\amkr-install.ps1"
```

> 安装至 `%LOCALAPPDATA%\Programs\AutoModelKeyRouter\amkr.exe`，**无需管理员权限**并自动写入用户 PATH 环境变量。

---

### 方式二：Docker 容器化部署

AMKR 在 GitHub Container Registry (GHCR) 上提供多架构官方镜像，支持直接拉取：

```bash
docker run -d \
  --name amkr \
  -p 8000:8000 \
  -v amkr-data:/data \
  ghcr.io/sparrived/auto-model-key-router:latest \
  amkr --host 0.0.0.0 --serve-foreground --webui
```

> [!TIP]
> 容器化部署建议附加 `--no-ops` 参数以禁用宿主机级别的服务控制和配置覆写接口：
> ```bash
> docker run -d --name amkr -p 8000:8000 -v amkr-data:/data \
>   ghcr.io/sparrived/auto-model-key-router:latest \
>   amkr --host 0.0.0.0 --serve-foreground --webui --no-ops
> ```
> 获取容器内生成的本地鉴权 Key：
> ```bash
> docker exec amkr amkr --config /data/auto-model-key-router/router-config.json --get-key
> ```

---

### 方式三：从源码构建

构建需安装 **Go 1.24+**：

```bash
git clone https://github.com/Sparrived/auto-model-key-router.git
cd auto-model-key-router
go build ./cmd/amkr          # 编译产出 amkr (Windows 下为 amkr.exe)
./amkr --version
```

---

## 🚀 快速上手

### 1. 启动服务与 Web 控制台

```bash
amkr                 # 前台启动并自动在默认浏览器中打开 WebUI
amkr --no-open       # 启动服务但不自动弹出浏览器（适合无桌面或服务器环境）
amkr --serve         # 作为后台服务守护运行
```

首次运行会在系统应用缓存目录下自动生成配置文件 [router-config.json](<router-config.example.json>) 与初始本地管理 Key。默认服务监听地址为 `http://127.0.0.1:8000`，WebUI 入口为 `http://127.0.0.1:8000/ui/`。

获取本地管理凭据：
```bash
amkr --show-api-key
```

---

### 2. 通过 WebUI 进行可视化配置

打开 WebUI 即可直观进行全部路由策略管理：

| 模块 | 核心功能 |
| :--- | :--- |
| **供应商** | 添加 OpenAI、Anthropic、DeepSeek、SiliconFlow 等上游，配置每个 Key 与并发上限，并自动探测模型清单与可用路由 |
| **模型路由** | 配置统一对外别名（如 `gpt-4o`、`claude-3-7-sonnet`）、新建模型名称、绑定多供应商 Key 并指定 `round_robin` 或 `priority`；同一个名称下还能按端点族（文本 / 图像 / 嵌入 / 语音合成 / 语音识别 / 视频 / 重排）分别指定模型。列表第一项固定是 `unified-model`——**统一模型也在这里配置**：把 `unified-model` 映射到主选模型，并给各端点族单独分流 |
| **任务路由** | 为业务场景定义 `TASK_XXXXXX` 别名，并固化模型与采样超参数（温度、Top-P、思考强度等） |
| **工作空间** | 创建多租户工作空间，派发嵌入式面板 Key 与专属推理 Key |
| **访问密钥** | 为团队成员或测试系统生成受限 API Key，精确限定可调用的供应商与模型范围 |
| **客户端集成** | 一键自动写入 Claude Code、Codex、Pi Agent 的配置文件，即刻开始本地智能编程 |

---

### 3. 发送推理请求

#### 标准 OpenAI 兼容调用 (Chat Completions)

```bash
curl http://127.0.0.1:8000/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer amkr_your-local-api-key" \
  -d '{
    "model": "unified-model",
    "messages": [{"role": "user", "content": "你好，请用一句话介绍你自己！"}]
  }'
```

#### Tavily 搜索（多 Key 轮询）

在「供应商」中选择 **Tavily**（`https://api.tavily.com`），逐个添加不同名称的 Key。每次添加后勾选 `tavily-search` 并保存模型。官方地址通过 `GET /usage` 验证凭据，不发起付费搜索。在「模型路由」确认这些 Key 都绑定到 `tavily-search`，策略为 `round_robin`。

```bash
curl http://127.0.0.1:8000/search \
  -H "Authorization: Bearer $AMKR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"query":"Go 语言最新版本","max_results":3}'
```

客户端使用 AMKR 本地密钥，无需提供 Tavily Key 或 `model`。`POST /v1/search` 也可用。遇到限流（429）或额度用尽（432、402），网关会在请求预算内尝试下一把可用 Key；普通参数错误不会换 Key 重试。

#### 调用固化参数的任务路由 (`TASK_XXXXXX`)

```bash
curl http://127.0.0.1:8000/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer amkr_your-local-api-key" \
  -H "X-AMKR-Workspace: core-platform" \
  -d '{
    "model": "TASK_CODE_REVIEW",
    "messages": [{"role": "user", "content": "审查以下 Go 函数的并发安全性..."}]
  }'
```

> [!NOTE]
> 任务路由会强制使用服务端预设的 `temperature`、`top_p` 与 `reasoning_effort`，调用端传入的采样参数将被安全过滤，保证生成一致性。

#### Claude Code 原生协议调用 (`/v1/messages`)

```bash
curl http://127.0.0.1:8000/v1/messages \
  -H "Content-Type: application/json" \
  -H "x-api-key: amkr_your-local-api-key" \
  -H "anthropic-version: 2023-06-01" \
  -d '{
    "model": "claude-3-7-sonnet",
    "max_tokens": 1024,
    "messages": [{"role": "user", "content": "Hello via AMKR!"}]
  }'
```

---

## 🖼️ 图文全景展示

### 1. 模型路由与多 Key 故障转移

![模型路由管理](<docs/screenshots/routing.png>)

- **多目标绑定**：一个模型对外统一暴露，底层可绑定来自不同供应商（如 OpenAI 原厂、Azure、中转商）的多个 Key。
- **多种分流模式**：
  - `round_robin`：在健康节点间轮询分流负载。
  - `priority`：严格按照设定的优先级顺序请求，首选节点不可用时平滑切换备选。
  - `only_first`：固定仅使用首个可用 Key。
- **多模态名称映射**：上游不同服务商对同一模型的命名存在差异（如 `claude-3-7-sonnet-20250219` vs `claude-3-7-sonnet`），AMKR 允许对每个目标单独设定 `upstream_model`。

---

### 2. 供应商管理与独立 Key 能力探测

![供应商与 Key 能力探测](<docs/screenshots/providers.png>)

- **按 Key 细粒度探测**：即便属于同一供应商，不同账户 Key 的可用模型权限往往不同。AMKR 在添加或刷新时对每个 Key 发起独立探测，缓存各路由（OpenAI Chat、Anthropic Messages、Responses 等）的真实连通状态。
- **协议路由自定义**：针对非标准中转接口，可自由自定义入站路由映射（如 `v1/chat/completions`、`anthropic/` 等）。

---

### 3. 多租户工作空间与全链路流向图

![工作空间与桑基流向图](<docs/screenshots/workspaces.png>)

- **清晰的流量流向桑基图**：直观展示从 `工作空间` → `请求模型` → `实际模型` → `供应商` → `上游 Key` → `上游模型` 的完整链路分布，调用拓扑一目了然。
- **工作空间面板嵌入 (Panel Key)**：
  通过 `amkr_ws_...` 面板密钥，支持将独立工作空间的任务与用量控制台以 iframe 形式无缝嵌入至企业内部管控平台：
  ```html
  <iframe src="http://127.0.0.1:8000/ui/panel.html#k=amkr_ws_your-panel-key"
          width="100%" height="760" style="border:0; border-radius:12px;"></iframe>
  ```
  详情参考文档 [docs/PANEL.md](<docs/PANEL.md>) 与 [docs/WORKSPACE.md](<docs/WORKSPACE.md>)。
- **项目专属推理凭据 (Inference Key)**：
  交付 `amkr_ik_...` 给具体项目工程，无需暴露全局主 Key，支持配置只允许调用的模型白名单。

---

### 4. 客户端一键无缝接入

![客户端集成页面](<docs/screenshots/integrations.png>)

- **零配置接入 Claude Code**：一键将 AMKR 路由、鉴权与可用模型写入 `~/.claude/settings.json`，在终端输入 `claude` 即可无缝享受本地负载均衡与模型自由切换。
- **支持 Codex & Pi Agent**：自动识别本机环境，提供配置变更对比与一键安全回退机制。

---

### 5. 交互式多模型试验场 (Playground)

![模型试验场](<docs/screenshots/playground.png>)

- 内置全功能对话试验场，支持实时切换空间、模型别名与统一模型。
- 可调节系统提示词、温度、Top-P、流式开关与多模态输入，快速验证各 Key 的可用性与响应质量。

---

## ⚙️ 配置文件说明

AMKR 的核心配置文件为 JSON 格式（自动兼容迁移历史版本配置），完整参考见示例文件 [router-config.example.json](<router-config.example.json>)：

```json
{
  "config_version": 4,
  "host": "127.0.0.1",
  "port": 8000,
  "request_timeout": 60,
  "stream_first_byte_timeout": 60,
  "stream_idle_timeout": 60,
  "max_retries": 2,
  "key_failure_threshold": 2,
  "key_cooldown_seconds": 60,
  "key_balance_cooldown_seconds": 300,
  "quota_freeze_interval_seconds": 60,
  "quota_freeze_threshold_5h": 0,
  "quota_freeze_threshold_7d": 0,
  "quota_freeze_threshold_whitelist": [],
  "quota_freeze_policies": [],
  "local_api_key": "amkr_sec_prod_gateway_key",
  "webui_enabled": true,
  "ops_enabled": true,
  "providers": {
    "openai": {
      "base_url": "https://api.openai.com",
      "max_concurrency": 10,
      "keys": {
        "primary": { "api_key": "sk-proj-...", "max_concurrency": 4 },
        "backup": { "api_key": "sk-proj-...", "max_concurrency": 4 }
      }
    },
    "anthropic": {
      "base_url": "https://api.anthropic.com",
      "keys": {
        "production": { "api_key": "sk-ant-..." }
      }
    }
  },
  "models": {
    "claude-3-7-sonnet": {
      "aliases": ["claude-sonnet-latest"],
      "routing_mode": "priority",
      "targets": [
        { "provider": "anthropic", "key": "production", "upstream_model": "claude-3-7-sonnet-20250219" }
      ]
    },
    "gpt-4o": {
      "routing_mode": "round_robin",
      "targets": [
        { "provider": "openai", "key": "primary", "upstream_model": "gpt-4o" },
        { "provider": "openai", "key": "backup", "upstream_model": "gpt-4o" }
      ]
    }
  },
  "unified_model": {
    "default": { "primary": { "model": "claude-3-7-sonnet", "key": null } },
    "embeddings": { "primary": { "model": "text-embedding-3-small", "key": null } }
  },
  "tasks": {
    "TASK_CODE_REVIEW": {
      "display_name": "代码审查与架构分析",
      "model": "claude-3-7-sonnet",
      "fallback_model": "gpt-4o",
      "params": { "temperature": 0.2, "top_p": 0.95, "reasoning_effort": "high" }
    }
  },
  "workspaces": {
    "core-platform": {
      "api_key": "amkr_ws_...",
      "inference_key": "amkr_ik_...",
      "models": ["claude-3-7-sonnet", "gpt-4o"]
    }
  }
}
```

<details>
<summary><b>🔍 查看配置核心字段说明表</b></summary>

| 字段名 | 类型 | 说明 |
| :--- | :--- | :--- |
| `host` / `port` | string / int | 服务监听的 IP 与端口（默认 `127.0.0.1:8000`） |
| `local_api_key` | string | 本地网关管理与主代理凭据（以 `amkr_` 开头） |
| `request_timeout` | int | 普通非流式请求超时时间（秒，默认 60） |
| `stream_first_byte_timeout` | int | 流式响应首包接收等待超时（秒，默认 60） |
| `stream_idle_timeout` | int | 流式数据块之间最大空闲间隔（秒，默认 60） |
| `key_cooldown_seconds` | int | 常规网络或可重试错误导致 Key 冷却的持续时间（秒，默认 60） |
| `key_balance_cooldown_seconds` | int | 欠费/余额耗尽时的初始熔断冷却时长（秒，默认 300，阶梯翻倍最高至 30 分钟） |
| `quota_freeze_interval_seconds` | int | 账号额度冻结的后台巡检间隔（秒，默认 60；`0` 关闭整套机制，不影响已有冻结按内置计时器到期或手工解冻） |
| `quota_freeze_threshold_5h` | number | 5h 窗口的剩余比例底限（0..1，默认 0 = 关闭）；`remaining <= 该值` 时提前冻结对应 Key，并在窗口 `reset_at` 自动解冻 |
| `quota_freeze_threshold_7d` | number | 7d 窗口的剩余比例底限（0..1，默认 0 = 关闭）；规则同上 |
| `quota_freeze_threshold_whitelist` | string[] | 达到上述底限后仍允许继续使用的模型名（真实 ID 或别名，默认为空）；只豁免提前冻结，额度硬性耗尽后所有模型都会停用 |
| `quota_freeze_policies` | object[] | 账号级冻结策略覆盖：`{scope, target, enabled, threshold_5h, threshold_7d, whitelist}`；`scope` 为 `cpa_instance`（target=实例 ID）或 `subscription`（target=`provider/key`），未填字段继承全局默认，`enabled=false` 关闭该账号自动冻结 |
| `ops_enabled` | bool | 是否启用宿主机运维接口（日志读取、服务注册、客户端配置改写；容器环境建议设为 `false`） |
| `webui_enabled` | bool | 是否挂载内置 Web 管理控制台 |
| `log_level` | string | 日志文件的级别：`debug` / `info` / `warning` / `error`（大小写不敏感，`warn` 等价 `warning`，默认 `info`）。默认级别会滤掉 WebUI 轮询（`/metrics`、`/ui/*`）这类 2xx / 3xx 访问日志，但仍会写入真实上游调用、额度冻结/解冻等状态变化、以及 4xx / 5xx 访问日志；改成 `debug` 可把被滤掉的访问日志一并写进 `log_file_path` |
| `providers.<id>.max_concurrency` | int / null | 该供应商**所有 Key、所有模型**上同时在途的上游请求上限；缺省、`null` 或 `0` 表示不限制 |
| `providers.<id>.keys.<key>.max_concurrency` | int / null | 该上游 Key 同时在途的请求上限，同一把 Key 被多个模型引用时共用一个计数；缺省、`null` 或 `0` 表示不限制。同时启用两级上限时，该供应商**启用中**的 Key 的上限之和不得大于供应商上限，否则配置校验失败 |
| `providers.<id>.media_adapter` | object | 供应商级默认媒体协议适配（`image_generation` / `image_edit` / `video_generation` / `profile` 等）；未配置为原生透传 |
| `models.<id>.targets[].media_adapter` | object | 路由目标级媒体协议覆盖，优先级高于供应商默认；显式 `"native"` 取消继承的转换 |

</details>

### 媒体协议转换（Chat Completions 适配图片 / 视频接口）

当上游只提供 `/v1/chat/completions` 而不提供 `/v1/images/generations`、`/v1/images/edits` 或 `/v1/videos` 时（例如 Flow2API），无需额外部署转换服务，在 AMKR 内按目标启用 `chat_completions` 适配即可。客户端仍使用标准 OpenAI 媒体接口。

- **配置优先级**：路由目标 `media_adapter` > 供应商 `media_adapter` > 系统默认 `native`。未配置字段表示继承；显式 `"native"` 表示禁用继承的转换；管理保存自动校验枚举与冲突、更新 `config_revision` 并热生效，保留其他字段，兼容配置导入导出与自动备份。
- **绝不盲目重试**：协议由配置决定，绝不因为收到 404 临时换协议重试。已进入 `chat_completions` 适配的请求单次逻辑生成最多向选定上游提交一次，参数不支持（`mask`、超限 `n`、固定比例冲突等）在发上游前返回 400；解析或下载失败不会触发换 Key/换模型二次扣费，也不会误判为上游 Key 失效而冷却。

#### 完整配置示例（Flow2API 图片 + 视频 + 原生混合路由）

以下示例使用占位地址 `http://127.0.0.1:8001` 与占位密钥 `sk-upstream-placeholder`：

```json
{
  "providers": {
    "flow-local": {
      "base_url": "http://127.0.0.1:8001",
      "media_adapter": {
        "image_generation": "chat_completions",
        "image_edit": "chat_completions",
        "video_generation": "chat_completions",
        "profile": "flow",
        "response_parser": "auto",
        "video_task_mode": "default"
      },
      "keys": {
        "main": { "api_key": "sk-upstream-placeholder", "enabled": true }
      }
    }
  },
  "models": {
    "flow-banana-3": {
      "targets": [
        { "provider": "flow-local", "key": "main", "upstream_model": "nano-banana-3" }
      ]
    },
    "flow-banana-2.1-portrait": {
      "targets": [
        { "provider": "flow-local", "key": "main", "upstream_model": "gemini-3.1-flash-image-portrait" }
      ]
    },
    "flow-omni-1.2-flash": {
      "targets": [
        {
          "provider": "flow-local",
          "key": "main",
          "upstream_model": "omni-1.2-flash",
          "media_adapter": { "video_task_mode": "default" }
        }
      ]
    }
  }
}
```

混合路由（同一模型不同目标分别走原生与 Chat 转换）示例：

```json
{
  "models": {
    "mixed-image": {
      "routing_mode": "round_robin",
      "targets": [
        { "provider": "openai", "key": "primary", "upstream_model": "gpt-image-1", "media_adapter": { "image_generation": "native" } },
        { "provider": "flow-local", "key": "main", "upstream_model": "nano-banana-3", "media_adapter": { "image_generation": "chat_completions", "profile": "flow" } }
      ]
    }
  }
}
```

#### 调用示例

```bash
# JSON 文生图
curl -X POST http://127.0.0.1:8000/v1/images/generations \
  -H "Authorization: Bearer your-local-api-key" \
  -H "Content-Type: application/json" \
  -d '{"model":"flow-banana-3","prompt":"一只戴着橙色围巾的黑色小猫","n":1,"size":"1024x1024","response_format":"url"}'

# multipart 图片编辑（支持多图、字段顺序任意）
curl -X POST http://127.0.0.1:8000/v1/images/edits \
  -H "Authorization: Bearer your-local-api-key" \
  -F "image=@./input.png" \
  -F "prompt=把橙色圆形修改为橘猫头像" \
  -F "model=flow-banana-3"

# 视频异步提交 -> 查询 -> 下载（也可加 ?wait=true 同步等待完成）
curl -X POST http://127.0.0.1:8000/v1/videos \
  -H "Authorization: Bearer your-local-api-key" \
  -H "Content-Type: application/json" \
  -d '{"model":"flow-omni-1.2-flash","prompt":"一只黑色小猫坐在窗台上","seconds":4,"size":"1280x720"}'
curl http://127.0.0.1:8000/v1/videos/<任务ID> -H "Authorization: Bearer your-local-api-key"
curl http://127.0.0.1:8000/v1/videos/<任务ID>/content -H "Authorization: Bearer your-local-api-key" -o output.mp4
```

#### 关键限制与参数映射速览

- `size` 只映射宽高比（如 `1024x1024 -> 1:1`、`1536x1024 -> 3:2`、`1024x1536 -> 2:3`），不承诺精确像素；固定宽高比模型与请求 `size` 冲突返回 400 `size_conflict`。
- 绝不自动把 `quality` 升级成高清放大积分档位：Flow 预设只放行 `auto`/`standard`/`low`，拒绝会被上游转成 2K/4K 放大的 `medium`/`high`/`hd`。
- 通用预设默认 `n=1`（不支持 `n>1` 时明确 400，不静默少给也不拆成多次请求）；Flow 预设支持 `n=1..4`。
- `mask`、`background: "transparent"`、`output_format: "webp"`、视频 `negative_prompt` 与显式 `enable_audio` 均明确拒绝（400），不静默丢弃语义。参考图按真实魔数识别 PNG/JPEG/WebP（及 GIF），限制单张/总量/张数。
- 响应解析支持 Markdown 图片、`data:image` Base64、结构化图片块、多结果、`urls` 数组与独立图片 URL；保留签名 URL query 原样；不读取 `reasoning_content`，不把普通帮助链接当图片。`b64_json` 下载走严格 SSRF 防护（内网/metadata 拦截、逐跳重定向检查、防 DNS 重绑定、不携带任何凭据）；`response_format=url` 遇到仅 Base64 结果时明确提示改用 `b64_json`。
- 异步视频使用有界队列与受控并发，成品保存在私有目录并需原调用凭据鉴权下载；不保存上游凭据或签名 URL 到数据库。重启时已开始的 `in_progress` 任务标记失败（`interrupted`）绝不重投，`queued` 任务继续；支持 `Idempotency-Key` 与不同 Access Key / 工作空间隔离。原生异步视频供应商保持原生行为，本地任务 ID 统一用 `video_amkr_` 前缀避免冲突。
- **回滚**：WebUI 或管理 API 传 `media_adapter: null`（清默认）或将字段设为 `"native"` 即可即时恢复原生透传；详见[兼容性、回滚与故障排查](<docs/MEDIA_ADAPTER.md>)。

完整参数表、管理 API 示例、安全模型、错误码表与排障步骤见 **[docs/MEDIA_ADAPTER.md](<docs/MEDIA_ADAPTER.md>)**。

---

## 🛠️ CLI 常用命令参考

AMKR 提供强大的命令行工具集，可在无桌面终端或脚本环境中完成全部管理工作：

| 操作分类 | 常用命令 | 详细说明 |
| :--- | :--- | :--- |
| **服务运行** | `amkr` | 前台运行并唤起浏览器 WebUI（若已在运行则直接打开页面） |
| | `amkr --no-open` | 前台运行，不自动打开浏览器 |
| | `amkr --serve` | 以后台守护进程模式启动服务 |
| | `amkr --status` | 检查后台守护进程运行状态与 PID |
| | `amkr --stop` | 优雅停止后台运行的 AMKR 进程 |
| **凭据与地址** | `amkr --show-api-key` | 打印当前生效的本地鉴权 Key（别名：`--get-key`） |
| | `amkr --show-address` | 输出当前监听的实际基地址与端口 |
| | `amkr --show-config` | 输出当前配置摘要（供应商、模型与路由模式） |
| **系统服务管理** | `amkr --install-service` | 一键注册为开机自启系统服务（Windows 任务计划 / Linux systemd） |
| | `amkr --service start` | 启动系统服务 |
| | `amkr --service status` | 查看系统服务运行状态 |
| | `amkr --service restart` | 重启系统服务 |
| | `amkr --service uninstall`| 卸载并注销系统服务 |
| **统一模型操控** | `amkr --show-unified-model` | 查询当前 `unified-model` 指向的目标与状态 |
| | `amkr --switch-model <id>` | 命令行快速将 `unified-model` 切换至指定真实模型 |
| | `amkr --switch-key auto` | 将 `unified-model` 的绑定制切回自动轮询模式 |
| **版本与维护** | `amkr --check-update` | 检查 GitHub Releases 最新版本（内置镜像回退加速） |
| | `amkr --version` | 打印当前构建版本号与 commit 信息 |

> 完整参数选项与高级用法请参阅 [docs/CLI.md](<docs/CLI.md>)。

---

## 📡 HTTP & WebSocket API 概览

| 类别 | 端点路径 | 请求方法 | 说明 |
| :--- | :--- | :--- | :--- |
| **健康状态** | `/health` | `GET` | 检查服务可用性、版本与特性开关（无需鉴权） |
| **模型清单** | `/v1/models` | `GET` | 获取所有已配置且至少有一把启用 Key 的对外模型清单；额度冻结不改变清单，冻结 Key 上的调用返回 503 |
| **OpenAI 兼容** | `/v1/chat/completions` | `POST` | 对话补全，支持流式 SSE、工具调用与推理思维链 |
| | `/v1/embeddings` | `POST` | 向量嵌入生成 |
| | `/v1/images/*` | `POST` | 图像生成与编辑（默认原生透传；按目标配置可转换上游 Chat Completions） |
| | `/v1/audio/*` | `POST` | 语音合成（TTS）、转写（STT）与翻译 |
| | `/v1/videos/*` | `POST` / `GET` | 视频生成与状态轮询/内容下载（默认原生透传；Chat 适配目标提供本地持久化异步任务） |
| | `/v1/rerank` | `POST` | 文档相关性重排序 |
| Tavily | `/search`、`/v1/search` | `POST` | 搜索，默认路由 `tavily-search` |
| **Claude Code** | `/v1/messages` | `POST` | Anthropic Messages 协议，支持流式与缓存 Token 统计 |
| **Codex 兼容** | `/v1/responses` | `POST` | OpenAI Responses 协议直通 |
| **指标与事件** | `/metrics` | `GET` | 实时速率（RPM/TPM）与窗口统计指标 |
| | `/metrics/series` | `GET` | 时间序列数据（支持时序图表聚合） |
| | `/metrics/requests` | `GET` | 最近请求调用明细（包含延迟、Token、来源与状态码） |
| | `/ws/events` | `GET` | WebSocket 实时运行事件流订阅 |
| **管理接口** | `/api/*` | 各种 | 供应商、Key、模型、任务路由、工作空间及设置的 RESTful CRUD |

> 详细的请求体契约与字段定义请参阅 [docs/API.md](<docs/API.md>)。

---

## 🔒 安全与生产部署建议

- **严格保护本地凭据**：`local_api_key` 是 AMKR 的最高管理凭据。切勿将包含真实凭据的配置文件提交至公共代码仓库。
- **容器与公共网络加固**：
  - 监听 `0.0.0.0` 时，必须确保 `local_api_key` 不为空，并配置防火墙策略。
  - 在 Docker 容器或反向代理后部署时，请附带 `--no-ops` 参数，关闭本机日志读取、服务控制及客户端配置改写能力。
- **外部租户最小权限原则**：
  - 严禁将主凭据分发给外部使用者或普通脚本，应当通过 WebUI 创建专门的 **访问密钥 (Access Keys)** 或 **项目推理 Key (Inference Keys)**，并限定允许使用的模型与供应商。
- **第三方后台嵌入安全**：
  - 嵌入工作空间控制台必须使用专用 **面板 Key (`amkr_ws_...`)**，该 Key 仅允许查看和修改对应空间的任务与统计，杜绝越权访问 `/v1/*` 推理或全局配置。
- **单价估算隐私保证**：
  - AMKR 定期从 `raw.githubusercontent.com/BerriAI/litellm` 和 `models.dev/api.json` 拉取公开目录，此过程**不上传**本地配置、Key、请求内容或用量统计。离线冷启动没有报价时费用显示为 `—`，路由与代理不依赖目录。

---

## 💻 开发者指南

### 本地编译与运行测试

```bash
# 克隆仓库并构建
git clone https://github.com/Sparrived/auto-model-key-router.git
cd auto-model-key-router
go build ./cmd/amkr

# 运行完整单元测试套件
go test ./...

# 前端开发（Node.js 22+；运行时仍不需要 Node）
cd web
npm ci
npm run dev      # 默认代理到 http://127.0.0.1:18900，可用 AMKR_DEV_TARGET 改目标
npm test         # Vitest
npm run build    # 更新仓库根 webui/，产物需一并提交
```

---

## 📚 延伸阅读与开发文档

- [完整使用教程 (USAGE.md)](<docs/USAGE.md>)：详细的按步指引、高级路由规则与场景实战
- [CLI 命令行参考 (CLI.md)](<docs/CLI.md>)：完整的命令行参数列表与示例
- [HTTP API 接口参考 (API.md)](<docs/API.md>)：RESTful 管理接口与数据模型定义
- [多租户工作空间设计说明 (WORKSPACE.md)](<docs/WORKSPACE.md>)：多租户隔离与架构设计原委
- [媒体协议转换指南 (MEDIA_ADAPTER.md)](<docs/MEDIA_ADAPTER.md>)：图片/视频 Chat 协议适配配置、参数映射、安全下载、异步任务与排障
- [嵌入式工作空间面板说明 (PANEL.md)](<docs/PANEL.md>)：iframe 集成规范与消息契约
- [订阅制账号额度调研笔记 (SUBSCRIPTION-QUOTA.md)](<docs/SUBSCRIPTION-QUOTA.md>)：CPA 与订阅型账号配额机制分析
- [更新历史记录 (CHANGELOG.md)](<CHANGELOG.md>)：各版本发布详情与变更日志

---

## 📄 开源许可证

本项目基于 [MIT 许可证](<LICENSE>) 开源。欢迎提交 Issue 与 Pull Request！
