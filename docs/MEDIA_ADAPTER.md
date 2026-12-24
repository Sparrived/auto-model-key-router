# 媒体协议转换（Media Adapter）配置与使用指南

本文档说明 AMKR 内置的通用媒体协议适配能力：把客户端发来的标准 OpenAI Images API（`/v1/images/generations`、`/v1/images/edits`）和兼容的视频生成 API（`/v1/videos`、`/v1/videos/generations` 等）请求，在**已选定实际路由目标（Provider + Credential + upstream_model）之后、发起上游请求之前**，按目标配置转换为上游 Chat Completions（`POST .../chat/completions`），再把上游返回的图片或视频结果解析、渲染回标准媒体响应。

所有能力原生运行在 AMKR 进程内，不需要部署独立的协议转换服务，也不通过 HTTP 回环调用 AMKR 自己的 `/v1/chat/completions`。

---

## 1. 设计与作用

### 1.1 解决的问题

部分图片/视频生成上游（例如 Flow2API）只实现了：

- `POST /v1/chat/completions`
- `POST /v1beta/models/{model}:generateContent`

而没有实现 `POST /v1/images/generations`、`POST /v1/images/edits`、`POST /v1/videos`、`POST /v1/videos/generations`。未启用适配时，AMKR 按原行为把 `/v1/images/edits` 透传到上游同名接口，上游返回 HTTP `404`。

启用 `chat_completions` 媒体适配后：

```text
客户端                                AMKR                                     上游
  │ POST /v1/images/edits (model=flow-banana-3)  │                                 │
  │ ──────────────────────────────────────────> │ 1. 正常 Access Key / 工作空间鉴权 │
  │                                             │ 2. 路由解析、选目标与凭据        │
  │                                             │ 3. 按目标配置决定协议            │
  │                                             │    POST /v1/chat/completions     │
  │                                             │    model = upstream_model        │
  │                                             │ ──────────────────────────────> │
  │ 200 OK {"created":..., "data":[{"url":...}]} │ 4. 解析 Markdown/Base64 图片结果  │
  │ <────────────────────────────────────────── │                                 │
```

### 1.2 通用、配置驱动、无供应商特判

- **是否转换、用什么协议转换**只由 `media_adapter` 配置决定，代码不检查供应商名称、供应商 ID 或域名来决定协议，也不根据模型名（如 `banana`、`omni`）决定协议。
- 内置协议枚举：
  - `native`：原生媒体协议透传（AMKR 既有行为）。
  - `chat_completions`：将媒体生成请求转换为上游 Chat Completions，并解析媒体结果。
- 内置参数与响应预设（`profile`）：
  - `openai`（也可写 `generic`）：**通用 OpenAI Chat**。只做通用多模态消息与 `generationConfig` 映射；默认 `max_n = 1`（不支持一次多张的上游必须显式拒绝 `n > 1`），默认输出解析器为 `generic`。
  - `flow`（也可写 `flow2api`）：**Flow2API 参数与响应映射预设**。按 Flow2API 源码把尺寸/时长/比例/分辨率映射到 `generationConfig.imageConfig.*`、`generationConfig.videoConfig.*` 和 `n`，默认 `max_n = 4`，默认识别 Flow2API 固定比例模型后缀、`/tmp/` 缓存地址与 `<video>` 输出。
- 后续新增协议或解析器时可在 `internal/mediaadapter` 的枚举/预设注册点扩展，不需要改动代理主调度器。

### 1.3 默认完全向后兼容

- 未配置 `media_adapter` 的供应商和模型目标，所有接口行为与改动前完全一致（请求体逐字节透传、只替换 `model` 或表单 `model`）。
- 仅对 `POST /v1/images/generations`、`POST /v1/images/edits`、`POST /v1/videos`、`POST /v1/videos/generations` 这四个入口生效：
  - `chat/completions`、`messages`、`responses`、Gemini 原生接口、Embeddings、Rerank、Audio、Images Variations、CPA Worker、Tasks/Workspace 选路、自定义 `upstream_routes` 均**不做**媒体转换。
  - 原生 Chat Completions 不会被二次转换，也不会因为供应商配置了媒体适配而把它当成图片解析。
- **绝不因为上游返回 404 就盲目切换协议重试。** 404 只有在目标已被显式配置为 `native`（或本来未配置）时按原逻辑处理。
- **杜绝重复付费与盲目重试：**
  - 一旦请求被判定走 `chat_completions` 媒体适配，AMKR 对每个逻辑请求**最多向选定上游提交一次生成**。
  - 参数校验失败（`n` 超限、`mask`、固定比例冲突等）在发起任何上游请求之前返回 4xx，产生 **0 次**上游调用。
  - 上游已返回但结果解析失败、本地 URL 下载失败、`response_format=url` 无存储支持时，返回明确错误并**禁止** AMKR 自动换 Key、换协议或切换 unified/task/端点备选模型（不会重复扣费）。
  - 上游超时或连接中断时也不自动重试，因为上游可能仍在执行已计费的生成任务。

---

## 2. 配置模型、优先级与持久化

### 2.1 配置位置与继承优先级

`media_adapter` 可配置在两个层级（扩展现有结构，不新增第二套 endpoint 配置）：

1. **供应商默认**：`providers.<provider_id>.media_adapter`
2. **模型路由目标覆盖**：`models.<model_id>.targets[].media_adapter`（管理 API 为 `/api/routes` 的 `targets[]` 元素）

```text
路由目标 media_adapter（逐字段）
  > 供应商 media_adapter（逐字段）
  > 系统默认（native 透传）
```

关键语义：

- **未配置 / `null` / 空字符串**：表示该字段继承下一层配置。
- **显式 `"native"`**：显式原生透传，**覆盖并取消**继承到的 `chat_completions`。例如供应商默认图片编辑走 Chat 转换，某个目标只想用原生 `/v1/images/edits`，只需在该目标写 `"media_adapter": {"image_edit": "native"}`。
- **整块清空**：
  - 供应商：`PUT /api/providers/{id}` 传 `"media_adapter": null` -> 删除整块配置，恢复系统默认 `native`。
  - 目标：传 `"media_adapter": null` 或 `{}` -> 删除目标覆盖，恢复继承供应商。
- **目标未传 `media_adapter` 键**：管理 API / `configops` 在替换 `targets` 时会按目标身份自动保留原有目标 `media_adapter`，防止只改 `upstream_model` 的旧客户端把转换配置抹掉；`targets` 中的其他字段（如 `enabled`、`name`）同样随目标保留。
- 管理保存会执行严格校验（枚举、范围、未知字段、TTL/容量冲突），非法配置返回 `4xx`（字段枚举错误通常为 `422`）且**不落盘**、不改变 `config_revision`。
- `media_adapter` 存于标准 JSON 配置内，自动进入现有 `config_revision` 哈希、原子落盘、配置备份（导入前自动备份原配置）、导出/导入（`/api/config/export` 与 `/api/config/import`）与热更新。旧版配置无需任何迁移即可正常加载。

### 2.2 字段完整说明

