# Auto Model Key Router 使用教程

本文是一份从零开始的完整使用教程，覆盖安装、配置模型与 Key、启动服务、发送请求、查看统计与成本估算、访问密钥、统一模型切换、任务路由，以及 Claude Code / Codex / Pi Agent 接入。

如果只想查 CLI 参数或 HTTP API 字段，请参考 [`CLI.md`](CLI.md) 和 [`API.md`](API.md)。

---

## 1. 适用场景

Auto Model Key Router（简称 AMKR）是一个本地 OpenAI-compatible API 路由服务。它适合：

- 给同一个模型配置多个上游 API key，并自动分流。
- 在某个 key 限流、鉴权失败或上游异常时自动切换到其他 key。
- 给 Claude Code、Codex、Pi Agent 或其他 OpenAI-compatible 客户端提供一个稳定的本地入口。
- 使用固定模型名 `unified-model`，在路由器里随时切换真实模型或指定 key，避免反复改客户端配置。
- 为不同任务固化模型与采样参数：客户端传 `TASK_XXXXXX`，由路由器决定用哪个模型、用什么参数。
- 统计本地调用、工作空间调用、访问密钥调用、重试、状态码、token 和耗时。

---

## 2. 安装

`amkr` 是单一静态二进制（Windows / macOS / Linux，amd64 + arm64），没有运行时依赖。
推荐从 GitHub Releases 下载预编译产物，安装脚本会校验 sha256 后再落盘；也可以本地
`go build ./cmd/amkr` 自行构建。完整步骤见 [README 的「安装」一节](../README.md#安装)。

一行安装（Linux / macOS）：

```bash
curl -fsSL https://raw.githubusercontent.com/Sparrived/auto-model-key-router/master/scripts/install.sh | sh
```

Windows PowerShell：

```powershell
irm https://raw.githubusercontent.com/Sparrived/auto-model-key-router/master/scripts/install.ps1 -OutFile "$env:TEMP\amkr-install.ps1"; & "$env:TEMP\amkr-install.ps1"
```

装完确认：

```bash
amkr --version
auto-model-key-router --version
```

两个名字指向同一份程序。一行脚本默认装到 `/usr/local/bin`，没有写权限时退回
`~/.local/bin`；Windows 上装到 `%LOCALAPPDATA%\Programs\AutoModelKeyRouter\amkr.exe`，
不需要管理员权限。若提示找不到命令，把该目录加进当前用户 PATH 并**重新打开终端**——
PATH 变化不会自动刷新已经打开的终端、IDE 或系统服务进程。

给外部使用者分发凭据不需要任何额外安装步骤或可选依赖：在配置里加一段 `access_keys`，或在
WebUI 的「访问密钥」页新建一把即可（见 [第 15 节](#15-使用访问密钥)）。

---

## 3. 准备配置文件

### 3.1 默认配置路径

不传 `--config` 时，AMKR 默认读写系统缓存目录中的 `router-config.json`：

| 系统 | 默认目录 |
| --- | --- |
| Windows | `%LOCALAPPDATA%\AutoModelKeyRouter\` |
| macOS | `~/Library/Caches/AutoModelKeyRouter/` |
| Linux | `${XDG_CACHE_HOME:-~/.cache}/auto-model-key-router/` |

首次启动时，如果配置文件不存在，程序会自动创建空配置，并生成本地鉴权 Key。

### 3.2 项目目录配置

如果你想把配置放在当前目录，复制示例配置即可：

```bash
# Windows PowerShell / CMD
copy router-config.example.json router-config.json

# macOS / Linux
cp router-config.example.json router-config.json
```

后续命令统一加上：

```bash
--config router-config.json
```

### 3.3 最小可用配置

一个可工作的配置至少需要：

- `host` / `port`：本地监听地址和端口。
- `local_api_key`：客户端访问本地代理时使用的鉴权 Key；留空表示不启用本地鉴权，不推荐暴露到非可信网络。
- `providers`：供应商（含 `base_url`）及至少一个 `keys`（供应商级 API Key）。
- `models`：模型列表；每个模型至少有一个 `targets[]`，通过 `{provider, key, upstream_model}` 绑定一个供应商 Key。可选 `aliases`（额外的可调用名，与模型 ID 一起出现在 `/v1/models`）；`upstream_model` 是发给上游的名字，不可调用（见 [对外名称与上游名称](#对外名称与上游名称)）。

示例：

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
  "local_api_key": "amkr_your-local-api-key",
  "providers": {
    "openai": {
      "base_url": "https://api.openai.com",
      "keys": {
        "main": {"api_key": "sk-your-first-upstream-key"},
        "backup": {"api_key": "sk-your-second-upstream-key"}
      }
    }
  },
  "models": {
    "gpt-4o-mini": {
      "aliases": ["fast-mini"],
      "routing_mode": "round_robin",
      "reasoning_effort": "medium",
      "targets": [
        {"provider": "openai", "key": "main", "upstream_model": "gpt-4o-mini"},
        {"provider": "openai", "key": "backup", "upstream_model": "gpt-4o-mini"}
      ]
    }
  },
  "unified_model": {
    "default": {
      "primary": {"model": "gpt-4o-mini", "key": null}
    }
  }
}
```

> 注意：`local_api_key` 是调用 AMKR 本地服务的 Key；`providers.*.keys.*.api_key` 是 AMKR 转发到上游时使用的真实供应商 Key；`targets[]` 的 `key` 引用同供应商下已声明的 Key，`upstream_model` 是发送给上游的模型名（不写则默认为本地模型 ID）。v1/v2/v3 的旧格式配置会在加载时自动迁移到 v4 并写回。

### 3.4 请求与流式超时

聊天模型可以正常结束而不发言。此时「概览」请求流显示「成功 · 空输出」，用量仍按上游返回值统计。
AMKR 不因正常静默而重试、切换备选或冷却 Key。若客户端自身把空文本当异常，仍需在客户端调整重试条件。
只收到 `[DONE]` 或连接未正常完成时仍算异常，详见[协议说明](API.md)。

- `request_timeout` 控制连接建立、请求写入和非流式请求。
- `stream_first_byte_timeout` 默认 60 秒，从发起流式上游请求开始，覆盖等待响应头和第一块响应体的总时间。
- `stream_idle_timeout` 默认 60 秒，控制收到第一块后相邻响应块的最大等待时间。

三个值都应大于 0。流式响应头返回前超时时，下游响应尚未建立，AMKR 会按现有重试策略切换 Key；下游流建立后发生首块或空闲超时时，只结束当前流，不会自动重放请求，以免产生重复事件、重复计费或非幂等工具调用。可在 WebUI 的 **设置 → 超时配置** 中统一修改这三个值。

### 3.5 日志级别

`log_level` 决定写进日志文件（配置项 `log_file_path`）的最低级别，取值 `debug` / `info` / `warning` / `error`：大小写不敏感，`warn` 等价 `warning`，缺省 `info`。

缺省的 `info` 已经滤掉了最占篇幅的噪声——WebUI 每秒轮询 `/metrics`、`/ui/*` 产生的 2xx / 3xx 访问日志降到 `debug`，不写进文件；留在文件里的是真实的上游调用、4xx（调用方配错，例如路径或 Key 写错）和 5xx（服务端故障）。要确认「请求到底有没有打到 AMKR」时，把 `log_level` 临时调成 `debug`，2xx / 3xx 的访问日志就会跟着落盘。

`log_level` 在启动时生效。运行中改配置也不需要重启：配置热重载会把新级别同步到日志文件。热重载与其它配置项共用同一套机制——由**动态请求**触发（`/v1/*` 推理请求、`/health`、`/metrics`，以及多数 `/ui/*.json` 面板数据接口），下一次这类请求之后新级别即生效。纯静态页面资源与 `/api/*` 管理接口（如 `/api/logs`、保存配置本身）不触发；也就是说，改完配置刷新一次 WebUI 概览页，级别就已经切过去了（概览页本身就在轮询会触发的接口）。

---

## 4. 用 WebUI 配置和管理

启动服务后会自动打开 WebUI：

```bash
amkr --config router-config.json
```

不加 `--config` 时会管理默认缓存目录中的配置。也可以手动访问
`http://127.0.0.1:8000/ui/`。终端交互界面已随 Python 版退役，WebUI 是唯一的界面。

WebUI 里最常用的页面：

| 页面 | 主要用途 |
| --- | --- |
| 概览 / 用量统计 / 工作空间 / 服务日志 / 成本 | 运行状态、请求明细、各空间用量与流向图、日志、原厂分组价格估算 |
| 账号资源 | 跨来源查看、搜索和管理 CPA 账号、直接订阅与普通供应商 Key，查看额度和冻结（[4.1](#41-账号资源与订阅管理)、[4.2](#42-额度用尽后自动冻结-key)） |
| 订阅管理 | 管理外部与托管 CPA 实例、组件、授权凭据、套餐摘要、账号池用量与实例级策略 |
| 供应商 | 添加供应商与 Key、管理 Key、刷新能力探测（可按 Key 与端点范围）、设置 Base URL / 路由 |
| 模型路由 | 管理模型别名（对外名称）、路由模式，把供应商 Key 绑定/解绑到模型、修改每条目标的上游模型名、把目标移到其它路由；**新建模型名称**，并给每个名称按端点族（文本/图像/嵌入/语音合成/语音识别/视频/重排）配置各自的模型。删除一条路由（或把它的目标删空并保存）会解绑它引用的 Key，并删掉其中不再被任何模型绑定的 Key（仍被其他路由使用的 Key 原样保留）。列表第一项固定是 `unified-model`，统一模型就在这里配置（不在单独页面里），见 [第 8 节](#8-统一模型-unified-model) |
| 任务路由 | 维护任务路由，以及任务工作空间的切换、改名与删除（[第 9 节](#9-任务路由)） |
| 访问密钥 | 给外部使用者分发受限凭据：新建（明文只显示一次）、改名、启停、改供应商/模型清单、轮换与删除（[第 15 节](#15-使用访问密钥)） |
| 集成 | 让本机的 Claude Code / Codex / Pi Agent 通过 AMKR 统一入口发请求，可应用与回退 |
| 设置 | 监听地址、端口、本地鉴权、请求超时、服务控制与注册、配置迁移、WebUI 开关、版本更新 |

推荐的新手流程：

1. 进入 **供应商**，添加供应商 ID、Base URL 和第一个 API Key；AMKR 会自动探测这个新 Key 可服务的模型，多选后自动建立本地模型并完成绑定（同一供应商以后再添加 Key 也会只探测该新 Key，互不复用探测结果）。
2. 给同一模型继续添加 Key，或给模型绑定其他供应商的 Key：进入 **模型路由** 选择模型，调整 Key 绑定；需要新的对外名称时点右上角 **添加模型名称**。
3. 在 **模型路由** 里选中第一项 `unified-model`，把统一模型指向该模型；同一处还能给图像、嵌入、语音等各端点族分别指定模型。
4. 进入 **设置 → 服务控制**，启动或注册本地路由服务。
5. 用客户端请求 `http://127.0.0.1:8000/v1/...`，模型名可以写真实模型、别名、`unified-model` 或任务名 `TASK_XXXXXX`。

> **能力探测与缓存（按 Key 独立）**：探测缓存按 Key 保存（磁盘为 `providers.<id>.keys.<key>.capabilities`，含该 Key 的模型清单 `models`、各路由可用性 `route_status`、`errors` 与 `checked_at`）。同一供应商的不同 Key 能访问的模型集可能不同（如免费/付费额度、不同订阅），所以每次添加 Key 时只探测这个新 Key，结果不复用、不折叠。
>
> 手动刷新：在 **供应商** 页选择刷新能力探测，可刷新全部 Key 或指定 Key（指定后可再选端点范围：全部路由模式 / 仅 Chat (openai) / 仅 Messages (anthropic) / 仅 Responses）。刷新只更新探测缓存，不会改动模型与绑定；管理 API 对应入口见 [`docs/API.md`](API.md) 的 probe 接口。

### 4.1 账号资源与订阅管理

**监控 → 账号资源**（`#/accounts`）按账号或 Key 展示。搜索与状态、来源筛选可以组合使用。
**配置 → 订阅管理**（`#/subscriptions`）只管理 CPA。点击订阅表中的账号可定位到对应资源卡片，
点击资源卡片上的实例名可返回该实例。两页共用读数；账号资源不会读取实例管理密钥清单。

- **CPA 账号**——来自外部或本机托管的 [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) 实例；
- **普通供应商 Key**——查看关联模型、启停与解冻。启用仅代表配置状态，不代表已探测成功。已关联 CPA 实例或已列为直接订阅的资源不重复展示；
- **订阅类供应商**——OpenCode Go、Command Code 这类**按订阅计费、用量接口就用同一把
  `api_key`** 的供应商。

**怎么配 CPA**：进入 **订阅管理 → 管理实例**，为每个 CPA 填实例 ID、名称、地址（如
`http://127.0.0.1:8317`）与**管理密钥**。管理密钥是 CPA 管理面（`/v0/management/*` 与 `/v8/management/*`）的密钥，
不是模型调用 key——两者混用会拿到 `401`。清单也可以直接写在配置文件的顶层 `cpa_instances`
键里，管理 API 见 [`docs/API.md`](API.md) 的「CPA 账号资源接口」。

<a id="cpa-worker"></a>

**可选：由 AMKR 托管本机 SDK Worker**。外部实例无需改动。Worker 是独立 Go 模块，使用 `worker/cpa/go.mod` 锁定的
CLIProxyAPI SDK，不是官方 CLI 可执行文件。根模块的 `go build ./...` 不会构建它。
在 **订阅管理 → 运行组件** 可选择随附包或独立包；版本、持久卷和回退操作见[双通道更新](UPDATES.md)。
旧随附操作仍须先全部停止（含等待重启的实例）；独立更新可先排空、再按原集合恢复。安装目录须可写、可执行并支持硬链接。可离线回滚上一版二进制，
不回退凭据和配置；操作前自行备份。尚无匹配发行资产、缺少摘要或离线时，可在仓库根目录手工构建
（需要 Go 1.26.10；Windows 输出名加 `.exe`）：

```sh
go -C worker/cpa build -trimpath -o amkr-cpa-worker .
```

原生部署将产物放到 **AMKR 可执行文件同目录**，Docker 使用配置目录下 `cpa-workers/.component/` 的持久文件，目录只允许可信用户写入。使用非空主密钥登录管理页即可操作，支持通过 HTTPS 反向代理访问，无需另开运维接口。
在 **订阅管理 → 添加 CPA 实例** 选择托管，填写实例 ID，按需勾选「下次随 AMKR 启动」「同时创建同名供应商」。
AMKR 自动选取空闲回环端口并生成两把独立密钥。创建后实例处于停止状态，可直接在卡片上启动，无需重启网关。
端口不会预留，启动时若被占用会报错。不会接管遗留同名数据目录，不自动打开采集、导入模型或修改选路。
若勾选供应商绑定，推理密钥会按现有供应商管理权限可见；发生同名供应商冲突时整次创建取消。
新建的 `worker` 推理密钥默认停用，确认实例运行后再到供应商页启用。停止前请先停用该密钥，
不要在实例停止期间发起探测：供应商不会跟随进程自动切换，空闲端口可能被其他程序复用。

也可手动在 `cpa_instances` 内添加下列条目，替换两个占位符后重启 AMKR。两把密钥分别随机生成、不能相同，
各 32–64 个可见 ASCII 字符（不含空格）。实例 ID 限 1–64 个小写字母、数字、连字符，不用设备保留名。

```json
"claude-main": {
  "worker": true,
  "auto_start": false,
  "base_url": "http://127.0.0.1:18317",
  "management_key": "替换成独立管理密钥",
  "worker_api_key": "替换成独立推理密钥",
  "collect_usage": false
}
```

每个实例使用独立的空闲回环端口（1024–65535）。在 **订阅管理** 启动、停止或重启；`auto_start` 为真时
随 AMKR 启动，`--no-ops` 不再阻止托管实例自启或管理。停止或重启会打断在途请求。AMKR 关闭时回收子进程，不删除凭据。
修改绑定、删除实例前先停止，再改本机文件并重启 AMKR，热重载不会接管新进程。

实例目录为 AMKR 配置目录下的 `cpa-workers/<ID>/`。每次启动重新生成 `config.yaml`，含明文推理密钥；
妥善保护配置、备份与目录权限。不要与外部实例共用可写凭据目录。托管模式禁用外部插件、CPA 管理面板及配置热载，
依赖插件的主动额度查询可能不可用。SDK 可自行访问模型目录等上游服务，并非离线运行。

1. **管理凭据**：启动实例后选择 Claude 或 Codex，手动打开官方授权页。
   回调临时监听 Worker 所在机器 `127.0.0.1` 的 54545（Claude）或 1455（Codex）端口；远程浏览器无法自动回调时，在原对话框补交本次完整回调地址。
   不要分享授权链接、凭据或回调地址。重新授权同一身份可能更新原凭据。也可导入单个标准 Claude/Codex JSON
   文件（页面上限 128 KiB，不支持自定义代理等字段）。删除不可撤销，先备份；页面导入不能覆盖同名文件，
   删除后请改用新文件名，避免用量混入旧账号。完成后重启该实例以加载变更。
2. **发现模型**：勾选最多 100 个模型，可加本地名称前缀。导入复用地址与推理密钥均匹配的绑定；没有匹配时
   可确认新建同名供应商，推理 Key 默认停用。模型或别名冲突时整批取消。确认账号可用后在供应商页启用 Key。
   不修改现有映射或自动选路。刚启动时目录可能仍在同步，稍后可再次发现。
3. **诊断**：验证当前进程身份及响应，查看最近 50 条内存运行事件，不收集原始控制台输出。已就绪进程异常退出
   后分别等待 2、5、15、30 秒重启，运行稳定十分钟后重新计数；等待期间可点停止取消。启动失败、无可用账号、
   额度不足或诊断失败不会反复拉起。进程就绪不代表模型推理成功。

**管理外部 CPA 配置与账号**：实例卡片的「实例配置」可修改支持 v8 管理面的 CPA：调试日志、额外请求
重试次数、账号路由策略与客户端 API Key。配置保存携带 CPA 返回的 ETag；若别处已经改过配置，保存会
冲突并保留草稿，不会静默覆盖。客户端 API Key 是整份列表替换，移除后对应调用方会失去 CPA 访问权限。
账号卡片的「账号配置」只编辑显示名称与备注；「停用/启用账号」直接改变 CPA 凭据的选路状态，
「清除冷却」只清除 CPA 的 quota/cooldown 路由状态，**不会恢复上游真实额度**。这些显式操作与 AMKR
自己的额度冻结互相独立，详细接口与字段白名单见 [`docs/API.md`](API.md)。

**按 OpenAI 订阅账号设置推理速度**：使用支持此功能的本机托管 CPA Worker，在「账号资源 → 账号配置」或
「订阅管理 → 账号详情 → 运维与诊断」选择「推理速度」，然后点「保存到 CPA」。同一实例的不同 Codex OAuth
账号可以使用不同设置；保存后下次选中该凭据时生效，无需重启。外部 CPA、旧版 Worker、API Key 和其他供应商
没有这个选项。更新 AMKR 后如仍在使用旧 Worker，需同时更新并重启对应的托管组件。

| 推理速度 | Worker 发往上游的请求 |
| --- | --- |
| 跟随客户端（默认） | 保留 CPA 原有的协议转换行为，不额外指定档位 |
| 强制标准 | 移除 `service_tier`，即使客户端要求加速也不请求高速档位 |
| 强制 Fast | 设置 `service_tier=priority` |
| 强制 Ultrafast | 设置 `service_tier=ultrafast` |

切换账号重试时按新账号重新判断。列表标签表示**配置**，不代表上游接受了该档位。加速可能增加额度消耗，
是否可用由 OpenAI 的模型和订阅权益决定。启用逐账号用量采集后，在账号详情的「用量统计 → 推理档位明细」
可按今日、本月查看客户端、实发和上游返回档位。客户端一栏记录的是 CPA 读取的 `service_tier`；未指定时通常
显示 `auto`，不含 Claude 的 `speed` 等协议别名。判断实际发出了什么请看「实发」一栏。上游未确认的高速请求、
没有对应价格的 Ultrafast 不套用标准价。推理速度不作用于专用的图片生成和编辑接口。

**概览 → 实时请求流**：托管 Codex 账号有本次执行记录时，模型旁的闪电标签表示 Worker **实际发送**的档位。
`priority` 或 `fast` 显示 Fast，`ultrafast` 显示 Ultrafast。即使上游回显 `default`，实发 `priority` 仍显示 Fast。
点击请求可以对照客户端档位、账号策略、实发档位、上游返回值和生成速度。标签不证明上游已加速，也不用于计价。
这项显示需要主程序和 Worker 都支持，不依赖逐账号用量采集。没有执行记录时（包括旧版和外部实例），只根据
上游返回的档位显示，不用当前配置推断历史请求。

**如何看 tok/s**：实时请求流的「生成 ≈」按网关收到的正文和工具参数增量估算，不是模型内部的分词计时。
用非推理输出扣除首批已到达的估算 Token，再除以首末有效增量的时间差。并行调用共用一次请求的时间跨度，
不累加各工具耗时。工具名、心跳、推理片段和结束快照不作为起止点。客户端执行工具、回传结果的时间不属于本次生成。
点击请求可查看首包和用量拆分。包含参数增量时显示「首输出延迟」与「输出跨度」；「首字延迟」仅指正文。

不足两次有效增量、跨度不足 500 毫秒或扣除首批后不足 16 个 Token 时，标为「样本过短」。未记录参数增量的工具调用
（包括旧记录和部分工具只返回完整参数的情况）、缺少可靠推理拆分、存在无法分离的其他输出或非流式时，
只展示可计算的「平均」吞吐（总输出除以本次请求总耗时）。
失败、空输出和专用媒体接口不展示文本速度。

> CPA 为什么不能像订阅那样自动识别出来、连密钥都自动复用？因为 CPA 的**推理 key 与管理密钥
> 是两个互不相通的命名空间**：拿推理 key 去读 `/v0/management/auth-files` 只会得到 `401`，
> 而推理面上没有任何列出账号或额度的路由。已核实到 CPA 源码并实机验证，依据见
> [`docs/SUBSCRIPTION-QUOTA.md`](SUBSCRIPTION-QUOTA.md) 的「管理密钥与推理 key 是两个命名空间」。

**怎么配订阅**：**不用配**。只要供应商里有指向订阅端点的条目（OpenCode Go 是
`https://opencode.ai/zen/go/v1`，Command Code 是 `https://api.commandcode.ai`），它的**每个启用
Key** 就会自动出现在看板上，用的是那个供应商自己的 `api_key`；删掉供应商，条目随之消失。这一
块因此是只读的，页面上没有「添加订阅」这种入口。认不出的端点**不会**产生条目——宁可少一条，
也不拿别家端点的 Key 去问（那只会得到误导性的 401/403）。

**看什么**：首屏只保留**可用账号、额度告警、冻结 Key**三项核心读数；筛选项合并为「全部 /
可用 / 需处理」，其中「需处理」同时覆盖停用、冷却和低额度。CPA 每个账号一块卡片，逐账号列出供应商、
状态与**每个额度窗口还剩多少**（剩余横条 + 重置倒计时）；订阅则显示厂商、出处、档位与各窗口剩余
比例。剩余 5% 以下的横条会转成红色——这是"该去加号了"与"已经不好使了"的分界。

订阅卡片上的出处（供应商 · Key 名）不能省：同一家可能配了多把 Key，**每把是独立的额度池**，
只写「OpenCode Go」的话，读到 12% 时没法判断是哪把快用完了。

实例配置与冻结规则收进「实例操作」，账号配置、启停与清除冷却收进账号右上角的菜单；端点、
关联供应商、授权类型、项目 ID、调用统计和原始信号默认折叠在「实例详情 / 诊断信息」里，不与额度
读数争占首屏。额度窗口仍按**模型组**分区（Antigravity 的 Gemini 与 Claude/GPT 各有一套 5 小时 +
周期额度）；`summary[]` 显示余额、积分等不成窗口的数值，逐模型额度也可按需展开。重置倒计时按
CPA 报来的 `serverTimeOffsetMs` 校正——对端与本地时钟不一致时不会跟着偏；订阅条目没有这个字段，
因为那两家不汇报时差。

**怎么看预测**：额度条下方的小图显示近一小时内连续观测到的剩余比例。比如还剩 40%，两小时后
重置，预算就是每小时 20 个百分点；如果近期每小时消耗 30 个百分点，按这个速度约 80 分钟后耗尽。
这只是按近期均速推算，滚动释放、突发任务或其他客户端用量都可能改变结果；**预测不参与冻结和选路**。

预测沿用巡检和页面刷新，不额外查询上游。至少需要 3 次不同时间的观测、跨度不少于 10 分钟，
相邻间隔不能超过 10 分钟。额度回升、重置时间明显变化或断采后重新积累。被动快照重复刷新不算
新样本；最新读数已满 10 分钟或已到重置时间就暂停预测。没有重置时间时不能判断能否撑到重置。

**剩余 Token 和等效 API 价值**：展开预计剩余量，可查看整窗估计和样本依据。通常取最近 24 小时，
周/月窗口最多取 7 天，只有逐账号用量连续覆盖时才允许跨越长空闲。需已知重置时间、至少 3 个观测点覆盖 10 分钟、至少
3 次可归属请求。比如消耗 20 万 Token、按当前目录折合 4 美元，额度下降 20 个百分点，就按相同
模型和缓存组合估计整窗约 100 万 Token、等效 20 美元。**不是套餐承诺或账户余额**，不应把短期和
周额度相加。更换模型、外部客户端并发、流式请求跨越观测边界或滚动释放都会影响结果。

直接订阅按实际端点与凭据归集；CPA 未启用采集时仅估算单账号实例可识别的公共窗口，不把多账号、
逐模型或独立模型组的用量均摊。Codex 按实际窗口时长隔离历史，旧混合快照不补算；用逐模型额度信号
排除其它时长的用量，无法确认归属时不猜。共享窗口的逐模型预测指向同一额度池，不能相加。
遇失败或缺用量时从之后的快照重新估计。超过一万条或额度下降附近
找不到请求时不外推；容量缺价只显示 Token。容量估计不会改变选路或冻结。

5 小时和 24 小时窗口下降 3 个百分点、周/月窗口下降 1 个百分点可给低可信初估；其它窗口要求 5 个百分点。
不足 5 个百分点的初估不用于历史校准。暂时缺样时可沿用同周期已保存的整窗 Token 估计，按当前剩余比例折算，
标出时间且不推算美元。初估与沿用值都不计入池剩余合计。

**生图额度**：账号页可同时显示 Codex 文本与生图窗口，分别倒计时。只有逐模型快照能区分独立额度池时才按张估计，
不能仅凭 24 小时认定生图。今日、本月统计按北京时间汇总已采集执行；一次成功执行可输出多张，失败、缺少可靠输出数或
只有工具调用次数时不补张数。图片由上游报告，未验证客户端最终收到的文件。托管模式需要同步升级 Worker；历史请求不回填。

按重置时刻和时长划定本周期。至少 3 个同周期有效快照，首个快照之后至少 2 次成功执行、3 张成图和 3 个百分点降幅，
且下降区间有匹配用量，才按近期平均每张降幅估计剩余张数（向下取整）。仅降幅达到 5 个百分点的估计进入独立历史，
近 90 天每个已结束周期取最大降幅样本，按周期平均单张消耗。与当前样本偏差不超过 20% 且历史稳定时才提高可信度。
分辨率、质量、编辑模式、外部消耗都可能影响结果。无价格时只统计已知用量和张数，不套用其他模型单价。

**托管多账号**：在管理实例打开逐账号用量采集，SDK 用量插件通过专用管道直接回传脱敏事件，不读取队列。
开关控制宿主是否入账，约每 10 秒刷新。5 秒心跳、15 秒过期，重启、丢帧、积压或写入失败后重新积累覆盖。
旧 Worker 无回调时需先升级，不自动切回队列。

**外部 CPA 多账号**：确认 CPA v8 的 `observability.usage.usage-statistics-enabled` 已打开，再到
**订阅管理 → 管理实例 → 逐账号用量采集**开启并保存。AMKR 不会替你修改 CPA 配置。队列事件读后移除，
同一实例只应由一个 AMKR 消费；无需安装插件或部署 Redis。建议保留 CPA 默认的 60 秒队列保留时间或更长。
采集不依赖页面打开。启动、换库或断采后重新积累连续样本。出队与本地入库不是跨系统事务，宕机、积压、
长流式请求、时钟偏差都可能导致漏记或错位。不要把采集成功当成完整账单。

展开账号和账号池，可看今日及本月已采集的执行次数、失败数、Token、缓存读写和等效金额。失败但有完整用量的执行也按目录计价。
缺少单价或用量时，`≥` 仅表示已知部分；完全无法计价时显示 `—`，不等同于零消耗。重试可能产生
多次执行，不与网关请求指标相加。池汇总基于当前清单，按凭据索引去重，按 5 小时和 7 天分别显示覆盖数；
若多个凭据实际共享同一套餐，汇总仍可能偏高。

**历史分析**：每周期保留降幅最大的一次容量估计，以近 90 天已结束周期的中位数为典型容量。
至少 5 周期且 80% 落在中位数 ±20% 内为高可信度；至少 3 周期且 2/3 落在范围内为中，否则为低。
这衡量历史一致性，不代表官方上限。近 7 天按不重叠的 30 分钟区间回放预测，显示与实际剩余比例的
平均绝对误差；利用率取重置前 10 分钟内最后一次有效观测的已用比例，跨结束周期平均。无样本时不显示。

**额度从哪来**：额度部分 AMKR 不自己请求上游，只问 CPA 与各订阅端点：

| 来源 | 说明 |
| --- | --- |
| `CPA 采集`（被动） | CPA 从上游响应头抄下来的快照（Anthropic 的 `anthropic-ratelimit-unified-*`、Codex 的 `x-codex-*`），不额外发请求。**多数 CPA 安装只有这一条**：它不需要装任何插件，只要账号真的发过请求 |
| `现场查询` | CPA 有额度提供者时，AMKR 为每个账号单独问一次 `quota/fetch`，拿到归一化结果（窗口 + 数值项 + 订阅档位 + 时钟偏移）。订阅供应商的用量也标成这一种（OpenCode Go 问 `/v1/usage`，Command Code 问 `/alpha/billing/credits` 等四个端点）。同一账号两者都有时以现场值为准 |

**重置卡是另一条通道**：额度只说明「还剩多少」，重置卡说明「还能手动恢复几次、分别什么时候
过期」。CPA 不采集这项，所以 AMKR 通过 CPA 的 `api-call` 用账号凭据代问上游（Claude 与 Codex
两家），只读接口是 `GET /api/cpa-reset-credits`，消费接口是 `POST /api/cpa-reset-credits/use`
（默认选**最快过期**的可用卡）。这条通道会真实请求上游、消费会改变账号状态，且 Codex 的查询
端点本身限流，不适合高频轮询；详细字段与错误见 [`docs/API.md`](API.md) 的「CPA 重置卡接口」。
Claude 的重置卡可能被 Anthropic 按 surface 门禁限定在 Claude.ai 网页端，OAuth 接口会如实返回
`eligible=false`，AMKR 不会伪造可兑换状态；若该账号的 Juniper 会话重置仍可用，会继续返回
`juniper_tide` 卡。

**用卡后自动复查**：上游确认已重置后，AMKR 立即查询该账号的现场额度。如果读数还没同步，
或未能确认原有的额度冷却已清除，会在约 5、15、30 秒后复查，确认恢复即停止，之后交给正常巡检。复查不再用卡。没有可用卡、
无需重置或已兑换时，页面会分别提示。站外提前重置、续费或升级也可通过巡检发现。

订阅这一侧上游给的是**已用**百分数，AMKR 翻成**剩余**再画：上游说 42% 已用，看板显示 58%
剩余。窗口名认不出的原样保留（`5h` / `weekly` / `monthly` 会归一成「5 小时」/「7 天」/「30 天」）。
上游没给某个窗口的比例、或额度上限是 0／缺失时，那个窗口**整个不画**——宁可少一个环，也不替
上游保证一个它没说的额度。

**不是每个 provider 都有额度可读**：CPA 的被动采集只覆盖 Claude 与 Codex（外加 Devin，
但 Devin 一侧没有任何头会被采下）。Antigravity / Gemini / Copilot / Kiro 这类要在上游侧主动
查询，CPA 没有内置通道，看板上会显示「对端没有额度提供者（未装额度插件，也没配
`quota_probe`）」（对端回的 `501`）或「上游未提供额度信号」。哪些通道存在、官方程度如何，见
[`docs/SUBSCRIPTION-QUOTA.md`](SUBSCRIPTION-QUOTA.md)。

**想让 Antigravity 也出额度**：把 CPA 升到 ≥ 7.3，然后在该账号的凭据文件里加一条**声明式
探测**（不用装插件）——`quota_probe` 指向 `daily-cloudcode-pa.googleapis.com` 的
`v1internal:retrieveUserQuotaSummary`（**必须是 daily 这台**；prod 那份是另一个池子、会一直
显示满额），用 `$TOKEN$` 让 CPA 注入该账号的 access token；响应本身已经是 CPA 的归一化形状，
所以不必写 `mapping`。配好后看板上就会出现「Gemini Models」与「Claude and GPT models」两组
各 5 小时 + 周期两条窗口。完整配方（实测的 URL、body、User-Agent，以及三个后端的差异对照）见
[`docs/SUBSCRIPTION-QUOTA.md`](SUBSCRIPTION-QUOTA.md) 的 3.3 节。

**几个约定**：

- **页面每 60 秒自动刷新**，后台标签页暂停，也可以手动刷新；每次刷新都会替各实例与订阅端点读取
  最新读数。搜索、筛选和弹层草稿不会被后台刷新清空。**后台**另按 `quota_freeze_interval_seconds`
  （默认 60 秒）周期巡检并执行冻结判定，见 [4.2](#42-额度用尽后自动冻结-key)；进页也会立即评估一次。
- **浏览器不直接访问 CPA，也不直接访问订阅厂商**：所有读数都走 AMKR 服务端转一手（CPA 的管理
  接口不同源、没有 CORS 头，而管理密钥是能改 CPA 配置的凭据，不该长期留在浏览器里）。
- **失败是逐块的**：某个实例连不上只会让它那块卡片报错，其余实例照常显示；某把订阅 Key 不对也
  只影响它自己那一条。
- **会触发自动冻结**：这些额度读数不再「只看不拦」。硬性耗尽（剩余 0%，或上游明确拒绝）或
  5h / 7d 剩余比例低于配置底限时，会冻结对应的上游 Key，该 Key 立即退出选路；冻结按首次命中
  时捕获的刷新时刻内置计时器自动解冻，窗口重置或观测到有余额也会提前解冻。手工解冻、判定
  口径与配置项见 [4.2](#42-额度用尽后自动冻结-key)。
- **别拿错误的密钥反复试探 CPA 管理面**：CPA 对鉴权失败有 **5 次 / 30 分钟的 IP 封禁**（loopback
  也照封）。AMKR 只用你配好的那一份密钥（后台巡检也用它），不做「猜密钥」式探测。

---

### 4.2 额度用尽后自动冻结 Key

账号资源页的读数接了选路：某个上游 Key 的额度窗口撞到硬性上限，或 5h / 7d 窗口的剩余比例
低于配置的底限时，AMKR 会**自动冻结那把 Key**，它立刻退出选路；`/v1/models` 的清单不会因
临时冻结而抖动，模型仍会列出，调用时返回 `503` 并说明额度冻结原因。每条冻结在首次命中时
捕获窗口的 `reset_at` 作为**服务端内置计时器**，到点主动解冻并落盘；窗口重置或观测到有余额
时也会提前解冻。

**冻结的是 Key，不是供应商，也不是启用开关**。供应商页的「启用」开关仍表示配置里的
`providers.<id>.keys.<name>.enabled`；额度冻结是另一层运行时状态，两者分开看、分开恢复。
冻结写在自己的状态文件 `quota-freezes.json`（与配置文件同目录），重启与配置热重载都不会让
耗尽的 Key 复活；配置里被删掉或人工停用的 Key，下一轮巡检时冻结记录会被清掉。

**什么时候冻、什么时候解**：

| 来源 | 冻结条件 | 解冻条件 |
| --- | --- | --- |
| 订阅条目（OpenCode Go / Command Code） | 该条目任一窗口硬性耗尽，或 5h/7d 剩余比例低于底限 | 内置计时器到期 / 下一次成功观测里没有触发窗口 |
| CPA 实例 | 实例内**全部**启用账号都至少有一个窗口硬性耗尽或低于底限 | 内置计时器到期 / 至少一个账号不再触发 |
| 上游响应头 | 响应头里出现硬性耗尽或低于底限的窗口，且该供应商未关联 CPA 实例、或关联实例只有 1 个启用账号 | 内置计时器到期 / 账号资源观测到健康 / 手工解冻 |

- **硬性耗尽**：剩余 0%，或上游状态是 `rejected` / `exceeded` / `rate_limited`。
- **提前冻结**：配置了 `quota_freeze_threshold_5h` / `quota_freeze_threshold_7d`（0..1 的
  剩余比例，默认 0 = 关闭）后，5h / 7d 窗口的 `remaining <= 底限` 即触发；`allowed_warning`
  等预警状态只要比例低于底限也算。两条线共用同一套冻结与计时器。
- **提前冻结白名单**：`quota_freeze_threshold_whitelist` 里的模型（真实 ID 或别名）在提前
  冻结期间仍可继续使用该 Key，直到额度硬性耗尽；不在白名单里的模型则立即停用。硬性耗尽
  不会豁免任何模型。
- **提前恢复看实际额度**：不要求恢复到 100%，也不要求自然重置时间改变。原先受限的窗口都已恢复、
  其他窗口也没有触发限制时，立即解除相应冻结。只恢复 5 小时额度但周额度仍耗尽时继续冻结。
  查询失败、缺少受限窗口或仅有旧快照，不作为恢复依据。自动恢复不会建立手工解冻的抑制期。
- 一个 CPA 实例后面挂多个账号时，单次上游限流响应只说明刚才那个账号用完，不会直接冻结整把
  Key；AMKR 改为触发一次即时评估，由「全部账号是否都触发」决定。
- **内置计时器**：同一账号按最后一个受限窗口的 `reset_at` 计算可用时间；同一实例有多个可替代
  账号时，按最早可恢复的账号安排复查。例如甲还要 1 小时、乙还要 3 天，1 小时后就会复查。服务端到点
  主动解冻并落盘，不依赖下一轮巡检或页面刷新；后续观测只允许把解冻时刻提前，不会延后。
  拿不到 `reset_at` 时按 10 分钟兜底。触发窗口的 `reset_at` 已经过去时不新建冻结，避免上游
  回旧读数把 Key 反复冻住；计时器到点后若仍命中但只有旧 `reset_at`，也保持解冻。

**在哪看、怎么解**：

- 账号资源页的直接订阅卡片和订阅管理页的 CPA 实例区块会显示冻结状态、原因与**自动解冻
  倒计时**；账号卡片上会标出「额度用尽」或「低于底限」。打开页面本身会触发一次即时评估。
  页面每 60 秒自动刷新，冻结倒计时到点还会额外重新取数，徽标会自己消失。
- 在账号资源或订阅管理里打开支持现场查询的 CPA 账号详情，点击「重新检测」即可立即复查，不消耗卡。
  没有额度插件的 Claude / Codex 订阅账号可由 CPA 代查官方用量；查不到完整用量时保留原限制。
  启用自动冻结时，后台巡检和定向复查会在确认额度可用后解除关联的 AMKR 额度冻结；对 Claude / Codex，
  还会核对并清除明确的账号额度冷却。普通限流、认证、余额、网络故障、混合或未知原因不会自动清除。
  「运维与诊断」里的「清除冷却」仍是需要确认的手动操作，不会重置上游额度。
- 供应商页：被冻结的 Key 行会显示「额度冻结」/「提前冻结」徽标，tooltip 给出自动解冻倒计时
  与绝对时刻；操作菜单里多一项「解除冻结」。冻结到期同样会自动刷新。
- 手工解冻后该 Key 有 10 分钟抑制窗口（取冻结原到期时间与「现在 + 10 分钟」的较大者）：窗口
  内不会被同一读数重新冻回去。底层接口是 `DELETE /api/quota-freezes/{provider_id}/{key_name}`，
  `GET /api/quota-freezes` 可以看当前全部冻结，见 [`docs/API.md`](API.md) 的「额度冻结接口」。

**配置**：WebUI 的账号资源页右上角「默认冻结规则」可以直接编辑全局 5h / 7d 底限和白名单；
每个 CPA 实例的「实例操作 → 冻结规则」与订阅卡片的「冻结规则」按钮可单独覆盖底限、白名单或关闭自动冻结，
保存后热重载生效；也可以继续在配置文件里手改。账号策略写在 `quota_freeze_policies`：
`scope` 为 `cpa_instance`（target 是实例 ID）或 `subscription`（target 是
`provider_id/key_name`），字段 `threshold_5h` / `threshold_7d` / `whitelist` 为 `null`
或省略时继承全局，`enabled=false` 关闭该账号的自动冻结。`quota_freeze_interval_seconds`
（默认 60）是后台巡检间隔。
`quota_freeze_threshold_5h`
与 `quota_freeze_threshold_7d`（默认 0 = 关闭）是 5h / 7d 窗口的剩余比例底限，取值 0..1
（例如 `0.05` 表示剩余 5%），命中后提前冻结。`quota_freeze_threshold_whitelist` 可列出
需要继续使用到额度完全耗尽的模型名（真实 ID 或别名）：提前冻结只停用不在白名单里的模型，
白名单模型的请求仍会选中被提前冻结的 Key；额度硬性耗尽后白名单同样失效，所有模型立即停用。
账号策略显式设置白名单时优先于全局；显式 `[]` 表示该账号不豁免任何模型。
`quota_freeze_interval_seconds` 取 0 关闭整套机制（后台巡检、上游响应头信号、页面即时评估
都不再生效），因此不会产生新的冻结；但**已有的冻结记录仍会展示、仍参与选路**，直到内置
计时器到期或手工解冻。巡检间隔只影响检测频率，不影响已经生效的冻结的计时器。

**边界**：冻结只影响 AMKR 自己的选路，不给 CPA / 订阅厂商发任何写请求，也不改变它们那边的
账号状态；额度耗尽后的恢复仍由各上游自己的机制处理。

---

## 5. 启动本地代理

### 5.1 后台启动

```bash
auto-model-key-router --config router-config.json --serve
```

查看状态和停止：

```bash
auto-model-key-router --config router-config.json --status
auto-model-key-router --config router-config.json --stop
```

后台服务会写入 `server.pid`，默认和日志文件在同一个缓存目录。

### 5.2 开机自启 / 系统服务

一键注册：

```bash
auto-model-key-router --config router-config.json --install-service
```

或使用统一服务命令：

```bash
auto-model-key-router --config router-config.json --service install
auto-model-key-router --config router-config.json --service install-user
auto-model-key-router --config router-config.json --service status
auto-model-key-router --config router-config.json --service start
auto-model-key-router --config router-config.json --service stop
auto-model-key-router --config router-config.json --service restart
auto-model-key-router --config router-config.json --service uninstall
```

- Windows：默认注册为计划任务 `AutoModelKeyRouter`；管理员权限不足时会尝试弹出 UAC。
- Linux：注册为 systemd user service `auto-model-key-router.service`。

---

## 6. 发送第一个请求

启动服务后，请求 OpenAI-compatible Chat Completions：

```bash
curl http://127.0.0.1:8000/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer amkr_your-local-api-key" \
  -d '{
    "model": "gpt-4o-mini",
    "messages": [
      {"role": "user", "content": "hello"}
    ]
  }'
```

也可以使用别名：

```json
{
  "model": "fast-mini",
  "messages": [{"role": "user", "content": "hello"}]
}
```

如果已经配置 `unified_model`，推荐客户端固定使用：

```json
{
  "model": "unified-model",
  "messages": [{"role": "user", "content": "hello"}]
}
```

如果配置了任务路由，`model` 也可以直接写任务名（见 [第 9 节](#9-任务路由)）：

```json
{
  "model": "TASK_000001",
  "messages": [{"role": "user", "content": "hello"}]
}
```

AMKR 会在转发给上游前把请求体里的模型名改写为选中 target 的 `upstream_model`（留空时即模型 ID），并把 `Authorization` 替换成选中的上游 `api_key`。

### Gemini 入站兼容

Gemini 客户端的服务 Base URL 使用 AMKR 实例根地址。将下例的 `YOUR_MODEL` 换成已授权的 AMKR 模型名（如有斜杠，按单个路径段编码），凭据使用下游访问密钥或工作空间推理 Key，不使用上游 Key：

```bash
curl -i 'http://127.0.0.1:8000/v1beta/models/YOUR_MODEL:generateContent' \
  -H 'x-goog-api-key: YOUR_ACCESS_KEY' -H 'Content-Type: application/json' \
  --data '{"contents":[{"parts":[{"text":"你好"}]}],"generationConfig":{"maxOutputTokens":128}}'
```

流式改用 `:streamGenerateContent?alt=sse` 和 `curl -N`。支持首版单候选文本、受限采样、函数声明和回填、PNG/JPEG 内联图片。此入口使用现有 **Chat Completions 兼容上游**，不等同于原生 Gemini 上游，不支持 Gemini 模型列表、URL Key、Files、内置工具、媒体生成或思考签名。返回的思考块仅用于展示，重放历史前请移除。

### 凭据脱敏

在「设置 → 凭据脱敏」点「配置策略」，保留默认的**遮蔽**和全部五类检测，先用「脱敏预览」试一段虚构的 `DB_PASSWORD=demo-value-123`，再开启并保存。新请求立即使用新设置，已经在处理的请求仍用原策略。默认关闭，不需要迁移旧配置。

预览只把样本交给当前 AMKR 服务，使用未保存的草稿模拟文本替换，不调用模型、不写入配置。即使策略是告警或改道，预览仍显示遮蔽结果；**不代表线上会遮蔽**。关闭预览会清空样本。如果 AMKR 部署在远端，样本和实际请求都会先经过网络到达该主机，建议使用 HTTPS。

| 命中时 | 实际发送给上游的内容 |
|---|---|
| 遮蔽 | 以 `{{AMKR_…}}` 代替命中片段。换 Key、协议降级及切换备选模型复用处理后的请求。 |
| 拦截 | 在本地返回 400，不计上游调用，不冷却 Key。 |
| 告警放行 | **原文**照常转发，只记录类别与数量。 |
| 可信路由 | **原文**只发给指定具体模型。该模型所有启用的 Key 都要属于显式勾选的可信供应商，且仍须满足调用方的模型及供应商权限。不可用时拒绝或返回该目标的失败，不切回原模型或其他备选。 |

工作空间可单独覆盖命中动作。工作空间推理凭据以绑定的空间为准；访问密钥始终执行全局动作，不能用请求头选择较宽松的策略。未命中时不改原路由。启用后若检测失败或超过匹配上限，返回 503，不会降为明文转发。

- **检测范围**：检查 JSON 消息、系统指令、提示词、历史工具参数与结果等文本，识别常见 API Key、令牌、密码及私钥。受管值精确匹配覆盖上游密钥、AMKR 本地密钥、访问密钥和工作空间密钥。独立 CPA 管理凭据不在精确匹配表中；带 `management_key`、`worker_key` 名称的赋值按 API Key 规则检测。自定义规则采用 Go 正则，替换整个匹配；例外仅对完全一致的值生效，不能豁免已启用检测的受管凭据。不要把真实凭据写进规则或例外，配置文件会保存这些设置。
- **避免误报**：默认规则会区分常见用量统计、密码提示、环境变量引用和真实赋值。少于 8 字节、只含英文字母、数字或下划线的受管值须有英文单词边界，避免将 `test` 从 `pytest` 或 `1` 从时间中截出。请使用足够长的随机密钥，不要用普通词或单个数字作密钥。
- **终端会话**：`sessionId`（也支持 `session_id`、`session-id`，不区分大小写）为 `pty-` 加 1–19 位数字时，只跳过基于字段名的令牌猜测；Cookie、受管密钥和自定义规则仍单独检测。旧对话里已经写入的占位符不能凭空还原，需要重新获取终端编号。
- **自动还原**：选择「遮蔽」后，AMKR 在上游看到请求前替换凭据，在返回客户端前自动还原可见正文和工具参数（包括流式调用）。不再有还原档位，不需要客户端设置请求头。旧配置中的 `restore: false` 也不例外。预览只显示遮蔽结果。
- **执行风险**：工具可能执行包含真实凭据的命令或把凭据发送到外部，客户端也可能记录参数。请保留工具执行确认；不希望工具接触凭据的场景应选「拦截」。签名、思考、错误、识别出的链接以及未知、损坏或超限的占位符不做强制回填。
- **缓存**：同一调用方和工作空间内，同一值在相同规则下使用稳定占位符。只要本机占位密钥可持久化，换会话、追加消息或正常重启不会单独改变已有的遮蔽前缀。主备选键按原始输入计算亲和，脱敏不改写 `prompt_cache_key` 和 `cache_control`。首次遮蔽与原始明文的前缀不同；密钥、规则、模型或供应商变化也可能导致缓存重新预热，实际命中由上游决定。
- **多轮对话**：客户端正常回传原始历史即可，扫描器会沿用本次请求中前文识别的凭据，保护后续助手回复与工具参数中的重复值。少于 8 字节的凭据在脱离原语境后只匹配整个文本字段，避免把普通数字或短词一并替换。只有接入端需要重放旧占位符而非原文时才用[可选会话复用](API.md#凭据脱敏)。
- **边界**：这是文本规则检测，不是全量防泄漏检查。不会扫描上传文件、图片、音频或 multipart 表单，也不会重写工具定义、协议标识或签名块。Gemini 入站仍不接受思考签名。开启「单请求选路解释」可查看动作、命中类别、数量和耗时，不保存样本；代理对上游错误原因的日志清洗不依赖请求开关。

### 查看单请求选路

在「设置」启用单请求选路解释，默认保留 24 小时。用已认证的凭据发送 HTTP 请求，复制响应头 `X-AMKR-Request-ID`，在「状态监控」按 ID 查阅。进行中的流可以刷新；HTTP 200 和流最终失败可以同时出现。没有 ID、记录未保存、提前淘汰、过期或无权都可能查不到；记录只保存有限路由元数据，不保存请求正文、函数参数或密钥。

### 对外名称与上游名称

一个模型有两层名字，AMKR 把它们分开：

- **对外名称**：模型 ID 与 `aliases`。它们就是全部的可调用名，会出现在 `/v1/models` 与 `/health` 里，客户端请求体里的 `model` 写的就是其中之一。
- **上游名称**：每条 target 的 `upstream_model`，即"发给这个上游的名字"。它**不可调用**，只在转发前替换请求体里的 `model`；留空表示与模型 ID 相同。

同一模型在不同上游经常叫不同名字（例如对外统一叫 `deepseek-v4.1-flash`，某家上游只认 `deepseek-flash`），这时把它们都收进同一条路由的 `targets` 即可：外部只看到 `deepseek-v4.1-flash`，轮询到哪个 Key 就用它自己的上游名。

```json
{
  "models": {
    "deepseek-v4.1-flash": {
      "aliases": ["fast-deepseek"],
      "targets": [
        {
          "provider": "vendor-a",
          "key": "main",
          "upstream_model": "deepseek-flash"
        },
        {
          "provider": "vendor-b",
          "key": "backup",
          "upstream_model": "deepseek-v4.1-flash"
        }
      ]
    }
  }
}
```

上例中 `deepseek-v4.1-flash` 与 `fast-deepseek` 可调用且会出现在 `/v1/models`；`deepseek-flash` 既调不动也不会被列出——它只是发给 vendor-a 的名字。

规则：

- 想让某个上游名也能被直接调用，就把它写进 `aliases`（或干脆把路由改名叫那个名字）。
- 模型 ID 与所有 `aliases` 在整份配置里必须全局唯一，写配置时会校验；解析时按 `models` 的顺序取第一个匹配。
- 一条路由下没有 target 就不该存在：解绑最后一个 Key，或在 WebUI 里把目标删空并保存，这条路由会被自动删除，`unified_model` 与任务里对它的引用会一并清理。这条路由绑定过的 Key 中，不再被任何模型绑定的会被一并删除，仍被其他路由使用的原样保留（供应商本身不删）。反过来，路由**还在**时只解绑其中一条目标（在编辑器里删掉目标行再保存）不清理任何 Key：即使某把 Key 就此失去最后一个绑定也会留着，删凭据要在供应商页显式删。
- 已经没有「隐藏别名」这个概念：旧配置里遗留的 `hidden_aliases` / `auto_hidden_aliases` 会被直接忽略（不报错），需要保留的名字请挪进 `aliases`；管理 API 的请求里带上这两个字段会返回 `422`。

### 一个名称，各端点各用各的模型（端点计划）

同一个对外名称下，不同端点常常该发给不同的模型：`my-gateway` 的对话走 `gpt-5.5`，图像请求
该走 `gpt-image-1`。这就是模型自己的 `endpoints`——一张「端点族 → 模型（+ 可选固定 Key）」的
覆盖表，与 `unified_model` 的分族计划逐字同构：

```json
{
  "models": {
    "my-gateway": {
      "aliases": [],
      "routing_mode": "round_robin",
      "targets": [{"provider": "openai", "key": "main", "upstream_model": "gpt-5.5"}],
      "endpoints": {
        "image": {"primary": {"model": "gpt-image-1"}},
        "embeddings": {"primary": {"model": "text-embedding-3-large", "key": "openai-backup"}}
      }
    }
  }
}
```

要点：

- **只对"直呼这个名字"生效**：请求的 `model` 写成 `my-gateway`（或它的别名）时，落在
  `/v1/images/generations` 的请求改发给 `gpt-image-1`，`/v1/embeddings` 发给
  `text-embedding-3-large`（并用固定 Key `openai-backup`）；**没配置的族**（这里是文本）仍然
  走 `my-gateway` 自己的 `targets`。走 `unified-model` 的请求不经过模型的 `endpoints`——
  统一模型有自己的计划表（[第 8 节](#8-统一模型-unified-model)）。
- **只有一跳**：被指到的模型自己的 `endpoints` 不再参与解析。用它做"A 端点的请求交给 B"，不要
  指望链式接力（那样也说不清哪一层算最终目标）。
- **族名**：`default`、`image`、`embeddings`、`speech`、`transcriptions`、`video`、`rerank`，
  与统一模型的计划键完全一致（各键服务的入站路径见[第 8 节](#8-统一模型-unified-model)的表）。
  计划里的 `model` 必须是配置里已存在的模型 ID 或别名；`key` 必须是那个模型已启用的 Key，
  留空表示自动路由。
- **整体替换**：写配置或调管理接口时，`endpoints` 是整张表一起替换的——省略字段表示不动它，
  传 `null`/`{}` 表示清空（所有端点回到自己的 `targets`）。
- WebUI 的配置入口在 **模型路由** 页：选中一个名称，右侧编辑器下半部分就是七个族的编辑位
  （第一项 `unified-model` 那里是同一套界面，只是它的 `default` 族是必经项）。

---

## 7. 路由模式与失败切换

每个模型可以设置 `routing_mode`：

| 模式 | 适合场景 | 行为 |
| --- | --- | --- |
| `round_robin` | 多 Key 均衡分流 | 按配置顺序轮询可用 Key |
| `priority` | 主备、成本优先 | 优先使用靠前 Key，失败后再尝试后面的 Key |
| `only_first` | 只允许第一个 Key | 只使用第一个 Key；可重试错误按 `max_retries` 重试 |

以下状态码会触发重试或切换：

```text
401, 403, 429, 500, 502, 503, 504
```

冷却规则：

- `429` 会立即让当前 Key 进入冷却。
- 其他可重试错误达到 `key_failure_threshold` 后进入冷却。
- 上游返回 `Retry-After` 时严格使用该冷却时间；否则按连续失败次数递增 `key_cooldown_seconds`，最长 300 秒。
- 自动失败只产生临时冷却，不会自动永久禁用 Key。
- 冷却和失败计数仅保存在内存中；冷却到期后请求会自然恢复，任意成功请求会立即清空失败状态。
- Key 健康状态不对外暴露，也不接受人工清除；长期启停请修改配置中的 `enabled`。
- 旧配置字段 `upstream_health_check_interval` 仍可读取，但已弃用且不再启动后台健康探测。

**统计口径**：AMKR 因并发上限、额度冻结、欠费限流或调用次数上限等原因，确定没有发起的上游
尝试只写日志，不计入请求统计，也不改变上游 Key 健康。已经交给 HTTP 客户端、但连接失败的尝试，
以及上游实际返回的 `429` 等响应仍会计入；交给客户端并不保证上游收到请求。同一个下游请求可能先
发生上游尝试再被本地拦截，也可能本地拦截首选后实际调用备选模型；只有真实发起的尝试计入。原生端点
能力探测仍只记录探测日志，不计入请求统计和调用次数预算。修复不会自动删除历史指标。

### 余额不足（欠费）的自动限流与恢复

「限流」和「欠费」在这里是两件事：限流会自己好，欠费不会。因此欠费不走上面那套冷却，
而是单独记账、单独退避：

- **怎么判定**：状态码 `402` 直接判为欠费（不看响应体）；其余 `4xx/5xx` 看响应体 ——
  机器可读标记（`error.code`/`error.type` 里的 `insufficient_quota`、`insufficient_balance`、
  `credit_balance_too_low`、`billing_hard_limit_reached` 等，写法大小写/连字符不一都认）或人话文案
  （`Insufficient Balance`、`credit balance is too low`、`out of credits`、`余额不足`、`欠费` 等，
  中英文都可以）。判定刻意收窄，因为**认错的代价是把一个正常账号挡在门外最长 30 分钟**：
  限流类的取值（`rate_limit_exceeded`、`resource_exhausted`、`too_many_requests`）一律不算欠费；
  `You exceeded your current quota, please check your plan and billing details.`
  这句**也不**算（Google Gemini 免费档的 429 用的是同一句，那个几十秒后就自愈，OpenAI 则靠
  `insufficient_quota` 标记识别）。副作用是「只回文案、不带标记」的中转会被漏判——漏判只是回到
  原来的行为（普通冷却 + 重试），两者不对称，因此这个方向是刻意的。
- **已知的一处例外**：Azure OpenAI 的 `insufficient_quota` 可能表示「部署的 TPM/RPM 配额这一分钟
  用完了」而不是账上没钱，两者在响应体上无法区分。用 Azure 部署时若发现账号被误限流，把
  `key_balance_cooldown_seconds` 调小（例如 60）或设为 0 关闭本机制即可。
- **限流的是账号，不是某条路由**：状态挂在**上游凭据**上（按 key 指纹识别，与界面上的
  「凭据指纹」同一口径），所以同一个账号在别的模型、别的 key 名下也一起被限流；而换了凭据
  的同名 key 不受影响。没有 `api_key` 的 key（本地网关）按「供应商 + 基址」识别。
- **窗口与退避**：首次 `key_balance_cooldown_seconds`（默认 300 秒），之后每次连续命中翻倍
  （300 → 600 → 1200 → …），上限 1800 秒（30 分钟）；取 `0` 关闭这项机制。
  翻倍按**确认次数**算：并发或重试在窗口内多次收到欠费，会让同一个账号在短时间内被确认多次，
  窗口也就涨得更快——确认得越多，说明欠费越确定。
- **不参与软回退**：上面「冷却过滤是软的」那条降级**不适用于欠费**——放行一次就等于每个请求都
  试一次，自动限流也就无从谈起。请求开始时该模型的候选已被全部限流时，AMKR 直接回
  `503 {"error":{"message":"模型 X 没有可用 key"}}`，**不再向上游发注定失败的请求**，同时在服务日志里
  记下 `balance_limited=n/总数`，说明原因是余额不足。
- **在可用时自动恢复**：①窗口到期后的第一次真实请求只要成功，立刻清空欠费状态（这是「账号有钱了」
  最可信的证据，比任何时间表都准）；②窗口到期后仍被判欠费则窗口翻倍，长期欠费的账号最坏每天被
  试探 48 次。充值后最迟 30 分钟内回到路由，无需重启或人工清除。
- **留痕**：进入限流记一条 WARNING（状态码、命中的信号如 `insufficient_quota` / `余额不足` / `402`、
  窗口秒数、第几次确认），恢复记一条 INFO（同一个信号 + 次数）；这是这项机制唯一的对外观测面。
  判定是保守的字符串匹配，误伤概率不为零，信号写进日志就是为了让「真欠费」与「判定误伤」能一眼分开。
- **不受影响的两条路**：显式指定 key 的请求（`model[key]`）与 `only_first` 路由模式仍按原样
  打到那把 key —— 它们本来就是「调用方/运维显式点名」的路径，选路不参与健康判定，上游的欠费错误
  原样透传给调用方。但**记账照旧**：它们一样会写入/刷新该账号的限流窗口，确认次数也会 +1。
  想用它把欠费账号试回来的话，`model[key]` 请求成功即触发上面的自动恢复。
- **一次请求的代价**：`402` 不在可重试状态码里（这是参照实现的既定契约），所以发现欠费的那一次
  请求以 402 结束。若上游用的是**可重试**状态码（如 OpenAI 的 429、Moonshot 的 403）配欠费文案，
  AMKR 会先记下限流、再在有别的候选时换 key 重试；候选全被限流时**如实把上游那次错误返回给调用方**
  （不会被改写成上面那句 503「没有可用 key」——那是 AMKR 自己的状态，不是上游的事实）。
- **判不出来的三处**（都在已有行为之内，仍走普通冷却或按成功处理）：响应头之前才能看到错误体，
  所以已经开始的流在中途断开（读超时/连接重置）时无从判定；上游先回 `200` 再在 SSE 里发错误帧时，
  AMKR 看不到那段内容，且整条流按**成功**收尾（这是「下游收到字节后只静默转发」的既有语义），
  因此它可能提前清掉限流状态——下一个请求若不是真成功，会重新限流；同理，任何非 `4xx/5xx` 的响应
  都算成功（与冷却状态同一口径），包括 `3xx`。
- 限流状态同样只保存在内存中：重启后该账号会被再试一次，若仍欠费则重新进入限流。

### 并发上限（供应商级别与 Key 级别）

上面的冷却与欠费限流都是**出事之后**的补救；并发上限是**事先划的线**，用来保证同一时刻打到某个账号或供应商的在途请求不超过它能承受的量。两个字段都写在 `providers` 下：

| 字段 | 统计口径 |
| --- | --- |
| `providers.<id>.max_concurrency` | 该供应商**所有 Key、所有模型**上同时在途的上游请求数 |
| `providers.<id>.keys.<key>.max_concurrency` | 该把上游 Key 同时在途的请求数 |

正整数表示同时在途请求的上限；**缺省、`null` 或 `0` 都表示不限制**。

```json
{
  "openai": {
    "base_url": "https://api.openai.com",
    "max_concurrency": 10,
    "keys": {
      "main": {"api_key": "sk-your-first-upstream-key", "max_concurrency": 4},
      "backup": {"api_key": "sk-your-second-upstream-key", "max_concurrency": 4}
    }
  }
}
```

- **上限挂在上游账号上，不挂在路由上**：Key 级上限按**上游 Key**（按密钥/账号识别）计，同一把 Key 被多个模型引用时**共用一个计数**。按模型各算一份的话，同一个账号的总并发会随引用它的模型数量悄悄漂移。
- **两级上限的总和不变式**：同时启用两级上限时，该供应商**启用中**的 Key 的 `max_concurrency` 之和不能大于供应商的 `max_concurrency`，否则配置校验失败，落盘与管理接口写入都会被拒绝（接口返回 `400`，`detail` 形如 `配置校验失败: 供应商 openai 的 Key 并发上限之和 12 不能大于供应商并发上限 10`）。负数同样是配置错误，报错文本分别是 `供应商 X 的 max_concurrency 不能为负数` 与 `供应商 X 的 Key Y 的 max_concurrency 不能为负数`。上面示例里 4 + 4 ≤ 10，是合法的。
- **超限是硬性排除，不做软回退**：达到上限的 Key 与达到上限的供应商都会从候选里直接剔除。冷却可以在候选全空时软回退（宁可试一次），并发不行——放行一次就等于上限不存在。当某个模型的所有候选都因并发被挡下时，AMKR **不再请求上游**，直接返回 `429`，响应体形如 `{"error": {"message": "模型 gpt-4o-mini 并发已达上限：供应商 openai 已达上限 10"}}`；被 Key 级上限挡下时文案是 `"模型 gpt-4o-mini 并发已达上限：候选 Key 均已达各自上限"`。这与上游自己回的 `429`（限流/欠费）不是一回事：它来自 AMKR 的选路判断，不代表上游拒绝了你。
- **碰到 429 怎么办**：这是**临时**状态，等在途请求落地就会自动放行，不必改配置或重启。客户端应当退避后重试（例如指数退避），不要立即重放——立刻重试只会继续撞在同一堵墙上。如果这个 `429` 频繁出现，说明上限偏小或可用 Key 太少：调大 `max_concurrency`、给该模型多绑一把 Key，或改用 `round_robin` 让多把 Key 分担在途请求。
- **在 WebUI 里改**：**供应商**页可以直接查看与设置这两级上限（供应商级别与每个 Key 各一处），对应管理接口见 [`docs/API.md`](API.md) 的「供应商接口与能力探测」。

### 原生 Anthropic 端点优先

对于 Anthropic Messages 请求（`/v1/messages`），可设置 `native_first` 控制是否优先使用原生格式：

```json
{
  "id": "claude-3-opus",
  "native_first": true,
  "targets": [
    {"provider": "anthropic", "key": "main", "upstream_model": "claude-3-opus"}
  ]
}
```

| 设置 | 行为 |
| --- | --- |
| `true`（默认） | 优先以原生格式发送到上游 `/v1/messages`，保留所有 Anthropic 字段（`cache_control`、`prompt_cache_key` 等），提高缓存命中率 |
| `false` | 直接转换为 `/v1/chat/completions` 格式 |

原生优先模式工作流程：
1. 首次请求时自动测试上游是否支持 `/v1/messages` 端点
2. 测试结果按“上游 URL + 实际原生路径”记录在 `endpoint-capabilities.json` 的 `endpoint_capabilities` 中
3. 如果上游返回 404/405/501，自动回退到 `chat/completions` 格式并记录结果
4. 如需重新测试，可删除 `endpoint-capabilities.json` 中对应的 `endpoint_capabilities` 条目

如果某个上游的 Anthropic 入口不是 `base_url/v1/messages`，可以按上游 URL 配置额外路由：

```json
{
  "upstream_routes": {
    "https://example.com/tokenplan": {
      "anthropic": "anthropic/"
    }
  }
}
```

`anthropic/` 会被规范化为 `anthropic/v1/messages`，请求会发到 `https://example.com/tokenplan/anthropic/v1/messages`。也可以直接写完整相对路径，例如 `anthropic/v1/messages`。

---

## 8. 统一模型 `unified-model`

`unified-model` 是 AMKR 的固定虚拟模型名。客户端一直请求它，真实模型和 Key 在 AMKR 侧切换。

在 WebUI 里它没有单独的页面：它是 **模型路由** 页（[第 4 节](#4-用-webui-配置和管理)）列表里的
**固定第一项**，点它即进入统一模型的配置——文本模型、路由方式（自动路由 / 固定 Key）、回退
模型，以及各族端点计划。之所以并进来，是因为统一模型与「某个模型名的端点计划」本来就是同一
件事（一个端点族指向一个模型），编辑方式、校验规则、`unified_model` 与 `models.*.endpoints`
的磁盘格式都同构，分开两处只会让同一个概念有两套入口。命令行等价入口（`amkr --switch-model`
等）不受影响：

查看当前指向：

```bash
auto-model-key-router --config router-config.json --show-unified-model
```

切换目标模型：

```bash
auto-model-key-router --config router-config.json --switch-model gpt-4o-mini
```

切换到某个模型并固定 Key：

```bash
auto-model-key-router --config router-config.json --switch-model gpt-4o-mini --switch-key openai-backup
```

只切换当前目标模型使用的 Key：

```bash
auto-model-key-router --config router-config.json --switch-key openai-main
```

恢复自动路由：

```bash
auto-model-key-router --config router-config.json --switch-key auto
```

说明：

- `--switch-model` 接受真实模型 ID 或 alias，写回配置时会规范化为真实模型 ID。
- 如果切换到另一个模型且未传 `--switch-key`，旧的固定 Key 会自动清空，避免误用。
- `unified_model` 只引用现有模型和 Key，不会复制或新增上游 Key。
- 配置中不能把真实模型 ID 或 alias 命名为保留名 `unified-model`。
- `unified_model` 下可选的分族计划把各端点族的请求指向各自的模型。请求路径决定用哪个计划：

  | 计划 | 服务的入站路径 | 说明 |
  | --- | --- | --- |
  | `default` | 对话、Responses、Anthropic、以及未配分族计划的路径 | 必需项 |
  | `image` | `/v1/images/generations`、`/v1/images/edits`、`/v1/images/variations` | |
  | `embeddings` | `/v1/embeddings` | |
  | `speech` | `/v1/audio/speech` | 语音合成 |
  | `transcriptions` | `/v1/audio/transcriptions`、`/v1/audio/translations` | 语音识别；转写与翻译共用一条计划（同类模型） |
  | `video` | `/v1/videos` 及其子路径 | 视频生成；**免 model 的任务轮询也走它** |
  | `rerank` | `/v1/rerank` | 重排 |

  未配置对应分族计划时该路径继承 `default.primary`（不继承 `default.fallback`）。用 `--unified-target` 指定要改的计划，例如把嵌入切到另一个模型：

  > 图像/视频目标若只支持上游 Chat Completions（没有原生 `/v1/images/*` 或 `/v1/videos`），可在供应商 `media_adapter` 或模型目标 `targets[].media_adapter` 中配置 `chat_completions` 协议适配（支持通用与 Flow2API 预设、异步视频任务与原生混合路由），默认未配置时仍是原生透传。完整配置与调用示例见[媒体协议转换指南](MEDIA_ADAPTER.md)。

```bash
auto-model-key-router --config router-config.json --switch-model text-embedding-3-small --unified-target embeddings.primary
```

  分族计划也可以直接写进配置：

```json
"unified_model": {
  "default":    {"primary": {"model": "gpt-4o-mini"}},
  "image":      {"primary": {"model": "gpt-image-1"}},
  "embeddings": {"primary": {"model": "text-embedding-3-small"}},
  "speech":     {"primary": {"model": "gpt-4o-mini-tts"}},
  "transcriptions": {"primary": {"model": "whisper-1"}},
  "video":      {"primary": {"model": "sora-2"}},
  "rerank":     {"primary": {"model": "rerank-v3"}}
}
```

  一个只在少数端点上被用到的模型（例如 `whisper-1`）因此不需要在客户端写具体名字：客户端照旧请求 `unified-model`，AMKR 按路径把它送到 `transcriptions` 计划里的模型上。各族的模型必须显式绑定各自的供应商 Key——同一件事是靠「该模型路由里有哪些 Key」表达的，见「对外名称与上游名称」。

  视频是一个需要留意的例外：`GET /v1/videos/{id}`、`GET /v1/videos/{id}/content` 这类**读取端点没有请求体**，因此没有 `model` 字段。它们按 `unified-model` 路由，也就是用 `video` 计划里的模型与 Key。轮询任务必须用**创建任务那个供应商**的 Key，否则上游会答「找不到该任务」——所以 `video` 计划要指向创建任务时用的同一个供应商。未配置 `video` 计划时这些请求会改用 `default` 计划的 Key 发出去（同样大概率查不到任务），这是 unified 的通用回落规则，不是静默成功。

---

## 9. 任务路由

`unified-model` 适合「客户端固定一个入口、模型在 AMKR 侧切换」；任务路由解决的是另一个问题：**不同任务该用不同模型和不同的采样参数**。把模型名与参数一起固化在服务端，客户端只要传任务名，就不必（也不能）关心这些细节。

在 WebUI 的 **任务路由** 页新建一个任务：

| 字段 | 说明 |
| --- | --- |
| 任务名 | 客户端要传的 `model`，如 `TASK_000001`；不能与模型 ID、别名或 `unified-model` 撞名 |
| 显示名称 | 可选；给**人**看的中文名（如「长文摘要」），只用于在任务页上辨认任务，不影响调用 |
| 首选模型 | 任务实际调用的模型。**可以先留空**，任务会先作为占位存在（见下） |
| 备选模型 | 可选；首选模型重试失败后自动切换，响应带 `X-AMKR-Fallback: true`。没有首选时不能填 |
| 推理强度 | 可选，`none`…`max` |
| 固定采样参数 | 可选，`temperature`、`top_p`、`top_k`、`frequency_penalty`、`presence_penalty`、`seed`、`stop`、`max_tokens` |

调用时把 `model` 写成任务名：

```bash
curl http://127.0.0.1:8000/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer amkr_your-local-api-key" \
  -d '{
    "model": "TASK_000001",
    "messages": [{"role": "user", "content": "hello"}]
  }'
```

说明：

- 任务名是**虚拟模型名**，不会出现在 `/v1/models` 里。这与模型别名不同：别名是一个模型的名字，任务名则是一整组路由与参数的别名；如果需要客户端直接调用的名字能在 `/v1/models` 里看到，请给模型加一个别名。
- 任务可以先**不选模型**（新建时首选模型留空）：先把名字、显示名与固定参数定下来，模型稍后再补。这样的任务被请求时会得到 `404`「任务 TASK_000001 尚未指定模型…」，**不会**退到 `unified-model` 或任何一个模型上——静默回落会让一个忘记选模型的任务照常服务，而调用方无从知道自己实际用的是别的模型。
- 任务 `params` 里固定了的采样参数会覆盖请求体中的同名参数；请求里**显式传了**这些参数会直接返回 `400`，而不是被静默忽略。不在列表里的参数照常透传。
- `reasoning_effort` 不再例外：任务固定了它就同样拒绝调用方传入。固定 `max_tokens` 时，`max_output_tokens` 也按同一个参数处理（同样 `400`）；发往 OpenAI 官方 Chat 或 Responses 时，`max_completion_tokens` 也不能重复传入。
- 任务不接受调用方指定 Key（`TASK_000001[main]` 返回 `400`）。Key 仍由目标模型自身的路由模式（`round_robin` / `priority` / `only_first`）决定，与第 7 节一致。
- 参数名写错（如 `temprature`）会在**保存时**就报错，不必等到请求时才发现。
- 走原生 Anthropic（`/v1/messages`）时，固定的 `stop` 会以 `stop_sequences` 发给上游 —— 那是 Anthropic 的叫法，发 `stop` 会被静默忽略。`reasoning_effort` 在原生路径上不发（与模型级设置一致）。
- 访问密钥不能访问任务名：任务自己固定的模型可能不在这把密钥的 `models` 清单里，绕过去等于清单失效。
- 删掉某个模型时，引用它的任务会被自动清理（首选模型没了删整个任务，只有备选没了则退化为单模型任务）。

### 9.1 工作空间：把任务集合分开

任务名只在**工作空间**内唯一。一个人或一个团队维护自己的任务时，不必再为了避让别人的名字而给任务名加前缀 —— 不同工作空间可以有同名任务，各指向自己的模型与参数。

> 本节讲怎么用。设计取舍、边界与兼容性契约见 [`WORKSPACE.md`](WORKSPACE.md)。

在 WebUI 的任务路由页，页面顶部有一个空间下拉：切换即换一组任务，选择会记住（刷新、切页回来都还在）。下拉里的「＋ 新建工作空间…」会弹出一个输入名字的对话框，建好后页面切过去，并把**面板 key** 交给你（见 [9.3](#93-把工作空间面板嵌进你自己的后台)）。

工作空间有两条产生的路：

- **建第一个任务时隐式产生**：不建 key 的空间就是这样来的，配置里不会留下空分组。
- **显式创建**（`POST /api/workspaces`，也就是上面那个对话框）：建出一个**带面板 key** 的空空间。带 key 的空间即使一个任务都没有也会保留 —— 应用侧「先建空间拿 key、之后才陆续填任务」正是这个时序，若因没有任务被清掉，那把 key 会在下一次配置写回时无声失效。

反过来说，删掉某个空间的最后一个任务：**不带 key** 的空间就消失了（空分组不留）；**带 key** 的空间留下。

下拉旁边的「改名」与「删除」作用于**空间自身**（不是当前任务）：

- **改名**把整组内容（任务与 `api_key`）一起搬到新名字下，任务内容一个字都不用动。目标名字已经有任务时报 `409`，不会合并两个空间。
- **删除**连同组内任务一起删除，**带 `api_key` 的空间连 key 一起失效**（嵌了面板的应用会立刻开始 401）。删完这个名字就不存在了，不会留下空壳；操作前会先弹确认。
- 两个按钮在**默认工作空间**上不可用：默认空间是不带 `X-AMKR-Workspace` 头的调用方命中的那个，改名会让全部缺省调用落空；它也没有放 key 的槽位。当前空间还没写进配置时（只是切过去了、还没建任务）也同样不可用，因为那时没有可改可删的分组。

对应的接口是 `GET|POST /api/workspaces`、`PUT /api/workspaces/{workspace}`、`DELETE /api/workspaces/{workspace}`（见 [`API.md`](API.md#get-apiworkspaces)）。

调用方用 `X-AMKR-Workspace` 头选择工作空间：

```bash
curl http://127.0.0.1:8000/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer amkr_your-local-api-key" \
  -H "X-AMKR-Workspace: teamA" \
  -d '{
    "model": "TASK_000001",
    "messages": [{"role": "user", "content": "hello"}]
  }'
```

- **不带这个头就是默认工作空间**，也就是配置文件的顶层 `tasks` 键。既有调用方因此无需任何改动。
- 头里的首尾空白会被裁掉；空串等价于默认工作空间。
- 该头**不会**转发给上游，不用担心它泄漏给供应商。
- 写了一个没建过的工作空间名**不是错误**：那里没有任务，于是按普通模型名继续解析，最终和「模型未配置」是同一个 `404`。
- 工作空间**只隔离任务**。模型 ID、别名与 `unified-model` 仍然全局唯一，任务名也不能与它们撞名 —— 否则路由语义会取决于查表顺序，这是全局唯一的判断。
- 访问密钥不能使用任务，带上这个头也一样（访问密钥不绑定工作空间，该头只用来选任务所在的空间，而它一律进不了任务路由）。

配置文件里，命名工作空间写在 `workspaces` 键下，每个空间一个 `tasks` 段（形状与顶层 `tasks` 相同），可以再带凭据与模型授权：

```json
{
  "config_version": 4,
  "tasks": {
    "TASK_000001": {"model": "gpt-4o", "params": {"temperature": 0.2}}
  },
  "workspaces": {
    "teamA": {
      "tasks": {
        "TASK_000001": {"model": "claude-sonnet-4", "params": {"temperature": 0.7}}
      }
    },
    "teamB-insight": {
      "api_key": "amkr_ws_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"
    },
    "worker": {
      "inference_key": "amkr_ik_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx",
      "models": ["gpt-4o"]
    }
  }
}
```

`workspaces` 是**可选**的新增字段，`config_version` 仍是 `4`：没有这个键的既有配置行为完全不变。工作空间随 `/api/config/export`、`/api/config/import` 一起迁移（但那条通道的导出会**剥掉** `api_key`）。

三个可选字段都让这个空间即使没有任务也保留：

- `api_key`：**面板 key**，用于[嵌入面板](#93-把工作空间面板嵌进你自己的后台)。
- `inference_key`：**推理 key**，用于调 `/v1`（见 [9.4](#94-用推理-key-把一个项目接进来)）。
- `models`：允许**直呼**的模型清单。省略 = 不限制，`[]` = 一个都不许直呼（只走任务名），
  有内容 = 只许这些。任务名不受它限制。

> `teamB-insight` 就是「带 key 的空空间」：它没有 `tasks` 也不消失。手写 `"teamB-insight": {}`（什么都不带）照旧会被清掉。`api_key` 与 `inference_key` 顶格写在这一个空间下，与供应商 Key 无关 —— 它们分别是嵌入面板与调用 `/v1` 的凭据。

#### 看各空间的用量与流向

WebUI 的「工作空间」页给出每个空间的用量读数，以及一张请求流向图（桑基图）：

```text
工作空间 → 请求模型 → 实际模型 → 供应商 → 上游 Key → 上游模型
```

流带越粗表示该段承载的请求越多，因此「哪个团队的任务、打到了哪个模型的哪家供应商的哪把 Key」一眼可读。**上游 Key 这一层**尤其必要：同一家供应商可以配多把 Key，只画到供应商会让两把 Key 的流量并成一条。宽度可以在**请求数**与 **Token** 之间切换：前者看调用次数，后者看实际消耗（长上下文的空间在 Token 视图下会明显更粗）。时间窗口与「用量统计」页共用同一套（含「全部历史」）。

同一份读数也可以通过接口取（`GET /ui/workspace-usage.json`，详见 [`API.md`](API.md#get-uiworkspace-usagejson)）。

有两点值得留意：

- **统计不是配额。** 归属只用于观测，不会用来拒绝任何请求。带不带头、带什么空间名，仍然只由任务与模型解析决定。
- **升级前的历史算「未归属」。** 工作空间归属从本版本才开始记录，因此旧数据的请求会显示为「未归属」，既不计入任何空间，也不出现在流向图里。页面会在图的上方说明这一点。这是刻意的：把这些历史摊到默认空间头上会凭空造出一段并不存在的用量。

### 9.2 迁移工作空间到另一台机器

工作空间有一套**独立的**导出/导入，与整台实例的配置迁移分开：

```bash
# 导出全部命名工作空间（带面板 key）
curl -X POST http://127.0.0.1:8000/api/workspaces/export \
  -H "Authorization: Bearer amkr_your-local-api-key" \
  -d '{}'

# 只导出其中两个
curl -X POST http://127.0.0.1:8000/api/workspaces/export \
  -H "Authorization: Bearer amkr_your-local-api-key" \
  -d '{"workspaces": ["teamA", "teamB-insight"]}'
```

拿到 `bundle` 后，在目标实例上导入：

```bash
curl -X POST http://127.0.0.1:8000/api/workspaces/import \
  -H "Authorization: Bearer amkr_your-local-api-key" \
  -d '{"config_revision": "<目标实例的版本号>", "bundle": { ... }}'
```

它和 `/api/config/export|import` 的差别正是它存在的理由：

| | `/api/config/*` | `/api/workspaces/*` |
| --- | --- | --- |
| 面板 `api_key` | **剥掉**（导出文件会被贴进工单与聊天记录） | **带上**（有意的凭据搬迁） |
| 供应商 / 模型 | 核心内容 | **不含**（搬的是命名空间，不是模型库） |
| 冲突时 | 按 `base_url` / key 去重、按模型 ID 合并 | 同空间整包覆盖，或加前缀改名 |

导入时**同名空间默认被整包覆盖**（含 `api_key`，旧 key 立即失效）。想保留自己已有的空间就加前缀：

```bash
curl -X POST http://127.0.0.1:8000/api/workspaces/import \
  -H "Authorization: Bearer amkr_your-local-api-key" \
  -d '{"config_revision": "…", "prefix": "imported-", "bundle": { ... }}'
```

于是导入的 `teamA` 变成 `imported-teamA`，一个都不覆盖。注意这时原空间还在、原 key 还在它手里，因此**克隆体必然拿到一把新 key**，响应里的 `rekeyed` 会给出它（`{"imported-teamA": "amkr_ws_…"}`）——嵌了面板的话记得把嵌入片段换成新的。

三点要有心理准备：

- **任务可能被清掉。** 因为包里不含模型库，任务引用的模型在目标实例上不存在时会被清掉，并在响应的 `removed_tasks` 里逐个列出（形如 `teamA/summarize`）。先把模型建好再导入，就能一个不丢。
- **`replaced` 里的空间，面板 key 已经换了。** 覆盖会带上包里那把 key，原来那把立即失效。响应把 `added` 与 `replaced` 分开报就是为了让你能去通知嵌入方更新嵌入片段。
- **`rekeyed` 里的空间是新 key。** 见上，克隆体的 key 与原空间不同。

如果包里某把 key 撞上了目标实例上**别处**的凭据（另一个空间、`local_api_key`，或任意一把访问密钥），导入会直接报错而不是悄悄换一个 —— 那把 key 多半已经嵌在别人的页面里，换掉之后旧 key 会指向别的空间，这种事不该被藏起来。错误信息会指出与哪个空间撞了，改掉重试即可。

导入前会自动备份当前配置（与配置导入一致）。

### 9.3 把工作空间面板嵌进你自己的后台

> 这一节是操作步骤。**接入方开发者**要看完整的集成指南（权限边界、凭据为什么走 fragment、
> 跨源限制、自定义 UI 要调哪些接口、排查表），见 [`PANEL.md`](PANEL.md)。

给工作空间一把**面板 key**，就能把一个只看得到这个空间的控制面板嵌进你自己的应用：

```html
<iframe src="http://127.0.0.1:8000/ui/panel.html#k=amkr_ws_你的面板key"
        width="100%" height="720" style="border:0"></iframe>
```

面板里能做的事：看本空间的用量与请求流向、列出/新建/修改/删除本空间的任务。别的一概不能 —— 看不了别的空间，改不了供应商与模型，也用不了 `/v1/*` 代理面。

**怎么拿到 key**

- 在 WebUI 的任务路由页点「＋ 新建工作空间…」，建好后会弹出 key，并提供「复制 key」与「复制嵌入片段」。**key 只显示这一次**，之后任何界面与接口都不再给出明文（工作空间目录刻意不返回它，配置导出也剥掉它），请当场存好。
- 应用侧可以自己在创建时指定（适合已有既定凭据的场景）：

  ```bash
  curl -X POST http://127.0.0.1:8000/api/workspaces \
    -H "Authorization: Bearer amkr_your-local-api-key" \
    -d '{"config_revision": "…", "name": "teamA", "api_key": "my-own-panel-key"}'
  ```

  不传 `api_key` 就由服务端生成（`amkr_ws_` + 43 位随机字符）。

**几条要注意的**

- **面板 key 会钉死在这个空间上。** 请求头 `X-AMKR-Workspace` 被**忽略** —— 就算有人改了嵌入片段里的头，也换不到别的空间。这正是这个模式要防的事：key 会出现在被嵌入页面的 URL 里，是最可能泄漏的位置。
- **凭据走 URL 的 `#` 片段，不是查询串。** 片段不会进 `Referer`，也不会进服务端访问日志；写成 `?k=…` 就会两头都留下明文。
- **面板绝不碰浏览器存储。** 它和后台 WebUI **同源**，而 WebUI 把本地管理 key 存在 `localStorage` 里 —— 面板一旦读写存储，一个嵌进第三方后台的页面就能拿到完整管理凭据。这是硬规则，探针会拦。
- 面板和 AMKR **不同源**时，用片段里的 `api` 指定基地址：`#k=amkr_ws_…&api=https://amkr.example.com`。
- 面板读的是 `GET /ui/workspace-panel.json`（只认面板 key），返回内容里的「未归属」恒为零 —— 没有归属的请求不属于任何空间，面板看不到也不该看到。
- 本项目没有设置 `X-Frame-Options` 或 CSP `frame-ancestors`，因此面板默认可被任意来源嵌入。这是有意的：嵌入是它的全部用途，安全性由 key 的范围承担，不由来源承担。

### 9.4 用推理 key 把一个项目接进来

把 AMKR 当作**多个项目共用的网关**时，给每个项目一把**推理 key**：它只能调 `/v1`，且**只属于配给它的那个工作空间**。

在 WebUI 的任务路由页点「＋ 新建工作空间…」，弹窗里会同时给出**面板 key 与推理 key**（两者都只显示这一次）；事后想换推理 key，点该空间的「模型授权」→「轮换推理 key」。用接口的话：

```bash
# 建空间：一次拿到两把 key
curl -X POST http://127.0.0.1:8000/api/workspaces \
  -H "Authorization: Bearer $AMKR_LOCAL_KEY" -H "Content-Type: application/json" \
  -d '{"config_revision": "…", "name": "my-project"}'

# 换一把推理 key（不动面板 key）
curl -X POST http://127.0.0.1:8000/api/workspaces/my-project/inference-key \
  -H "Authorization: Bearer $AMKR_LOCAL_KEY" -H "Content-Type: application/json" \
  -d '{"config_revision": "…"}'
```

项目侧把它当普通 OpenAI Key 用：

```bash
export OPENAI_BASE_URL=http://127.0.0.1:8000/v1
export OPENAI_API_KEY=amkr_ik_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
```

**几条要注意的**

- **推理 key 会钉死在这个空间上。** `X-AMKR-Workspace` 被**忽略**。这比面板 key 更要紧：推理 key 会被写进各个项目的**环境变量**，泄漏面比 URL 片段更宽；如果请求头能换空间，一把泄漏的 key 就等于所有空间的推理权限。
- **它调不了管理面**（`/api/*` 一律 `401`），包括本空间的任务增删改 —— 那些是运维的事。它也不能用 `unified-model`（全局计划，不属于任何空间）。
- **默认只能直呼「允许」的模型。** 空间的 `models` 没配就是不限制；配了 `[]` 就一个都不许直呼，只能用**任务名**。任务名不受清单限制 —— 任务自己固定的模型就是该空间被授权用的。想收窄直呼范围，在「模型授权」里勾选（清单按解析后的真实模型判定，写别名不会绕过）。
- **`/v1/models` 看到的就是它被授权的那份清单**，可以直接用它做客户端侧的模型下拉：配了 `models` 就是它，没配就是该空间的任务名。额度冻结不会把模型从清单里摘掉，冻结期间调用会返回 `503`。
- **面板 key 不能调 `/v1`，推理 key 也不能读面板。** 两把凭据各管一面，用错会拿到 `401`。
- 配置导出（`/api/config/export`）会**剥掉**两把 key；工作空间整包迁移（[9.2](#92-迁移工作空间到另一台机器)）则**带上** `api_key`。系统提示：导出文件常被贴进工单与聊天记录，凭据不适合随它走。

---

## 10. 显式指定某个 Key

如果只想让单次请求使用某个 Key，可以把 `model` 写成：

```text
模型ID[key name]
别名[key name]
unified-model[key name]
```

示例：

```json
{
  "model": "fast-mini[openai-backup]",
  "messages": [{"role": "user", "content": "hello"}]
}
```

这次请求会：

1. 先把 `fast-mini` 解析到真实模型 `gpt-4o-mini`。
2. 在该模型绑定的 Key（`targets[]` 展开后的 Key）中找到 `name` 为 `openai-backup` 的那个，并转发给对应的供应商。
3. 转发给上游时仍使用真实模型 ID `gpt-4o-mini`（`upstream_model` 与本地模型 ID 不同时使用前者）。

同一模型下 Key 名称必须非空且唯一；Key 由供应商管理，多个模型可以共用同一个供应商 Key（解析后可能显示为 `供应商ID-Key名` 的限定名称）。

---

## 11. 本地鉴权

配置里有 `local_api_key` 时，下列接口需要鉴权：

- `/v1/models`
- `/v1/{path}` 代理接口
- `/metrics`
- `/api/*` 管理接口

支持两种传法：

```http
Authorization: Bearer amkr_your-local-api-key
```

或：

```http
x-api-key: amkr_your-local-api-key
```

`/health` 不需要鉴权。

### 在 WebUI 中登录

启用 WebUI（`--webui`）后访问 `/ui/`：未授权时管理面**不会**就地弹出表单，而是整页跳转到登录页 `/ui/login.html`，在那里粘贴本地鉴权 Key。验证通过后回到你原本要打开的页面（深链不丢）。

Key 只保存在浏览器 `localStorage`（`amkr.apiKey`），**不会写进 URL**——URL 会进历史记录、Referer 与截图。会话中途失效（例如在设置页重置了本地鉴权 Key）会跳回登录页并提示"已失效"；服务连不上时则保留已填内容并提供"重试连接"。登录页会拒绝站外的 `?next=` 地址，避免被用作开放重定向。

如果 `local_api_key` 为空（未启用本地鉴权），登录页会直接放行，不会拦人。

如果 `local_api_key` 为空，则本地接口不启用鉴权。只有在完全可信的本机环境中才建议这样做；如果监听地址改成 `0.0.0.0`，请务必启用鉴权并配置防火墙。

---

## 12. 查看健康状态和模型列表

健康检查：

```bash
curl http://127.0.0.1:8000/health
```

模型列表：

```bash
curl http://127.0.0.1:8000/v1/models \
  -H "Authorization: Bearer amkr_your-local-api-key"
```

`/health` 会返回服务状态、配置路径、本地鉴权状态、公开模型、Key 指纹、冷却状态等信息。

---

## 13. 查看统计和日志

命令行查看配置摘要：

```bash
auto-model-key-router --config router-config.json --show-config
```

查看最近运行日志和调用统计：

```bash
auto-model-key-router --config router-config.json --show-logs
# 指定最近 50 行日志
auto-model-key-router --config router-config.json --show-logs 50
```

HTTP 查看聚合统计：

```bash
curl http://127.0.0.1:8000/metrics \
  -H "Authorization: Bearer amkr_your-local-api-key"
```

查看最近一小时的分钟时间桶和最近 24 小时调用明细：

```bash
curl "http://127.0.0.1:8000/metrics/series?hours=1&bucket_seconds=60" \
  -H "Authorization: Bearer amkr_your-local-api-key"

curl "http://127.0.0.1:8000/metrics/requests?hours=24&limit=50" \
  -H "Authorization: Bearer amkr_your-local-api-key"
```

调用明细传入 `all_history=true` 可与 CLI 的“全部”时间范围保持一致。

统计会持久化写入 SQLite，默认文件为缓存目录下的 `metrics.sqlite3`。返回数据包含：

- 总请求数、成功、失败、重试。
- prompt / completion / total tokens。
- 缓存命中和缓存 token 统计。
- 总耗时、平均耗时、首 token 耗时。
- 状态码分布。
- 按真实模型、请求模型名、Key、本地调用、工作空间调用和访问密钥调用拆分的聚合。
- 按供应商、上游模型和 Key 拆分的调用明细与聚合。
- 补零的服务端时间桶，以及带稳定游标的逐次上游调用明细。

升级前（v3 及更早）写入的历史统计行可能带有模型池（pool）归因，v4 不再产生该字段；这类历史数据会与无归因数据一起按 `unattributed` 汇总，不会根据当前配置反推，也不会参与当前配置的模型池概念。调用明细和时间桶支持 `attributed=true|false` 筛选。

---

## 14. 成本估算（原厂分组报价）

AMKR 记录用量而非美元账单。后端读取时按单次请求选择费率，再合计到账号、时段和模型。金额为 **USD**，Token 单价按每百万计，媒体另有按张、按秒的计量。

### 在哪里看

| 位置 | 内容 |
| --- | --- |
| 「成本」页 | 估算成本、模型成本排行、成本构成（输入 / 缓存读 / 缓存写 / 输出）、供应商成本、最近请求成本，以及可核对的单价明细表 |
| 「概览」页 | 「估算成本」KPI、请求流里每条请求的估算成本（悬停可见匹配到的单价），以及「模型成本排行」卡 |
| 「用量统计」页 | 按模型 / 调用方 / **上游 Key** / **访问密钥** / 模型-上游 Key 维度的历史用量明细表（含 Token 与缓存率），成本明细见「成本」页 |

### 价格目录怎么来的

服务启动时并行拉取 [LiteLLM 价格数据](https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json) 和 [models.dev](https://models.dev/api.json)。每个来源独立缓存、每 6 小时复验，支持条件请求。只下载公开数据，不运行第三方代码或上传模型、调用记录、密钥。

WebUI 通过 `GET /ui/pricing.json` 读取这份快照（与 `/ui/` 同级、不需要鉴权）。想让界面拿到价格，`webui_enabled` 必须为真。

目录取回失败**不会清空**已有价格：界面继续显示上一次成功的价格，并提示"当前显示的是上次成功获取的价格"。服务刚启动、尚未取到时，成本一律显示 `—`。

### 匹配规则

按 `upstream_model`（真正发给上游的模型名）匹配，大小写不敏感。允许 `cn:`、与来源一致的厂商前缀和已核实的少量别名（如 DeepSeek V4.1 Flash 对应 `deepseek-flash`）。不会随意截断版本或把上游自定义别名套给相似型号。

用 `upstream_model` 而不是 `model_id`：后者是你自取的本地路由名，价格表里不可能有。因此**没有 upstream 归因的历史请求无法计价**，显示 `—`。

核对原厂分组和模型家族，优先使用 LiteLLM 整条费率，缺失时由 models.dev 补充。不会把第三方平台同名模型的低价混入。数据是社区目录转录的报价，并非逐条向原厂核验的实时账单。

### 计费口径

按 token **类别**分别计价：

| 类别 | 取哪个字段 | 用哪个单价 |
| --- | --- | --- |
| 普通输入 | `prompt_tokens` 扣除下面两类缓存量 | `input` |
| 缓存读 | `cache_read_input_tokens`，为 `0` 时退回 `cached_tokens` | `cache_read` |
| 缓存写 | `cache_creation_input_tokens` | `cache_write` |
| 输出 | `completion_tokens` | `output` |

缓存价缺失时**回退到输入价**，绝不当成 `0`。

举例：某次请求 prompt 1,000,000 token（其中缓存读 400,000、缓存写 100,000）、输出 200,000 token，模型单价 `input=3 / output=15 / cache_read=0.3 / cache_write=3.75`：

```
(500000×3 + 400000×0.3 + 100000×3.75 + 200000×15) ÷ 1,000,000 = $4.995
```

### 必须知道的偏差

- **这是估算，不是账单。** 目录价格与上游实际计费可能有出入（区域价、合约价、促销）。未报告服务档按标准档估算；分时价使用记录时间与目录中的 UTC 周时段，不另推断节假日或历史调价。
- **金额会变。** 成本不落库，是按当前目录现算的；目录更新后，历史请求的估算金额会跟着变。
- **未匹配的部分不计入，也不当成 0。** 界面上会标出「x/y 项有定价」与「计价覆盖率」。覆盖率明显不足时，合计金额低于真实开销是正常的——**不要把它当成完整账单**。
- **整次请求选档。** 例如 Astra 输入超过 272,000（含缓存）按长上下文费率计算整次；两次各 150,000 输入不会因合计超过门槛而加价。
- **媒体分类。** 图片 Token、图片张数和视频秒数不互换。输入分类不全时按可证部分标注下限，缺少分辨率或实际时长不按请求参数猜测。新采集维度需要同时升级托管 Worker；不回填历史未知分类。
- **不做汇率换算。** 金额固定是 USD。

---

## 15. 使用访问密钥

给外部使用者（同事、试用方、第三方应用）分发凭据时，**不要把自己的 `local_api_key` 交出去** —— 它是完整权限，泄漏一把就等于交出整个实例。改用**访问密钥**：每把密钥自带两份清单，限定它能用哪些供应商、能调哪些模型，并且可以一人一把、随时停用与轮换。

访问密钥取代了原先固定的 `amkr-visitor`（已整体移除，那个字符串现在和其它错误凭据一样被 `401` 拒绝）。它不需要额外安装，也没有可选依赖。

### 15.1 在配置里定义

`access_keys` 是配置的顶层字段，形状是 `{"<key_id>": {...}}` —— 用对象而不是数组，因为 `key_id` 是更新与轮换时的稳定定位符：

```json
{
  "access_keys": {
    "trial-a": {
      "name": "试用账号 A",
      "key": "amkr_ak_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx",
      "enabled": true,
      "providers": ["openai"],
      "models": ["gpt-4o-mini", "fast-mini"]
    }
  }
}
```

| 字段 | 必填 | 说明 |
| --- | --- | --- |
| `name` | 否 | 给人看的标识（WebUI 列表与日志用），不参与鉴权；省略时回落到 `key_id` |
| `key` | **是** | 密钥明文，鉴权时按恒定时间比较 |
| `enabled` | 否 | 默认 `true`；为假时立即失效，但配置保留（便于临时停用而不丢清单） |
| `providers` | 否 | 允许使用的**供应商 ID** 清单 |
| `models` | 否 | 允许使用的**模型名**清单（真实模型 ID **或**别名） |

两份清单都是**三态**：

| 取值 | 含义 |
| --- | --- |
| 省略字段 | **不限制**（能用所有供应商 / 所有模型） |
| `[]` | 一个都不许 |
| `["openai"]` / `["gpt-4o-mini"]` | 只许这些 |

「省略」与「`[]`」是**两种不同的授权状态**，必须能区分：把空数组当成「不限制」，运维写下的禁令就会静默失效；把它显示成「未限制」，看板上就会以为这把 key 什么都能用。

`models` 按调用方**写的原始名字**比对，比对发生在**别名解析之前** —— 因此清单里可以写别名（上面例子里 `fast-mini` 就是别名），而只要清单限制了模型，同一个模型换成别的写法一样会被拒。

写错一个名字会让某把已经分发出去的 key 静默少一项权限，而调用方只看到 `403`，所以清单里的每个供应商与模型名都会在**写盘时**逐个校验存在性，写错直接报错。

### 15.2 用 WebUI 或管理 API 创建（推荐）

手写明文 key 不是必需的：WebUI 的**访问密钥**页（配置分组下）可以新建、改名、启停、改清单、轮换与删除。新建时服务端会生成 `amkr_ak_` + 43 位 base64url（共 50 字符）的密钥，**明文只显示这一次** —— 列表页只回指纹，之后任何界面与接口都不再给出。请当场存好。

页面上两份清单是**勾选**而不是手写：候选来自当前配置里已有的供应商 ID 与模型名，每个选择器带一个「不限制（允许全部）」开关（对应上表的「省略字段」），关掉它再勾选就是限定为这些，**一个都不勾 = `[]`（一个都不许）** —— 三态在界面上互不混淆。模型候选里**真实 ID 与别名是各自独立的一项**：清单按调用方写的原始名字逐字比对（见上），调用方会写别名时要把别名也勾上，只勾真实 ID 并不放行别名写法。清单里若还留着当前配置已找不到的名字（模型被改名或删掉了），会以高亮卡片显示并标出，不会悄悄丢掉。

集成到自己的系统里时走管理 API（[`API.md`](API.md#访问密钥接口)）：

```bash
curl -X POST http://127.0.0.1:8000/api/access-keys \
  -H "Authorization: Bearer amkr_your-local-api-key" \
  -H "Content-Type: application/json" \
  -d '{"name": "试用账号 A", "providers": ["openai"], "models": ["gpt-4o-mini"]}'
```

响应里带明文 `key`（仅此一次）。轮换用 `POST /api/access-keys/{key_id}/rotate`，旧 key **立即失效**。

### 15.3 调用示例

访问密钥**不绑定工作空间**：它和本地主凭据一样跟着 `X-AMKR-Workspace` 头走。

```bash
curl http://127.0.0.1:8000/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer amkr_ak_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx" \
  -d '{
    "model": "gpt-4o-mini",
    "messages": [{"role": "user", "content": "hello"}]
  }'
```

### 15.4 限制

- 请求的模型名必须在这把 key 的 `models` 清单里（省略即不限制），且该模型至少要有一把属于 `providers` 清单的上游 Key。两处任一不满足都是 `403` 与「访问密钥 \<名字\> 无权访问模型: \<名字\>」。
- **不能用 `unified-model`**：那是运维为整台实例挑的全局计划，不属于任何清单能收窄的范畴。
- **不能用任务名**：任务自己固定的模型可能不在这把 key 的 `models` 清单里，绕过去等于清单失效。
- 不能访问 `/metrics`、`/metrics/*` 与 `/api/*` 管理接口 —— 它是推理凭据，不是管理凭据。
- `/v1/models` 返回的是**按这把 key 两份清单收窄后**的清单（先按供应商排掉没有启用 Key 的模型，再按模型名排掉未授权的），不会列出 `unified-model`。任务名也不在其中。额度冻结不会改变清单，冻结期间调用返回 `503`。
- 被**停用**（`enabled: false`）时返回 `403` 与「访问密钥已被停用: \<名字\>」，而不是 `401`：停用是可恢复的已知身份，认错凭据不是，两者的排查方向完全不同。
- 明文只在**新建**与**轮换**的响应里出现；已有的 key 一律只回指纹。

### 15.5 与工作空间推理 key 的区别

两把都是受限的 `/v1` 凭据，取舍不同：

| | 访问密钥（`amkr_ak_`） | 工作空间推理 key（`amkr_ik_`） |
| --- | --- | --- |
| 绑定工作空间 | 否，跟随 `X-AMKR-Workspace` 头 | 是，空间由 key 钉死，请求头被忽略 |
| 能否用任务名 | 不能 | 能（任务名是该空间天然隔离的调用方式） |
| 收窄维度 | 供应商 + 模型名 | 该空间的 `models` 清单（或退化为任务名） |
| 适合 | 发给外部使用者、按人收窄与轮换 | 配进各项目的环境变量，做多项目共用网关 |

详见 [9.4 用推理 key 把一个项目接进来](#94-用推理-key-把一个项目接进来)。

### 15.6 让持有者看自己的用量（访客看板）

访问密钥的持有者可以打开 **`/ui/guest.html`**，用自己的 key 登录，看到**这把 key 自己**的用量：

- 四张汇总瓦片：请求数、成功率、Token、平均耗时；
- 按**模型**与按**供应商**的请求排行；
- 按**上游模型**的**花费估算**（按原厂分组报价逐次估算，未匹配的部分不计入，金额不是账单）；
- **最近调用明细**：时间、模型、供应商、状态码、Token、耗时。失败标红，"没拿到响应"与 4xx/5xx 分开显示，重试过的请求额外打标。

拿到 key 的步骤：管理员在 **访问密钥** 页创建后，把明文（只在新建/轮换响应里出现一次）发给使用者，并告诉他看板地址 `/ui/guest.html`。

几条边界：

- **只读**。看板一个写接口都不调；清单的调整仍然要在管理面的「访问密钥」页做。
- **看不到明文 key**。页头只显示配置里的**名字**与 key 的尾号 6 位，够确认"看的是哪一把"，不足以被拿去调用——这一页常被投屏或截图。
- 凭据存在浏览器的 `localStorage`，键名 `amkr.guestAccessKey`。与 WebUI 管理面的 `amkr.apiKey` **分开**：同一个浏览器里既登录管理面又看看板时，两边不会互相覆盖。
- key **无效**（被删/被轮换）时看板说"无效"并请人重新填写；key 被**停用**时说"已被停用"并指向管理员。两者的处理方式不同，因此文案也不同。

---

## 16. 接入 Claude Code

AMKR 支持 Anthropic Messages 风格入口 `/v1/messages`，可供 Claude Code 使用。

在 **集成 → Claude Code** 中只需点「应用」：AMKR 写入路由与本地鉴权，并把**当前可用的全部模型**注入 Claude Code 的模型选择器；点「回退」恢复首次应用前的完整文件内容。没有「路由模式」需要选择。

要求 `local_api_key` 不为空。应用前请先在 AMKR 的**模型路由**页配置好模型——注入的清单就是它，未配置的模型名调不动。

AMKR 会更新：

```text
~/.claude/settings.json
# 或 CLAUDE_CONFIG_DIR/settings.json
```

写入的核心内容：

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "http://127.0.0.1:8000",
    "ANTHROPIC_AUTH_TOKEN": "amkr_your-local-api-key",
    "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
    "CLAUDE_CODE_ATTRIBUTION_HEADER": "false"
  },
  "modelPicker": {
    "replaceBuiltInOptions": true,
    "options": [
      { "model": "gpt-5.5" },
      { "model": "my-gpt" },
      { "model": "unified-model", "description": "AMKR 统一模型：按路径与任务自动路由" }
    ]
  }
}
```

几点必须知道：

- **旧版本写入的 `ANTHROPIC_MODEL`、`ANTHROPIC_DEFAULT_HAIKU_MODEL`、`ANTHROPIC_DEFAULT_SONNET_MODEL`、`ANTHROPIC_DEFAULT_OPUS_MODEL` 会被删除**：它们把每次会话（含 haiku 后台任务）钉在同一个模型上，留着会让选择器形同虚设。
- `modelPicker` 需要 **Claude Code ≥ 2.1.242**；更老的版本不认这个字段（只会看到默认模型）。`replaceBuiltInOptions: true` 表示选择器只列 AMKR 的模型：`ANTHROPIC_BASE_URL` 已经指向 AMKR，内置的 Anthropic 行在这里必然调不通。
- 顶层的 `model` 只在缺失或指向 AMKR 不认识的名字时才被改写成 `unified-model`（或清单里的第一个模型）：它是**新会话的默认模型**，指向一个不存在的模型会让新会话直接失败；你在 `/model` 里的选择优先于它。
- 如果同名环境变量是你在 shell 里 `export` 的，AMKR 不会去动系统环境；请自己取消，并**重启 Claude Code** 后再验证。
- 客户端会对不在它内置清单里的模型名打一行非致命提示（无头 `-p` 下是 `[claude-code:unrecognized_model] {"model":"…"}`），但**请求照常发出**：实测 `--model mini`（别名）、`--model claude-sonnet-4-5`（模型 ID）与不带 `--model`（走顶层默认 `unified-model`）都能正常完成，AMKR 侧收到的是**逐字原样的名字**。这句话只是客户端的提示，不是错误。

应用前的原始配置会备份到 AMKR 缓存目录，可在 WebUI 的集成页回退。

---

## 17. 接入 Codex

AMKR 支持 OpenAI Responses 风格入口 `/v1/responses`，可供 Codex 使用。

在 **集成 → Codex** 中只需点「应用」：AMKR 写入 AMKR Provider 与 `auth.json` 的本地鉴权 key，并生成一份模型目录文件，把**当前可用的全部模型**交给 Codex 的 `/model` 选择器。没有「路由模式」需要选择。

AMKR 会更新：

```text
~/.codex/config.toml
~/.codex/auth.json
~/.codex/amkr-models.json          （新增：AMKR 独占的模型目录）
# 或 CODEX_HOME/config.toml 等
```

`config.toml` 里写入的核心配置类似：

```toml
model_provider = "OpenAI"
model_catalog_json = "C:/Users/me/.codex/amkr-models.json"

[model_providers.OpenAI]
name = "OpenAI"
base_url = "http://127.0.0.1:8000/v1"
wire_api = "responses"
requires_openai_auth = true
```

`auth.json` 会更新本地鉴权 key：

```json
{
  "OPENAI_API_KEY": "amkr_your-local-api-key"
}
```

几点必须知道：

- **需要 Codex ≥ 0.105.0**（`model_catalog_json` 从该版本开始支持），推荐直接升级到最新版；升级后用 `codex debug models` 自查目录是否被读到。配置只在启动时加载，改完模型名单要**重启 Codex**。
- `model` / `review_model` 只在缺失、或指向 AMKR 不认识的名字时才被改写（新会话的默认模型不能指向不存在的名字）；你自己选的、AMKR 也能提供的模型原样保留，连同行尾注释与排版。`model_reasoning_effort` **完全不动**。
- 目录文件由 AMKR 独占，重新应用集成会覆盖它；目录里的 `models` 为空会让 Codex **启动失败**，因此 AMKR 在没有可用模型时会直接报错、不会写出空目录。
- 用户手写的注释、空行、行尾注释与空白排版原样保留：只动上面那几个键。唯一的例外是 **TOML 表顺序**——写入 `[model_providers.OpenAI]` 时同属 `model_providers` 的表会被归并到一起，自定义表可能挪到它后面；语义等价，回退恢复的是原始文件本身。

应用前的原始配置（含目录文件与 `auth.json`）同样会备份，可在 WebUI 的集成页回退。

---

## 18. 接入 Pi Agent

在 **集成 → Pi Agent** 中只需点「应用」：AMKR 写入 `amkr` 提供商，并把**当前可用的全部模型**（含配置了 `unified-model` 时的它）交给 Pi 的 `/model` 选择器。没有「路由模式」需要选择。

AMKR 会更新：

```text
~/.pi/agent/models.json
# 或 PI_CODING_AGENT_DIR/models.json
```

它会保留其他自定义提供商，并写入 `amkr` 提供商：

```json
{
  "providers": {
    "amkr": {
      "baseUrl": "http://127.0.0.1:8000/v1",
      "api": "openai-completions",
      "apiKey": "amkr_your-local-api-key",
      "authHeader": true,
      "models": [
        { "id": "unified-model", "contextWindow": 262144 },
        { "id": "gpt-5.5", "contextWindow": 262144 },
        { "id": "my-gpt", "contextWindow": 262144 }
      ]
    }
  }
}
```

清单口径对所有客户端一致：**至少有一把启用 Key** 的模型 ID 与别名，加上已配置的 `unified-model`（没配 `unified-model` 时不会列出一个必然失败的名字）。Pi 的 `/model` 会继续显示其内置及其他自定义提供商的模型；选择 `amkr/unified-model` 会经由 AMKR 的统一路由，选择其他 `amkr/<模型或别名>` 则直接请求对应的 AMKR 模型。模型增删或禁用后，重新在集成页应用即可同步。

---

## 19. 请求兼容说明

AMKR 的代理入口是 `/v1/{path}`，主要兼容：

| 客户端入口 | 实际转发 | 说明 |
| --- | --- | --- |
| `/v1/chat/completions` | `/v1/chat/completions` | OpenAI-compatible 主路径 |
| `/v1/messages` | 默认原生 `/v1/messages`，不支持时回退 `/v1/chat/completions` | Anthropic Messages 原生优先；可用 URL 级 `upstream_routes[base_url].anthropic` 改原生路径 |
| `/v1/messages/count_tokens` | 本地处理 | 返回 token 估算，不访问上游 |
| `/v1/responses` | 默认探测 `/v1/responses`，不支持时回退 `/v1/chat/completions`；配置 URL 级 `upstream_routes[base_url].responses` 时改原生 Responses 路径 | Responses 原生透传或转 Chat Completions |
| `/v1/decide`、`/v1/classify` | 原样转发到同名上游路径（`v1/decide`、`v1/classify`） | 结构化决策端点（Laya / Jev 等）。**不带 `model` 时按 `laya` 路由**，见下 |

### 结构化决策端点（`/v1/decide` 与 `/v1/classify`）

Laya / Jev 这类结构化决策模型的规范调用**不带 `model`**：用哪个模型由上游按 Key 决定。AMKR 需要有模型名才能选 Key，因此这两个端点上的请求按以下规则处理：

- 请求体里带了可用的 `model`：按它路由（与其它端点一致），不会改道。
- 请求体里没有 `model`（或为 `null` / 空串）：按名为 **`laya`** 的路由路由。因此需要在 AMKR 里**建一条叫 `laya` 的模型路由**，并把服务这类端点的供应商 Key 绑上去——"哪些 Key 服务 /v1/decide"就是这么表达的。
- 这类请求的**请求体逐字节原样转发**（不带 `model` 的体不参与 AMKR 的改写），上游收到它自己规范的形态。
- 配置里没有 `laya` 路由时返回 `404`「模型 laya 未配置；请先在 AMKR 的模型设置中配置该模型」，而不是 `400`「请求体中缺少 model 字段」。

转换到 Chat Completions 时，兼容处理包括：

- `max_output_tokens` → `max_tokens`
- `stop_sequences` → `stop`
- Responses 的 `instructions`、function call、function output 和 tools 转换
- Anthropic 的 `system`、`tools`、`tool_use`、`tool_result` 转换
- `stream: true` 时自动补充 `stream_options.include_usage=true`，并从 SSE chunk 中提取 usage 用于统计

**OpenAI 官方接口**：无需额外配置。AMKR 按每次实际请求的目标地址判断，不看供应商名称。发往 `https://api.openai.com/v1/chat/completions` 时，旧客户端的 `max_tokens` 会转成 `max_completion_tokens`；发往官方 `/v1/responses` 时使用 `max_output_tokens`。新旧字段同时出现时，优先保留目标接口的标准字段。第三方中转不应用这组规则。

采样参数按解析后的上游模型和生效的推理强度处理。例如 `gpt-6-luna` 默认开启推理，客户端即使传了 `temperature: 0`，AMKR 也会省略它；显式设置 `reasoning_effort: "none"` 且没有模型或任务设置覆盖时，才会保留。`gpt-5.4` 默认不推理，未指定强度时会保留温度。AMKR 不会为兼容采样而关闭推理。

Luna 的 Chat 请求不发送 `stop`。需要同时使用推理和函数工具时，请用 Responses；该接口不发送停止序列，不支持采样时也只从 `include` 中移除 `message.output_text.logprobs`，其余选项保持不变。

高级多模态、托管工具等能力仍取决于上游 OpenAI-compatible 服务的兼容程度。

---

## 20. 常见问题

### 请求返回 401 / 403

检查两层 Key：

1. 请求 AMKR 时传的凭据是否有效：本地 Key 需等于 `local_api_key`；访问密钥需是配置里 `access_keys.*.key` 之一且 `enabled` 不为假。`403` 且文案是「访问密钥已被停用」时把它重新启用即可；`401` 说明凭据本身就认不出来。
2. `403` 且文案是「访问密钥 \<名字\> 无权访问模型」时，检查该模型的供应商是否在这把 key 的 `providers` 清单里、请求写的模型名是否在 `models` 清单里（见 [第 15 节](#15-使用访问密钥)）。
3. 配置里模型绑定的供应商 Key（`providers.*.keys.*.api_key`）是否有效。

### 请求返回 404 模型不存在

检查请求体里的 `model` 是否是：

- 真实模型 ID；或
- 该模型的 `aliases[]`；或
- 已配置的 `unified-model`；或
- 已配置的任务名（`TASK_XXXXXX`，见 [第 9 节](#9-任务路由)）；或
- 访问密钥的 `models` 清单里列出的真实模型 ID 或别名（清单外的名字一律 `403`，见 [第 15 节](#15-使用访问密钥)）。

### 请求任务名返回 400

任务路由会拒绝两类请求（见 [第 9 节](#9-任务路由)）：

- **显式传了任务已固定的采样参数**：错误信息会列出冲突的参数名。任务固定了什么就不能再传什么，去掉这些字段即可。
- **写了 `TASK_XXXXXX[key]`**：任务不接受调用方指定 Key，Key 由目标模型自身的路由模式决定。

`reasoning_effort` 也在这条规则之内。任务固定 `stop` 时不要传 `stop_sequences`；固定 `max_tokens` 时不要传 `max_output_tokens`，走 OpenAI 官方 Chat 或 Responses 时也不要传 `max_completion_tokens`。

### 请求任务名返回 404

两种原因，错误文本会区分开：

- **「任务 TASK_XXXXXX 尚未指定模型」**：这个任务建的时候没选首选模型（可以先建占位）。到**任务路由**页给它选一个模型即可，选完立刻生效，不必重启。
- **「任务 TASK_XXXXXX 指向的模型 xxx 未配置」**：任务指向的模型当前没有**启用**的 Key（一条都没绑定，或绑定的都被禁用了）。先在**模型路由**页给该模型绑定或启用 Key，或在**任务路由**页把任务改指向一个可用模型。删掉模型时引用它的任务会被自动清理，所以这个错误通常出现在「模型被解绑或禁用了所有 Key」的情况下。

### 请求返回 503 没有可用 Key

可能原因：

- 该模型没有启用的 Key。
- Key 都在冷却中。
- 用的是访问密钥，而该模型的全部上游 Key 都不在这把 key 的 `providers` 清单里（此时错误文案是「无权访问模型」，不是 `503`）。

### 修改配置后是否需要重启？

配置文件和管理 API 写入后，运行中的服务会热加载。系统服务、监听地址/端口等运行参数变化时，建议重启服务。

### 如何迁移配置到另一台机器？

使用 WebUI 的**设置 → 配置迁移**：

1. 源机器点「导出」，得到一份可迁移配置 JSON。
2. 目标机器把它粘进文本框，点「导入配置」。

迁移内容包含模型、上游 Key、任务与工作空间；本机的**入站凭据**（`local_api_key`、各空间的
`api_key` / `inference_key` 与全部访问密钥）**不随配置走** —— 导出文件常被贴进工单与聊天
记录，带上凭据等于把它们散出去。目标端已有的监听地址、本地鉴权、路径等本机设置会保留。

> 这条通道**不含面板 `api_key`**（导出文件常被贴进工单与聊天记录，不适合带凭据）。只想
> 搬工作空间、并且要把面板 key 一起带走时，用 [9.2](#92-迁移工作空间到另一台机器) 那条
> 独立通道。访问密钥没有任何带凭据的迁移通道：在目标实例上重新建一把即可。