| 字段 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `image_generation` | string | 继承 -> `native` | 图片生成协议：`native` 或 `chat_completions` |
| `image_edit` | string | 继承 -> `native` | 图片编辑协议：`native` 或 `chat_completions` |
| `video_generation` | string | 继承 -> `native` | 视频生成协议（`/v1/videos`、`/v1/videos/generations`）：`native` 或 `chat_completions` |
| `profile` | string | 继承 -> `openai` | 参数与响应预设：`openai`（通用 OpenAI Chat，别名 `generic`）或 `flow`（Flow2API，别名 `flow2api`） |
| `response_parser` | string | 继承 -> `auto` | 响应解析器：`auto`（按 profile 选 flow/generic）、`generic`、`flow` |
| `video_task_mode` | string | 继承 -> `default` | 视频任务模式：`default`（Chat 适配默认立即异步，`?wait=true` 同步等待）、`sync`（默认同步等待完成）、`async`（默认异步）。**对 `native` 协议无效**，原生视频完全保持上游原生任务行为。显式 `?wait=true` / `?wait=false` 查询参数优先决定本次 HTTP 请求是否同步等待 |
| `fixed_aspect_ratio` | string | 空 | 可选固定宽高比（如 `"1:1"`、`"16:9"`），用于声明非 Flow 内置固定后缀模型的固定比例；与请求 `size` 不一致时报 `400 size_conflict` |
| `max_n` | integer | Flow 预设 4；通用 1 | 单次允许生成的最大图片张数（范围 1..16）。`n` 超过该值返回 400，不静默生成 1 张、不拆成多次请求 |
| `max_images` | integer | 参考图上限：图片编辑 10，视频 3 | 单次请求最大参考图片张数（范围 1..32）。一旦显式设置则同时约束图片参考图与视频参考图数量 |
| `max_image_bytes` | integer | `20971520`（20 MiB） | 单张参考图解码后最大字节数（1024..64 MiB） |
| `max_total_bytes` | integer | `50331648`（48 MiB） | 单次请求全部参考图解码后总字节数上限（1024..256 MiB），必须 ≥ `max_image_bytes` |
| `allowed_media_origins` | string[] | `[]` | 该供应商/目标**独立**授权允许解析到私网或回环 IP 的媒体 origin 列表（精确 `scheme://host:port`，不允许带路径/query/用户凭据）。显式 `[]` 清除继承的列表；省略/null 继承 |
| `task_timeout_seconds` | number | `1800`（30 分钟） | 异步/等待视频任务的后台执行超时（5..7200 秒），独立于全局 `request_timeout`（避免 60s 默认值掐断长视频） |
| `result_ttl_seconds` | number | `3600`（1 小时） | 视频成品文件在完成后的保留时长（60s..7d）。过期后 `/content` 返回 `410`，任务状态仍可查询 |
| `task_ttl_seconds` | number | `86400`（24 小时） | 任务记录自创建起的保留时长（300s..30d），必须 ≥ `result_ttl_seconds` |

### 2.3 供应商级配置示例

```json
{
  "media_adapter": {
    "image_generation": "chat_completions",
    "image_edit": "chat_completions",
    "video_generation": "chat_completions",
    "profile": "flow",
    "response_parser": "auto",
    "video_task_mode": "default"
  }
}
```

### 2.4 模型目标覆盖示例

目标显式继承供应商的图片生成转换，但图片编辑禁用继承改回原生：

```json
{
  "provider": "example-provider",
  "key": "example-credential",
  "upstream_model": "nano-banana-3",
  "media_adapter": {
    "image_edit": "native"
  }
}
```

### 2.5 Flow2API 常见配置示例

假设 Flow2API 服务部署在本地示例地址 `http://127.0.0.1:8001`（请替换为你自己的地址），上游密钥占位为 `sk-upstream-placeholder`。

#### 示例 A：图片生成 + 图片编辑（同一供应商默认，别名 `flow-banana-3` -> 上游 `nano-banana-3`）

```json
{
  "providers": {
    "flow-upstream": {
      "base_url": "http://127.0.0.1:8001",
      "media_adapter": {
        "image_generation": "chat_completions",
        "image_edit": "chat_completions",
        "profile": "flow",
        "response_parser": "auto"
      },
      "keys": {
        "main": { "api_key": "sk-upstream-placeholder", "enabled": true }
      }
    }
  },
  "models": {
    "flow-banana-3": {
      "routing_mode": "round_robin",
      "targets": [
        { "provider": "flow-upstream", "key": "main", "upstream_model": "nano-banana-3" }
      ]
    }
  }
}
```

#### 示例 B：图片编辑（仅图片编辑转换，其他媒体入口保持原生）

供应商级：

```json
"media_adapter": {
  "image_edit": "chat_completions",
  "profile": "flow",
  "response_parser": "flow"
}
```

或只在单个目标覆盖：

```json
{
  "provider": "flow-upstream",
  "key": "main",
  "upstream_model": "nano-banana-3",
  "media_adapter": {
    "image_edit": "chat_completions"
  }
}
```

#### 示例 C：固定宽高比上游模型（如 `flow-banana-2.1-square` -> `gemini-3.1-flash-image-square`）

Flow2API 的 `gemini-3.1-flash-image-square` 是固定 1:1 的内部模型键（`-portrait` 固定 9:16，`-landscape` 固定 16:9）。AMKR 在 `flow` 预设下识别这些固定后缀：

- 请求 `size` 省略或映射后比例与固定比例一致：正常转换，不强行发送冲突比例。
- 请求 `size` 与固定比例冲突（例如固定 `1:1` 却传 `size: "1536x1024"`）：AMKR 本地直接返回 `400`（`code: size_conflict`），**不会**发起上游请求。

#### 示例 D：Flow2API 视频生成（`flow-omni-1.2-flash` -> `omni-1.2-flash`）

```json
{
  "providers": {
    "flow-upstream": {
      "base_url": "http://127.0.0.1:8001",
      "media_adapter": {
        "video_generation": "chat_completions",
        "video_task_mode": "default",
        "profile": "flow"
      },
      "keys": {
        "main": { "api_key": "sk-upstream-placeholder", "enabled": true }
      }
    }
  },
  "models": {
    "flow-omni-1.2-flash": {
      "targets": [
        { "provider": "flow-upstream", "key": "main", "upstream_model": "omni-1.2-flash" }
      ]
    }
  }
}
```

也可以同一供应商只给视频目标单独启用（图片仍原生）：

```json
{
  "providers": {
    "flow-upstream": {
      "base_url": "http://127.0.0.1:8001",
      "keys": { "main": { "api_key": "sk-upstream-placeholder" } }
    }
  },
  "models": {
    "flow-omni-1.2-flash": {
      "targets": [
        {
          "provider": "flow-upstream",
          "key": "main",
          "upstream_model": "omni-1.2-flash",
          "media_adapter": {
            "video_generation": "chat_completions",
            "profile": "flow"
          }
        }
      ]
    }
  }
}
```

### 2.6 原生供应商与转换供应商混合路由

一个对外模型 `hybrid-banana` 同时挂两个目标：

- 目标 A：原生支持 Images 的供应商 `openai-native`，显式 `image_generation: native`（或不配，默认就是 native）。
- 目标 B：只支持 Chat 的供应商 `chat-media-bridge`，配置 `image_generation: chat_completions`。

轮询命中目标 A 时，AMKR 按原生 `/v1/images/generations` 发送；命中目标 B 时，AMKR 对该次请求转换为 `/v1/chat/completions` 并解析回标准 Images JSON。**每个实际目标独立决定协议。**

```json
{
  "models": {
    "hybrid-banana": {
      "routing_mode": "round_robin",
      "targets": [
        {
          "provider": "openai-native",
          "key": "main",
          "name": "native-slot",
          "upstream_model": "gpt-image-1",
          "media_adapter": { "image_generation": "native" }
        },
        {
          "provider": "chat-media-bridge",
          "key": "main",
          "name": "chat-slot",
          "upstream_model": "nano-banana-3",
          "media_adapter": { "image_generation": "chat_completions", "profile": "flow" }
        }
      ]
    }
  }
}
```

也可通过 `模型名[key]`（如 `hybrid-banana[chat-slot]`）指定某个目标做对比验证。`unified-model`、任务名、模型 `endpoints` 分族计划、别名同样先解析到最终模型与 Key 目标，再按命中目标的 `media_adapter` 决定协议。

### 2.7 通过管理 API 修改与回读

所有修改都走现有 `config_revision` 乐观并发控制与热更新，保存后立即生效（无需重启）：

```bash
# 1. 读取当前 revision 与真实配置
curl -s http://127.0.0.1:8000/api/providers/flow-upstream \
  -H "Authorization: Bearer your-local-api-key"

# 2. 更新供应商默认媒体适配（字段级合并；其他字段如 max_concurrency、routes、base_url 不动）
curl -s -X PUT http://127.0.0.1:8000/api/providers/flow-upstream \
  -H "Authorization: Bearer your-local-api-key" \
  -H "Content-Type: application/json" \
  -d '{
    "config_revision": "<上一步返回的 config_revision>",
    "media_adapter": {
      "image_generation": "chat_completions",
      "image_edit": "chat_completions",
      "video_generation": "chat_completions",
      "profile": "flow",
      "response_parser": "auto"
    }
  }'

# 3. 更新模型路由目标覆盖（替换 targets 列表；未传 media_adapter 的已有目标会自动保留原覆盖）
curl -s -X PUT http://127.0.0.1:8000/api/routes/flow-banana-3 \
  -H "Authorization: Bearer your-local-api-key" \
  -H "Content-Type: application/json" \
  -d '{
    "config_revision": "<最新 config_revision>",
    "targets": [
      {
        "provider": "flow-upstream",
        "key": "main",
        "upstream_model": "nano-banana-3",
        "media_adapter": { "image_edit": "chat_completions", "image_generation": "chat_completions" }
      }
    ]
  }'

# 4. 恢复原生透传（清空供应商 media_adapter；所有目标回到继承 -> 默认 native）
curl -s -X PUT http://127.0.0.1:8000/api/providers/flow-upstream \
  -H "Authorization: Bearer your-local-api-key" \
  -H "Content-Type: application/json" \
  -d '{"config_revision": "<最新 config_revision>", "media_adapter": null}'
```

> `PUT /api/providers/{id}` 的 `media_adapter` 语义：
> - **省略键**：本次不修改；
> - **对象**：合并到现有 `media_adapter`，其中某字段为 `null` 或 `""` 表示删除该字段（恢复继承）；
> - **整体 `null`**：删除整个 `media_adapter`，恢复系统默认 `native`。

---

## 3. 客户端调用示例（Curl）

以下示例假定 AMKR 监听 `http://127.0.0.1:8000`，本地主 Key 占位为 `your-local-api-key`（也可换成有权限的 `amkr_ak_...` 访问密钥或 `amkr_ik_...` 工作空间推理 Key）。

### 3.1 JSON 文生图

```bash
curl -X POST http://127.0.0.1:8000/v1/images/generations \
  -H "Authorization: Bearer your-local-api-key" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "flow-banana-3",
    "prompt": "一只戴着橙色围巾的黑色小猫",
    "n": 1,
    "size": "1024x1024",
    "response_format": "url"
  }'
```

典型响应（标准 OpenAI Images JSON，而不是 Chat Completions 的 `choices`）：

```json
{
  "created": 1700000000,
  "data": [
    { "url": "https://cdn.example.com/generated-image.png" }
  ]
}
```

使用 `response_format: "b64_json"` 时：

```json
{
  "created": 1700000000,
  "data": [
    { "b64_json": "iVBORw0KGgo..." }
  ]
}
```

### 3.2 图片编辑（multipart/form-data 上传文件）

```bash
curl -X POST http://127.0.0.1:8000/v1/images/edits \
  -H "Authorization: Bearer your-local-api-key" \
  -F "image=@./input.png" \
  -F "image[]=@./reference.webp" \
  -F "prompt=将图片中的橙色圆形修改为橘猫头像" \
  -F "model=flow-banana-3" \
  -F "size=1024x1024" \
  -F "response_format=url"
```

说明：

- 字段顺序任意，`model` 可以出现在图片文件之前或之后。
- `image`、`image[]`、重复的同名 `image` 字段都会按**出现顺序**收集为参考图，不会丢失。
- AMKR 按文件真实魔数（PNG / JPEG / WebP / GIF）确认 MIME，不信任扩展名或表单声明的 `Content-Type`；伪造扩展名或 HTML/SVG 内容会被拒绝（400）。

### 3.3 图片编辑（JSON URL / data URI / 裸 Base64 / 多图）

四种形式都支持 `image` 为字符串或数组，数组顺序即参考图顺序：

```bash
curl -X POST http://127.0.0.1:8000/v1/images/edits \
  -H "Authorization: Bearer your-local-api-key" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "flow-banana-3",
    "prompt": "保持主体不变，把背景改为柔和的海滩日落",
    "image": [
      "https://images.example.com/reference.png",
      "data:image/png;base64,<BASE64字符串1>",
      "<纯BASE64字符串2（不带前缀）>"
    ],
    "response_format": "b64_json"
  }'
```

- JSON 远程 `http(s)` URL **不会**被原样转交给上游去盲目下载（防止用户诱导内网上游产生 SSRF）；AMKR 先通过内置安全下载器验证 URL、IP、重定向、大小和真实 MIME 并拉取字节，再转成 Base64 data URI 发给上游。
- 若 URL 是私网/回环地址且不在该目标授权的 `allowed_media_origins`（或 Flow2API 同源 `/tmp/` 缓存规则）内，AMKR 直接拒绝，不向上游发送生成请求。

### 3.4 视频：异步提交、查询状态、下载成品

当视频目标配置为 `chat_completions` 时，默认按 AMKR 本地异步任务执行（`video_task_mode: "default"`）：

#### 提交任务（立即返回任务对象）

```bash
curl -s -X POST http://127.0.0.1:8000/v1/videos \
  -H "Authorization: Bearer your-local-api-key" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: order-20261223-0001" \
  -d '{
    "model": "flow-omni-1.2-flash",
    "prompt": "一只黑色小猫坐在窗台上，尾巴轻轻摇晃",
    "seconds": 4,
    "size": "1280x720"
  }'
```

响应：

```json
{
  "id": "video_amkr_<24位十六进制随机串>",
  "object": "video",
  "model": "flow-omni-1.2-flash",
  "status": "queued",
  "progress": 0,
  "created_at": 1700000000,
  "seconds": "4",
  "size": "1280x720",
  "expires_at": 1700086400
}
```

`POST /v1/videos/generations` 用法与响应形状相同。任务 ID 使用专用前缀 `video_amkr_`，不会与上游原生视频任务 ID（如 OpenAI/Sora 的 `video_...`、`vid_...`）冲突。

#### 查询任务状态

```bash
curl -s http://127.0.0.1:8000/v1/videos/<任务ID> \
  -H "Authorization: Bearer your-local-api-key"
```

任务状态取值：

- `queued`：已进入本地有界队列，尚未开始调用上游（进程重启后仍未开始的 `queued` 任务会继续执行）。
- `in_progress`：已交给后台 worker 执行（上游是否已创建内部任务由上游决定；上游 Chat 非流式接口无逐步进度，因此 AMKR 不伪造 0~100 百分比进度，完成时返回 `100`）。
- `completed`：生成及成品保存完成，返回 `url: "/v1/videos/<id>/content"`、`completed_at`、`expires_at`（成品内容过期时间）。
- `failed`：失败，`error` 中包含 `{code, message}`。重启时若发现中断前已处于 `in_progress` 的任务，会直接标记为 `failed`（`code: "interrupted"`），说明上游结果未知且**绝不自动重新提交**产生二次费用。

#### 下载成品内容（`GET /v1/videos/{id}/content`）

```bash
curl -L http://127.0.0.1:8000/v1/videos/<任务ID>/content \
  -H "Authorization: Bearer your-local-api-key" \
  -o output.mp4
```

- 返回真实视频字节（`Content-Type: video/mp4` / `video/webm`，附 `X-Content-Type-Options: nosniff`），支持 HTTP `Range` 请求，**不会**返回包含任意脚本的上游 HTML 页面。
- 成品存放在 AMKR 私有目录（目录权限 `0700`、文件权限 `0600`），需携带原创建者凭据（或本地完整权限主 Key）读取。

#### 显式同步等待（`wait=true`）

客户端希望像同步接口一样一次拿到完成结果时，在查询参数加 `wait=true`：

```bash
curl -X POST "http://127.0.0.1:8000/v1/videos?wait=true" \
  -H "Authorization: Bearer your-local-api-key" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: sync-job-001" \
  -d '{"model": "flow-omni-1.2-flash", "prompt": "夕阳下的海浪", "seconds": 4, "size": "1280x720"}'
```

- `wait=true` 时 AMKR 后台仍用异步 worker 执行生成，HTTP 请求轮询等待到终态：成功返回 `status: "completed"` 与 `url`（指向 `/content`）；失败返回对应 HTTP 错误码和错误详情（附带 `error.task_id`）。
- `wait` 查询参数只在 AMKR 本地消费，**不会**拼到上游 `/v1/chat/completions` URL 上。
- 若客户端在等待过程中主动断开连接，**后台任务会继续执行完**（不会因为 HTTP 断开而重复重投，也不会丢失结果；配合 `Idempotency-Key` 或已知 `task_id` 可继续查询）。

#### 幂等（Idempotency-Key）

- 携带请求头 `Idempotency-Key` 时，AMKR 将其与**调用者身份**（本地主凭据、具体 Access Key ID、具体工作空间）和**请求摘要**（入口路径、模型、完整参数与参考图内容）绑定：
  - 相同调用者 + 相同 Key + 相同请求体（包括并发同时提交）：只创建 **1 个**任务、只产生 **1 次**上游生成，后续请求直接返回已有任务；
  - 相同调用者 + 相同 Key + 不同请求体：返回 `409 Conflict`（`code: idempotency_conflict`）；
  - 不同 Access Key / 工作空间之间即使使用相同 Key 字符串也互不影响。

---

## 4. 参数映射、支持范围与限制

### 4.1 映射依据（Flow2API 指定版本源码核实）

以下结论核对自上游仓库 `TheSmallHanCat/flow2api` 提交 `ebb4eb60bd33fb8704c684167d59fc14aefc5ce1`：

- **认证**：`POST /v1/chat/completions`（`src/api/routes.py` `create_chat_completion`）通过 `verify_api_key_flexible` 接受 `Authorization: Bearer <api_key>`。AMKR 使用目标 Key 自身的上游 `api_key` 发请求。
- **请求模型**：`src/core/models.py` 的 `ChatCompletionRequest` 字段含 `model`、`messages`、`stream`、`n`（`StrictInt`，限制 1..4）与 `generationConfig`（允许 extra 字段）。
- **参考图提取**：`routes.py` 的 `_extract_prompt_and_images_from_openai_messages` 识别多模态 `messages` 中 `type: "text"` 与 `type: "image_url"`（`image_url.url` 支持 `data:` Base64 或 `http(s)` URL）以及每条 user 消息末尾的参考图；AMKR 统一发送**文本块在前、参考图 `image_url` 块按原始顺序排列**的 content 数组，且全部转换为已验证真实 MIME 的 data URI。
- **尺寸/比例与放大档位区分**（`src/core/model_resolver.py`）：
  - `generationConfig.imageConfig.aspectRatio`（也兼容顶层 `size` 的 `WxH` 解析）决定宽高比；`aspectRatio` 显式存在时优先级最高。
  - `generationConfig.imageConfig.imageSize`（`image_size`）决定分辨率/放大档位（图片基础模型支持 `"2k"`, `"4k"`, `"8k"` 等放大后缀）。**AMKR 的 `size` 参数只映射为 `aspectRatio`，绝不写 `imageSize` 放大档位。**
  - 固定比例模型键（不在 `IMAGE_BASE_MODELS` 简名映射表中的 `gemini-...-square` / `-landscape` / `-portrait` 等内部模型键）不会被 `resolve_model_name` 改写成其他比例，`aspect_ratio` 由模型本身固定。
- **质量参数与付费放大的关系**：`model_resolver.py` 的 `OPENAI_QUALITY_MAP` 会把 `quality=medium` 映射为 `2k`、`quality=high`/`hd`/`ultra` 映射为 `4k` 放大档位！因此 AMKR **绝不把 `quality` 原样传给 Flow2API**，也不会把普通生成悄悄升级为额外消耗积分的高清放大。
- **视频参数**（`_resolve_canonical_video_model` 与 `generation_handler.py` 的 `MODEL_CONFIG`）：
  - 时长优先级：`generationConfig.videoConfig.durationSeconds` > `generationConfig.videoConfig.duration_seconds` > 其他 `durationSeconds` / `duration_seconds` / `duration` 位置。Omni 1.2 Flash 内部有效时长为 **3～15 秒**（不在此范围时上游源码会静默回落为 8 秒，所以 AMKR 提前拦截超出 3..15 的请求）；未传时长时上游默认 **8 秒**。
  - 横竖屏：`aspectRatio` 的 `"16:9"` -> `landscape`（横屏），`"9:16"` -> `portrait`（竖屏）。Flow2API 对非横竖屏比例会自动推断或回退，AMKR 为避免歧义对无法明确映射为横竖屏的视频比例（如 `1:1`）提前返回 400。
  - 分辨率：默认 `720p`；`imageSize = "360p"` 会解析到 `omni-1.2-flash-...-360p` 变体。非 Omni 1.2 Flash 视频模型不支持 `360p` 参数映射时 AMKR 返回 400，不会静默忽略。
  - 账号权益：`MODEL_CONFIG` 中 Omni 1.2 Flash 标记 `allow_tier_upgrade: False`，11～15 秒通常需要上游账号具备对应订阅权益（如 Google AI Plus / Pro / Ultra）。AMKR 只按模型支持范围校验时长，**不假设所有账号都有全部规格权限**；账号权益不足由上游返回明确错误。
  - 参考图数量：Omni 1.2 Flash 配置 `max_images: 3`（文生视频 0 张、单图/多参考图最多 3 张）。
- **上游输出格式**（`src/services/generation_handler.py`）：
  - 图片成功：`![Generated Image](https://...)` 或缓存失败回退时 `![Generated Image](data:image/jpeg;base64,...)`；多张时 `content` 以 `\n\n` 拼接多个 Markdown 图片，且非流式 `_create_completion_response` 在 `extra_urls` 非空时附带顶层 `urls` 数组；`n > 1` 时 `routes.py` 的 `_expand_image_choices` 将多个 Markdown 图拆成多个 `choices`。
  - 视频成功：非流式输出 Markdown HTML 代码块 `` ```html\n<video src='...' controls></video>\n``` ``（`data-media-id`、`style` 等属性可能存在），直接直连或部分路径输出裸 `<video src='...' controls ...>`；AMKR 解析器同时兼容双引号/单引号、`data-media-id`、代码块包裹、`<source>`、data URI 与结构化字段。
  - 本地缓存 URL：Flow2API 在 `src/main.py` 将 `tmp` 目录挂载为无 API Key 鉴权的 `/tmp` 静态目录，URL 形如 `{_get_base_url}/tmp/<filename>`，其中 `_get_base_url` 默认取请求 Host（或配置 `cache_base_url`）。这就是 AMKR 对 `flow` 预设允许「与当前目标 `base_url` 完全同源的 `/tmp/` 路径」通过私网/回环校验的原因（见 5.2）。

### 4.2 图片请求参数支持矩阵

| 参数 | 支持情况与限制 |
| --- | --- |
| `model` | 必填，AMKR 对外模型 ID/别名（或允许的任务/统一入口，经正常权限校验）。发给上游的 Chat `model` 始终是命中目标的 `upstream_model`，不会泄露 AMKR 对外别名 |
| `prompt` | 必填非空字符串，UTF-8 中文与原文完整保留；编辑接口也支持仅参考图 + 提示词 |
| `n` | 默认 1。通用 `openai` 预设默认只支持 `n=1`（`n>1` 返回 400，可用 `max_n` 显式调大但不超过上游真实能力）；`flow` 预设支持 1..4（透传 Chat 字段 `n`，`n=1` 时省略字段） |
| `size` | `WIDTHxHEIGHT`（1..16384）或 `auto`。仅映射宽高比：常见精确映射 `1024x1024 -> 1:1`、`1536x1024 -> 3:2`、`1024x1536 -> 2:3`、`1280x720 -> 16:9`、`720x1280 -> 9:16`；其他尺寸按最近宽高比（绝对差最小，Flow 支持 14 种比例）做**近似映射**。**不保证输出精确像素分辨率**（Flow 原生分辨率由上游模型档位决定），不写入 `imageSize` |
| 固定比例冲突 | 若目标模型固定宽高比为 F（`flow` 预设内置固定模型后缀，或显式 `fixed_aspect_ratio`），而 `size` 对应比例不为 F，返回 `400 size_conflict`，不发上游 |
| `quality` | 校验并支持 `auto`、`standard`、`low`（不触发放大，转换时不传给上游）。Flow 预设明确拒绝 `medium`/`high`/`hd`（这些会被 Flow2API 转成 2K/4K 放大），返回 400 说明原因 |
| `response_format` | `url`（默认）或 `b64_json`。`url` 时上游只回 Base64 会返回 `400 unsupported_response_format` 并提示改用 `b64_json`（绝不把 `data:` URI 伪装成远程 URL）；`b64_json` 时若上游返回 URL，AMKR 受控下载真实文件并返回不带前缀的纯 Base64；上游已是 Base64 时直接验证并返回，不重复下载 |
| `output_format` | 支持省略、`png`、`jpeg`（`jpg` 归一为 `jpeg`）。`b64_json` 下若指定格式与源格式不同，用标准库本地转码为 PNG/JPEG。`webp` 输出编码不在内置标准库中，提前返回 400 `unsupported_output_format`，不谎报 |
| `background` | 支持 `auto` / `opaque`（普通非透明生成即满足）；明确拒绝 `transparent`（上游可能回退 JPEG，Chat 通道无法保证 alpha 透明通道），返回 400 |
| `user` | 可选字符串，透传为 Chat Completions 顶层 `user` |
| `mask` | **不支持**。内置两个预设均不支持 OpenAI mask 局部重绘语义（不能把 mask 当普通参考图谎称支持）。无论 JSON、multipart 文件或字符串形式的非空 `mask` 都返回 400 `unsupported_parameter`，且在请求任何远程参考图之前拒绝 |
| `images`/`variations` 等 | `images/variations` 不在媒体适配范围内，始终按原生规则处理 |

### 4.3 视频请求参数支持矩阵

| 参数 | 支持情况与限制 |
| --- | --- |
| 请求格式 | 支持 JSON 与 `multipart/form-data`；支持文生视频（0 参考图）、单图生视频（1 张参考图）、多参考图生视频（默认最多 3 张） |
| `prompt` | 必填非空字符串，原样放入 user 消息 |
| `seconds` / `duration` | 两者等价；同时给出且不相等报 400 `conflicting_parameters`。映射到 `generationConfig.videoConfig.durationSeconds`。Flow Omni 1.2 Flash 支持 3..15 整数秒（`omni-1.2-flash-extend` 3..10）；Flow 1.1 Omni 支持 4/6/8/10；Veo 3.1 预设支持 4/6/8；通用预设允许 1..60 秒。范围外提前 400 |
| `size` / `aspect_ratio` | 映射横屏 `16:9` 或竖屏 `9:16`（如 `size: "1280x720"` -> `16:9`，`"720x1280"` -> `9:16`，`aspect_ratio: "landscape"` / `"portrait"` 也可识别）。两者同时给出方向冲突报 400；`1:1` 等视频不支持比例报 400 |
| `resolution` | Flow 预设支持 `720p`（默认，省略 `imageSize`）与 `360p`（映射 `generationConfig.imageConfig.imageSize = "360p"`，仅 Omni 1.2 Flash 系列）。拒绝 `1080p` / `4k`（避免触发高清放大积分或被上游静默忽略） |
| `input_reference` / `image` / `reference_images`（及 `image[]`、`reference_images[]` 等） | JSON 字符串、数组、`{url}` / `{b64_json}` 对象，或 multipart 文件字段，均按原始顺序合并为 `image_url` 多模态块。超过数量上限（默认 3）返回 400 |
| `negative_prompt` / `enable_audio` | Flow2API Chat 入口不解析这两个参数，为避免静默忽略导致结果不符，显式传入非空 `negative_prompt` 或任意 `enable_audio` 直接返回 400 |
| 其他非标准参数 | 不会偷偷拼到 prompt 里改变语义；影响结果的关键参数不支持时明确报错 |

---

## 5. 安全、媒体存储与异步任务生命周期

### 5.1 密钥、权限与隔离

- **上游鉴权**：发往上游 Chat Completions 的请求使用目标凭据的 `api_key`（`Authorization: Bearer <上游 key>`）；发往媒体 URL 的下载请求**绝不携带** `Authorization`、`Cookie`、`Proxy-Authorization`、`X-Api-Key` 或下游 Access Key。
- **下游凭据不泄露**：转换后的请求使用全新头部集合（只有 `Authorization`、`Content-Type: application/json`、`Accept`、`Accept-Encoding: identity`），不携带下游 `Cookie`、自定义认证头或内部追踪头；`Content-Type` 与 `Content-Length` 按 JSON 字节重新生成。`X-AMKR-Workspace` 等内部头由现有上游头过滤/新请求构造逻辑隔离。
- **查询与下载重新鉴权**：`GET /v1/videos/{id}` 与 `GET /v1/videos/{id}/content` 每次都使用当前热更新后的运行时配置重新鉴权：
  - 访问密钥被停用 -> `403`；密钥被删除或错误 -> `401`；模型已从该 Access Key 允许清单移除 -> `403`。
  - 工作空间推理 Key 被删除/轮换 -> 旧 Key 立即失效（`401`）；空间模型白名单收回 -> `403`。
  - 不同 Access Key 之间、不同工作空间之间、Access Key 与工作空间推理 Key 之间均不能读取对方任务（统一返回 `404`，不泄露任务是否存在）。本地完整权限主 Key 可管理所有任务。
- **不在数据库保存凭据或签名 URL**：异步任务 SQLite 表（`media_tasks`）只存任务元数据、`AccessKey` 的配置 ID（非密钥本身）、归一化后的提示词与参考图 data URI 载荷，以及成品文件名/大小/MIME/TTL。上游签名的图片/视频 URL **不写入数据库**（下载完成后即丢弃）。任务数据库与 spool 目录权限均为私有（目录 `0700`、文件 `0600`）。

### 5.2 受控媒体下载与 SSRF 防护

内置 `SafeFetcher`（`internal/mediaadapter/media_fetcher.go`）执行以下严格规则：

1. **协议**：仅允许 `http://` 与 `https://`（拒绝 `file:`、`gopher:`、`ftp:`、`javascript:` 等；拒绝带 userinfo 的 URL）。
2. **禁止环境代理绕过**：媒体下载 Transport 设置 `Proxy: nil`，不使用 `HTTP_PROXY`/`HTTPS_PROXY`，确保 DNS 解析与 IP 校验在本地真实执行。
3. **IP 与私网/元数据封锁**：
   - 默认拒绝回环（`127.0.0.0/8`、`::1`）、RFC1918 私网（`10/8`、`172.16/12`、`192.168/16`）、ULA（`fc00::/7`）、链路本地（`169.254.0.0/16`、`fe80::/10`）、CGNAT（`100.64.0.0/10`）、未指定地址、多播、广播、保留段（`0/8`、`192.0.0.0/24`、文档保留网段 `192.0.2.0/24` 等）以及 Teredo/6to4 隧道段。
   - 云元数据地址（如 `169.254.169.254`、阿里云 `100.100.100.200`）在常规与豁免规则下都**永远拒绝**。
   - IPv4-mapped IPv6（如 `::ffff:127.0.0.1`）会先折叠为 IPv4 再判断。
4. **防 DNS 重绑定（IP 固定）**：自定义 `DialContext` 在拨号时解析域名，逐个过滤出允许的 IP，然后**直接拨已验证的 IP 字面量地址**（而不是把域名再交给解析器拨一次）；TLS 的 `ServerName` 仍按原始域名。禁用 keep-alive 复用，防止「同一主机不同路径策略」间复用旧连接。
5. **重定向逐跳检查**：最多 3 次重定向（硬上限 5），每一跳重新验证 scheme、origin/路径许可、目标 DNS/IP；任何一跳跳向 metadata、内网或 `AllowedHosts` 白名单外地址都立即拒绝。
6. **大小、超时、并发限制**：
   - 输入参考图单张默认 ≤ `max_image_bytes`（20 MiB）、总数 ≤ `max_images`（编辑默认 10，视频默认 3）、总解码字节 ≤ `max_total_bytes`（48 MiB）；HTTP 原始请求体上限沿用 AMKR 现有 `maxMultipartBody`（默认 64 MiB），超过返回 `413`。
   - 下载响应校验 `Content-Length` 与实际流读取字节（读取 `MaxBytes + 1` 截断判断），超限立即终止。图片输出下载上限 64 MiB；视频成品下载上限 512 MiB 且不超过 spool 磁盘容量。
   - 单次下载独立超时（输入图默认 30s、输出图 60s、视频 180s），下载器全局并发闸门默认 16。
7. **真实 MIME 校验**：不信任扩展名和响应 `Content-Type`，按魔数确认 PNG/JPEG/WebP/GIF 或 MP4/MOV（`ftyp`）/WebM（EBML）。HTML、SVG（可含脚本）、伪造 MIME 一律拒绝。对外返回的 `b64_json` 与视频成品都不可能是可执行 HTML。
8. **私网缓存的显式授权规则**（绝不全局开放私网下载）：
   - 对 `profile: flow` 预设：仅当媒体 URL 的 origin 与**当前选中目标的 `key.BaseURL` origin 完全相同**，且 URL path 位于 `/tmp/` 前缀下时，允许该 URL 解析到私网/回环 IP（对应 Flow2API 自带无鉴权静态缓存目录）。重定向跳出 `/tmp/` 或跳到其他 origin 立即失效。
   - 管理员也可在该供应商或目标的 `media_adapter.allowed_media_origins` 中**显式列出**可信 origin（如 `"http://127.0.0.1:8001"` 或 `"http://10.0.0.8:8001"`），精确匹配 `scheme://host:port` 才豁免私网 IP 检查（不同 host 写法如 `localhost` vs `127.0.0.1` 不互相豁免）。该规则只绑定当前目标，不影响其他任何供应商。
9. **HTTPS 与内网代理说明**：上游生成请求仍走 AMKR 原有上游 HTTP 客户端（支持 `request_timeout` 和系统/环境上游代理）；而媒体下载器为防 SSRF 绕过故意直连解析出的公网 IP。如果部署环境必须经出口代理才能访问公网图片 CDN，请用 `response_format: "url"` 把公网 URL 直接交给客户端下载，或配置 `b64_json` 不可达时的网络直连路由。

### 5.3 有界队列、后台执行、重启与生命周期管理

- **有界队列**：数据库 `queued` 状态行数上限默认 128（由管理器配置），另设单调用方 `queued + in_progress` 上限默认 32。队列或配额满时返回 `429`（`code: task_queue_full`），绝不无限堆积内存。
- **受控并发**：默认 2 个后台 worker 并发处理任务，且执行时通过 `pool.AcquireKey` 获取上游 Key 并发名额（同时受供应商级与凭据级 `max_concurrency` 及额度冻结约束，满时按间隔等待直到任务超时，**绝不绕过并发或冻结规则**）。上游响应读完后即释放生成并发名额，随后的成品下载不占用生成名额。长时间视频生成使用独立后台 goroutine 池和独立任务超时客户端，不阻塞普通聊天请求。
- **独立后台上下文**：后台执行上下文派生自任务管理器根上下文并受 `task_timeout_seconds` 约束，不随提交 HTTP 请求结束而取消。
- **重启恢复与禁止重复扣费**：
  - 进程重启打开任务库时，所有重启前处于 `in_progress`（已交给 worker、可能已发往上游）的任务立即标记为 `failed`（`code: "interrupted"`, `stage: "interrupted"`），**绝不自动重发**。
  - 仍处于 `queued`（从未开始执行上游调用）的任务会被重新调度执行一次；执行前会按当前配置重新校验调用方 Access Key/工作空间是否仍存在、模型权限是否允许、选定的目标 Key 是否仍在且仍启用 `chat_completions`。若权限被收回或目标被禁用/协议已改回原生，直接失败（`permission_revoked` / `config_changed`），不会强行跨目标改道。
- **过期与容量清理**：
  - 成品写盘采用「写私有 `<id>.part`（0600）-> 原子 `rename`」方式，保证不出现半文件被当成品。
  - 后台每分钟清理一次过期成品文件（清空成品引用但保留任务记录，下载过期成品返回 `410 result_expired`）和到期任务记录（连同文件删除）；每次查询/下载也实时检查 TTL。
  - 成品目录有总容量上限（默认 2 GiB）：写入新成品前优先清理过期文件，空间仍不足时从最旧的已完成结果开始淘汰（绝不淘汰运行中的任务）。单次任务持久化载荷也设大小与总存储预算上限。
  - 每次启动都会清理上次异常退出遗留的所有 `.part` 临时文件与中断任务残留文件；适配请求解析本身不创建临时文件（直接从已有内存缓冲流式迭代 multipart part），因此不存在临时文件累积泄漏。

---

## 6. 统计、计量、日志与路由追踪

媒体转换复用 AMKR 原有的 `request_metrics`、计费/额度统计、Key 冷却、结构化日志与单请求追踪（Route Trace），**不新建独立统计系统**。

### 6.1 统计一致性

- **一个逻辑媒体生成请求只记一行** `request_metrics`；图片成功时 `request_billing.billing_details.images` 记录实际返回的图片张数（按图片而不是普通文本 token 归类），不会把 Flow2API 返回的 `model: "flow2api"` 当成 AMKR 模型名。
- **异步视频的提交、状态轮询、内容下载产生 0 条模型生成指标**：它们都在本地鉴权与读取任务库后直接返回，不调用上游。真实上游生成只由后台 worker 在调用上游 Chat 时记录**一次**指标（并关联 `task_id`）。重复轮询、重复下载、服务重启后再次下载都不会产生新的生成计费记录。
- 在 SQLite 与各字段中可以区分：

| 需要区分的维度 | 存储位置 |
| --- | --- |
| 原始下游接口（如 `images/edits`、`images/generations`、`videos`、`videos/generations`） | `request_metrics` 关联的 `request_shape.api_format`（保持原入站路径）；`request_media.downstream_path` |
| 原始请求模型 ID（调用方传入的 model/别名） | `request_metrics.requested_model_id` |
| 路由命中的 AMKR 目标模型 ID | `request_metrics.model_id` |
| 实际上游模型 ID（如 `nano-banana-3`） | `request_metrics.upstream_model_id` |
| 实际上游接口（如 `/v1/chat/completions`，不含 query） | `request_media.upstream_path` |
| 上游原始 HTTP 状态与最终下游 HTTP 状态 | `request_media.upstream_status` 与 `request_metrics.status_code`（`success` 按最终状态判定） |
| Provider / Key 槽位名 / 非敏感凭据名 | `request_metrics.provider_id`、`request_metrics.key_name` / `request_media.credential_name` |
| 是否发生媒体协议转换、适配器类型、参数预设 | `request_media.adapter`（`chat_completions`）与 `request_media.profile`（未适配请求不写 `request_media` 行） |
| 上游请求耗时与媒体下载耗时 | `request_metrics.duration_ms`（上游请求耗时）与 `request_media.media_download_ms`（本地媒体下载耗时，分开统计） |
| 实际最终状态与错误发生阶段 | `request_metrics.success` / `status_code` 与 `request_media.error_stage` |

`request_media` 是新增的 SQLite 旁挂表（`request_id` 一对一外键关联主表 `id`），带 `AFTER DELETE ON request_metrics` 清理触发器，与既有 `request_billing` / `request_shape` 一致；它**不改变**已发布的 `/metrics` 和 `GET /metrics/requests` JSON 对外形状，旧版 AMKR 二进制也能继续读写同一个指标库。

### 6.2 Key 健康与冷却边界

- **上游真实错误**（如 `401/403` 鉴权失败、`429` 限流、`5xx` 上游生成失败）按 AMKR 既有 `recordKeyHealthFromResponse` 规则更新冷却/欠费熔断状态。
- **本地原因失败绝不误判为 key 失效**：上游 HTTP 200 但无有效图片/视频结果（解析失败）、本地 URL 下载失败/被 SSRF 拦截、客户端请求参数不支持（`mask`/`n`/`size`）、`response_format=url` 无存储支持、客户端主动取消 —— 均**不调用 `MarkFailure`**（保持 key 健康中性，不触发冷却或清除欠费记录）。

### 6.3 请求追踪面板与错误码

启用 `route_trace` 且通过准入的请求，响应头 `X-AMKR-Request-ID` 对应追踪详情中：

- 上游发送事件的 `protocol` 记录为 `chat_completions`（而不是伪装成 `images/edits`）。
- 新增 `kind: "media"` 事件，只包含白名单标签与安全路径（`adapter`、`downstream_path`、`upstream_path`、`error_stage`、`duration_ms`、`upstream_status`），不含正文、Base64 或 query。
- 管理面板「状态监控 / 单请求选路解释」会显示媒体协议链路概览，例如：

```text
images/edits → chat_completions adapter → /v1/chat/completions → image response parser → Images API response
```

#### 错误分类与 HTTP 状态码参考

| 场景 | HTTP 状态 | `error.code` | `error_stage`（`request_media` / 日志） | 是否调用上游 |
| --- | --- | --- | --- | --- |
| 缺少 prompt、畸形 JSON/multipart、非法 size/参数冲突 | 400（或 413 超大体） | `invalid_prompt` / `invalid_parameter` / `invalid_json` / `invalid_size` / `conflicting_parameters` | `client_validation` | 否 |
| 不支持 `mask`、`n` 超限、透明背景、非标准 quality 放大、不支持的分辨率/时长/参考图数 | 400 | `unsupported_parameter` | `capability_check` | 否 |
| 固定宽高比模型与请求 `size` 冲突 | 400 | `size_conflict` | `capability_check` | 否 |
| 图片超过大小/数量上限、伪造或非法 MIME、参考图 URL 被 SSRF 策略拒绝 | 400 / 413 | `image_too_large` / `too_many_images` / `unsupported_image_type` / `ssrf_blocked` | `client_validation` / `media_download` | 否（不发起生成） |
| 参数保存配置非法枚举/冲突 | 400 / 422 | `配置校验失败: ...` 或 `media_adapter.*` 错误说明 | 配置层 | 保存即拒绝，不影响旧配置 |
| 供应商鉴权失败 | 401 / 403（同上游） | `upstream_auth_failed` | `upstream_auth` | 是（1 次） |
| 上游限流 | 429 | `upstream_rate_limited` | `upstream_rate_limit` | 是（1 次） |
| 上游生成失败 / 非 2xx 错误 | 上游状态码（3xx 异常映射 502） | `upstream_generation_failed` | `upstream_generation` | 是（1 次） |
| 上游连接中断 / 超时（结果不确定） | 502 | `upstream_transport_error` | `upstream` | 已尝试 1 次，不重试 |
| 上游 200 但无有效媒体 / 非法 JSON | 502 | `media_result_not_found` / `media_parse_failed` | `media_parse` | 是（1 次），不冷却 key |
| 上游只回 Base64 而客户端要 `url` | 400 | `unsupported_response_format` | `response_format` | 是（1 次），不冷却 key |
| 输出图片转 `b64_json` 时媒体下载失败 | 502 | `media_download_failed` / `media_download_timeout` | `media_download` | 生成已 1 次，不重发生成 |
| 客户端断开 / 主动取消 | 499（等待请求断开时直接结束本地等待） | `request_canceled` | `canceled` | 图片上游请求随之取消，资源释放 |
| 异步队列或单调用方配额满 | 429 | `task_queue_full` | `queue` | 否（未入队、未调用上游） |
| 幂等键冲突（同 Key 不同请求摘要） | 409 | `idempotency_conflict` | `client_validation` | 否 |
| 视频任务超时 | 任务内 `failed`（`code: task_timeout`）；`wait=true` 时 HTTP 504 | `task_timeout` | `task_timeout` | 后台已执行的任务标记失败，不自动重投 |
| 服务中断导致上游结果未知 | 任务内 `failed`（查询仍返回 200 + `status: failed`） | `interrupted` | `interrupted` | 重启不重投 |
| 越权查询/下载他人视频任务 | 404（与不存在一致） | `video_task_not_found` | `task` | 否 |
| 成品已过期 / 任务尚未完成 | 410 / 409 | `result_expired` / `task_not_completed` | `task` | 否 |

#### 日志脱敏保证

日志和返回给客户端的错误消息只写入经 `SanitizeMessage` 清洗的说明：

- URL 的 query 部分统一替换为 `?<redacted>`，`token=`、`signature=`、`api_key=`、`authorization=`、`cookie=` 等键值替换为 `<redacted>`；
- `Bearer <...>` 替换为 `Bearer <redacted>`；长 Base64 串替换为 `<redacted-base64>`；
- 日志只记录状态码、`model_id`、`requested_model_id`、`upstream_model`、`provider`、`key_name`、`credential_name`（非密钥）、`downstream_path`、`upstream_path`、`media_adapter`、`media_download_ms`、`error_stage`、`task_id`（无则不记）和耗时，**绝不记录** Base64 正文、上传文件内容、Cookie、Authorization 或完整上游响应正文。

### 6.4 故障排查清单

1. **`POST /v1/images/edits` 仍返回上游 404**：
   - 检查请求命中的实际模型与目标（可通过别名/任务的最终模型、轮询命中哪个供应商判断）。`image_edit` 必须在该命中的目标或供应商上配置为 `chat_completions`（注意显式 `native` 优先级高于供应商默认）。
   - 检查 `base_url` 与 `routes` 配置是否与 Chat 实际可用路径一致。AMKR 使用现有 `openai` 上游路由模式（默认 `v1/chat/completions`）拼在 `base_url` 后计算地址，与直接调用 AMKR `/v1/chat/completions` 成功时的上游路径计算规则完全相同；若 `base_url` 已带路径或自定义了 `openai` 路由，按同一规则生效，不要重复拼接 `/v1`。
2. **上游返回 401/403 `upstream_auth_failed`**：检查该供应商 Key 的上游 `api_key` 是否正确（Chat 鉴权要求 `Bearer`）。这是上游凭据问题，不是模型映射问题。
3. **`size` 报 400 或输出尺寸不是请求像素**：确认模型是否固定宽高比（见固定后缀冲突说明）；`size` 只决定横竖比例，不保证像素数，也不会触发 2K/4K 放大。
4. **`quality: "high"` 返回 400**：这是刻意防止 Flow2API 将 `high` 映射为 4K 放大扣费。需要高清放大档位时请显式使用上游对应高清模型 ID（并在了解积分消耗后配置）。
5. **`response_format=url` 报 `unsupported_response_format`**：上游该次只返回了 Base64。改用 `response_format=b64_json` 即可（AMKR 不会把 `data:` URI 伪装成远程链接，也不提供公开无鉴权文件目录）。
6. **`b64_json` 报 `media_download_failed`**：看 `error_stage` 与日志区分 SSRF 拦截（URL 是内网/metadata 或不在 `allowed_media_origins`）与网络/CDN 超时。若图片 URL 指向 Flow2API 自身的 `/tmp/` 缓存但与配置的 `key.BaseURL` 不同源（例如上游配置了不同的 `cache_base_url` 域名且为私网地址），请在该目标的 `allowed_media_origins` 中显式加入该缓存 origin。
7. **视频生成超时或中断**：查看 `GET /v1/videos/{id}` 的 `error.code`（`task_timeout` 或 `interrupted`）。为保护费用安全 AMKR 不会自动重发，请在确认上游未继续扣费或使用 `Idempotency-Key` 核对后再决定是否重新提交。

---

## 7. 管理面板配置说明

在现有供应商编辑与模型路由编辑抽屉中即可完整配置，无需改 JSON 文件：

1. **供应商级默认**：进入「供应商」-> 选中供应商 -> 「编辑」-> 展开底部的「媒体协议适配」（默认收起）。
   - 图片生成 / 图片编辑 / 视频生成下拉框：`默认原生透传` / `原生 Images`（或 `原生 Videos`）/ `Chat Completions`。
   - 参数与响应预设：`通用 OpenAI Chat` 或 `Flow2API`；响应解析 `auto / 通用 / Flow2API`；视频任务模式 `默认 / 同步 / 异步`。
   - 区块内实时显示当前生效协议与来源（系统默认 / 继承供应商 / 目标覆盖），并明确标注「上游原生接口」还是「通过适配器提供」。
   - 保存后自动重读最新配置与 `config_revision`，供应商详情页顶部会出现「媒体适配」徽章，下方「媒体协议适配」折叠区展示保存后的真实生效配置。
2. **模型目标覆盖**：进入「模型路由」-> 选择路由 -> 「编辑模型路由」：
   - 每个目标行下方有独立的「媒体协议覆盖」折叠区，下拉框首项会明确显示「继承供应商（当前：xxx）」；选择「原生 Images / 原生 Videos」可显式取消供应商继承的转换；改回首项继承后保存会发送显式 `null` 清除目标覆盖。
   - 已启用 Chat 适配的目标行显示「媒体适配」标记；路由列表与详情标题旁也显示「媒体适配」徽章与说明。
3. **能力探测边界**：
   - 面板与 API 的能力探测仍只检查模型列表与 `openai` / `anthropic` / `responses` 三个对话路由，**从不**为了适配而调用 `/v1/images/edits` 或发起真实图片/视频生成探测。
   - 页面加载、保存配置、刷新和定时巡检均为零费用配置操作。
   - 因此「上游原生不支持 `/v1/images/edits`（404）」不会导致已配置 Chat 转换的图片编辑能力被判定为不可用：界面与文档明确区分「上游原生接口」与「通过适配器提供」。

---

## 8. 兼容性、回滚与风险说明

### 8.1 兼容性

- 默认配置（未写 `media_adapter`）下行为与升级前逐字节一致；原生 OpenAI Images、原生 multipart 编辑、原生视频任务与查询下载、WB2API 类上游、Chat Completions、Responses、Anthropic Messages、Gemini 原生、Embeddings/Rerank/Audio、CPA Worker、Tasks/Workspace、自定义 `upstream_routes` 均不受影响。
- 配置结构向后兼容：旧二进制读取含 `media_adapter` 的新配置时，`config` 解析忽略未知字段（只要不使用其他新增特性），磁盘 JSON 原样保留；SQLite 侧新增的 `request_media` 旁挂表不影响旧二进制读写主表 `request_metrics`（只读聚合查询按既有列与既有旁挂表执行）。`media_tasks` 独立放在媒体任务目录下的 `tasks.sqlite3` 文件中，不与主指标库争抢锁。

### 8.2 回滚方式

按需要选择最小回滚粒度（均**不会**丢失其他配置字段）：

1. **临时停用某个目标的转换**：在该目标 `media_adapter` 对应接口字段设 `"native"`（或在 WebUI 目标覆盖中选择「原生 Images / 原生 Videos」）。
2. **停用某供应商的全部转换（恢复默认 native）**：
   - WebUI：供应商编辑中将三项改回默认并保存（或将整块清空）；或
   - 管理 API：`PUT /api/providers/{id}` 传 `{"config_revision": "...", "media_adapter": null}`；或
   - 目标级误配清理：`PUT /api/routes/{id}` 中对应目标传 `"media_adapter": null`。
   保存即时热生效，无需重启。
3. **使用备份恢复**：`/api/config/import` 导入前自动在同目录生成带时间戳的备份文件；也可直接还原配置文件并用系统重启或配置文件保存触发热加载（注意用最新 `config_revision`）。
4. **回滚程序二进制**：
   - 由于 `request_metrics` 主表结构未改、仅新增独立旁挂表 `request_media` 与独立任务库 `media-tasks/`，回滚到旧版 AMKR 二进制可以正常打开同一指标库继续运行。
   - 回滚二进制前建议先将配置了 `chat_completions` 的目标恢复为 `native`（或确认回滚后不再需要调用那些上游的媒体接口）；否则旧版二进制会重新把 `/v1/images/edits` 透传给仅支持 Chat 的上游而得到 404。
   - 未过期的本地视频成品目录（默认位于 `metrics_db_path` 同目录的 `media-tasks/`）可在确认不需要后手动删除；目录内文件均为私有权限。

### 8.3 已知限制与风险

- **单次提交不重试代价**：为避免媒体请求重复扣费，`chat_completions` 媒体适配刻意放弃了 AMKR 对普通 Chat 的「换 Key / 换备选模型自动重试」。如果第一个命中的 Key 遇到 429 或网络超时，适配请求会把该错误如实返回给调用方（并给明确 `error.code`），由调用方自行决定是否重发。
- **同步 `wait=true` 长连接**：虽然后台执行与客户端连接解耦，但客户端若在 `wait=true` 时经反向代理（如 Nginx 默认 60s `proxy_read_timeout`）等待数分钟，反向代理可能先超时。推荐客户端使用默认异步模式轮询 `GET /v1/videos/{id}`。
- **输出像素与透明背景**：Chat 桥模型输出分辨率和压缩格式由上游决定，`size` 只约束宽高比；透明背景 (`background: transparent`) 与 `mask` 局部重绘明确不支持。
- **成品与参考图存储占用**：异步视频成品与持久化请求载荷（含参考图 data URI）会占用磁盘，默认 TTL（成品 1 小时、任务记录 24 小时）和容量上限（2 GiB 成品、512 MiB 载荷）会自动清理与淘汰，请勿把 `result_ttl_seconds` 调得过大而不监控磁盘。
