# 云端契约（桌面端 ↔ huabu_studio）

喵剧桌面端的数据全部留在本机。云端只做两件事：用户登录，和模型接口（鉴权、计费、转发上游）。本文是 sidecar 与云端之间唯一的接口约定，客户端实现是 `server/internal/cloud/`，本机假云端是 `scripts/ratchet/fake-cloud.mjs`（实现与本文逐条对照，`scripts/ratchet/fake-cloud.test.mjs` 会解析本文里的示例做校验）。

本文里带 `<!-- example:<编号> -->` 标记的代码块是测试用的权威示例，改接口先改示例。

## 通则

- 所有接口挂在 `/api/v1/desktop/` 下。下文路径省略这个前缀，例如 `GET /me` 即 `GET /api/v1/desktop/me`。
- 云端地址由环境变量 `MIAOJU_CLOUD_ORIGIN` 给出（形如 `https://host`，不带路径）。仓库里不写死任何地址；没设置时客户端返回「未配置云端」错误，不发请求。
- 鉴权：`Authorization: Bearer <令牌>`。令牌的受众（audience）必须是 `desktop`，网页端或别的受众的令牌一律按 `TOKEN_INVALID` 拒绝。只有 `auth/login` 和 `auth/exchange` 不需要令牌。
- 请求和响应体是 JSON（UTF-8），上传是 `multipart/form-data`，流式对话是 `text/event-stream`。字段名用 camelCase；`/v1/chat/completions` 沿用 OpenAI 的 snake_case。
- 积分是整数。余额、价格、扣费都在云端结算，客户端只展示。
- 时间用 RFC 3339（UTC）。
- 客户端不自动重试。是否重试由调用方看错误体的 `retryable` 决定。

### 错误体

所有非 2xx 响应都是同一个形状，也兼容 OpenAI 客户端读取的 `error` 外壳。

| 字段 | 含义 |
|---|---|
| `error.code` | 错误码，见下表，大写下划线，客户端按它分支 |
| `error.message` | 给人看的说明，不含令牌 |
| `error.retryable` | 原样重试同一请求是否可能成功 |

| 错误码 | HTTP | retryable | 含义 |
|---|---|---|---|
| `TOKEN_INVALID` | 401 | false | 令牌缺失、伪造或受众不是 `desktop`。需要重新登录 |
| `TOKEN_EXPIRED` | 401 | false | 令牌已过期。需要重新登录 |
| `INSUFFICIENT_CREDITS` | 402 | false | 余额不足，没有扣费 |
| `MODEL_NOT_FOUND` | 404 | false | 模型不存在或未对桌面端开放 |
| `GENERATION_NOT_FOUND` | 404 | false | 任务不存在，或不属于当前用户 |
| `UPSTREAM_FAILED` | 502 | true | 上游模型服务出错。已扣的积分会退回 |
| `FILE_TOO_LARGE` | 413 | false | 上传文件超过大小上限 |
| `INVALID_REQUEST` | 400 | false | 参数缺失或格式错误 |
| `CODE_INVALID` | 400 | false | 授权码无效、已用过或 PKCE 校验失败 |
| `IDEMPOTENCY_CONFLICT` | 409 | false | 同一个幂等键带了不同的模型或参数 |

新增错误码只加不改。客户端遇到不认识的错误码，按 HTTP 状态码和 `retryable` 处理。

<!-- example:error.token_invalid -->
```json
{"error":{"code":"TOKEN_INVALID","message":"令牌无效","retryable":false}}
```

<!-- example:error.token_expired -->
```json
{"error":{"code":"TOKEN_EXPIRED","message":"令牌已过期，请重新登录","retryable":false}}
```

<!-- example:error.insufficient_credits -->
```json
{"error":{"code":"INSUFFICIENT_CREDITS","message":"积分不足","retryable":false}}
```

<!-- example:error.model_not_found -->
```json
{"error":{"code":"MODEL_NOT_FOUND","message":"模型不存在","retryable":false}}
```

<!-- example:error.upstream_failed -->
```json
{"error":{"code":"UPSTREAM_FAILED","message":"上游模型服务出错","retryable":true}}
```

<!-- example:error.file_too_large -->
```json
{"error":{"code":"FILE_TOO_LARGE","message":"文件超过 20 MiB 上限","retryable":false}}
```

## 1. 登录与换发令牌

桌面端用系统浏览器走授权码流程（PKCE），本机起一个只监听 `127.0.0.1` 的回调。

1. 桌面端生成 `state`（随机串）和 `codeVerifier`，算出 `code_challenge = base64url(sha256(codeVerifier))`。
2. 打开浏览器：`GET /auth/login?redirect_uri=<本机回调>&state=<state>&code_challenge=<challenge>&code_challenge_method=S256`。这是一个网页，用户在页面上登录；`redirect_uri` 只允许 `http://127.0.0.1:<端口>/…`、`http://localhost:<端口>/…`、`http://[::1]:<端口>/…`。
3. 登录成功后云端 302 回 `<redirect_uri>?code=<授权码>&state=<state>`。桌面端必须核对回跳里的 `state` 与自己生成的一致。
4. 桌面端调用 `POST /auth/exchange` 用授权码换令牌。

### `POST /auth/exchange`

不需要令牌。授权码一次有效。`state` 原样带回，供桌面端再核对一次。

请求字段：`code`、`state`、`redirectUri`（与第 2 步一致）、`codeVerifier`。

<!-- example:auth.exchange.request -->
```json
{
  "code": "example-code",
  "state": "st_0123456789abcdef",
  "redirectUri": "http://127.0.0.1:53124/callback",
  "codeVerifier": "verifier-0123456789abcdef0123456789abcdef0123456789"
}
```

<!-- example:auth.exchange.response -->
```json
{
  "token": "desk_0123456789abcdef0123456789abcdef",
  "tokenType": "Bearer",
  "audience": "desktop",
  "expiresAt": "2026-12-07T08:00:00Z",
  "state": "st_0123456789abcdef",
  "user": {
    "id": "u_1",
    "email": "user@example.test",
    "credits": 1000
  }
}
```

错误：`CODE_INVALID`（授权码无效、已用、PKCE 不匹配）、`INVALID_REQUEST`（缺字段）。

## 2. `GET /me`

返回当前用户。桌面端用它显示邮箱和积分余额。

<!-- example:me.response -->
```json
{
  "id": "u_1",
  "email": "user@example.test",
  "credits": 1000
}
```

错误：`TOKEN_INVALID`、`TOKEN_EXPIRED`。

## 3. `GET /models`

返回对桌面端开放的模型，已裁剪。**不返回**请求模板、上游路径、上游地址、计价公式、任何上游密钥；桌面端只需要渲染参数表单、展示价格说明、限制输入。

字段名沿用本地 `ModelConfig` 里已有的：`modelId`、`type`（`text`/`image`/`video`/`audio`）、`name`、`priceNote`、`uiSchema`（每个字段是 `{label, options[{value,label}], default}`）。输入限制 `inputLimits` 的语义同本地 `genControl.inputLimits`：按媒体类型给 `{min,max}`，缺失即不限，`max` 为 0 即禁止连接该类型。

<!-- example:models.response -->
```json
{
  "data": [
    {
      "modelId": "fake-image",
      "type": "image",
      "name": "假图像模型",
      "priceNote": "10 积分/张",
      "uiSchema": {
        "ratio": {
          "label": "比例",
          "options": [{"value": "1:1", "label": "1:1"}, {"value": "16:9", "label": "16:9"}],
          "default": "1:1"
        }
      },
      "inputLimits": {"image": {"min": 0, "max": 4}}
    }
  ]
}
```

错误：`TOKEN_INVALID`、`TOKEN_EXPIRED`。

## 4. `POST /models/estimate`

按模型和参数估算会扣多少积分。只估算，不扣费。

<!-- example:estimate.request -->
```json
{"modelId": "fake-image", "params": {"prompt": "一只猫", "ratio": "1:1"}}
```

<!-- example:estimate.response -->
```json
{"modelId": "fake-image", "credits": 10}
```

错误：`MODEL_NOT_FOUND`、`INVALID_REQUEST`、`TOKEN_INVALID`、`TOKEN_EXPIRED`。

## 5. 生成：`POST /generations` 与 `GET /generations/{id}`

### 提交

请求字段：`modelId`、`params`（对象，内容由模型的 `uiSchema` 和提示词等决定，云端透传给上游）、`idempotencyKey`（必填，调用方生成的唯一串，建议 UUID）。

提交即扣费（`creditsCharged`）。**同一用户同一 `idempotencyKey` 重复提交，返回同一个任务，不重复扣费**，响应头多一个 `Idempotent-Replayed: true`。同一个键带了不同的 `modelId` 或 `params`，返回 `IDEMPOTENCY_CONFLICT`。客户端遇到网络超时，用同一个键重试是安全的。

文本模型不走这个接口（走第 6 节）。

<!-- example:generations.submit.request -->
```json
{
  "modelId": "fake-image",
  "params": {"prompt": "一只猫", "ratio": "1:1"},
  "idempotencyKey": "idem-0001"
}
```

提交成功返回 HTTP 200 和任务对象。

### 任务对象

| 字段 | 含义 |
|---|---|
| `id` | 任务 ID，字符串 |
| `modelId` | 模型 ID |
| `status` | `processing`、`succeeded`、`failed`。`succeeded` 和 `failed` 是终态 |
| `outputs` | 产物数组，只在 `succeeded` 时非空 |
| `outputs[].kind` | `image`、`video`、`audio` |
| `outputs[].contentType` | 产物的 MIME 类型 |
| `outputs[].url` | 产物地址（上游产物地址，有时限，桌面端需尽快下载到本机） |
| `outputs[].dataBase64` | 内联字节（Base64），与 `url` 二选一。小产物用 |
| `creditsCharged` | 这个任务当前净扣的积分。`failed` 时已退回，为 0 |
| `error` | `failed` 时是错误对象 `{code,message,retryable}`，否则为 `null` |
| `pollAfterMs` | 建议下次轮询前等待的毫秒数，只在 `processing` 时有意义，否则为 0 |
| `createdAt`、`updatedAt` | 时间 |

### 轮询语义

- 提交后任务通常是 `processing`，云端也可以直接返回 `succeeded`。
- 客户端按 `pollAfterMs`（缺失或为 0 时用自己的默认值）间隔调用 `GET /generations/{id}`，直到终态。
- `GET` 本身不改变任务，重复调用安全。
- 任务一直 `processing` 时由调用方设上限并放弃等待；放弃不会取消云端任务，也不退款。
- `failed` 的任务不会再变。要重做就换一个新的 `idempotencyKey` 重新提交。
- 任务只对提交它的用户可见，别人的或不存在的 ID 返回 `GENERATION_NOT_FOUND`。

<!-- example:generations.submit.response -->
```json
{
  "id": "gen_1",
  "modelId": "fake-image",
  "status": "processing",
  "outputs": [],
  "creditsCharged": 10,
  "error": null,
  "pollAfterMs": 200,
  "createdAt": "2026-12-06T08:00:00Z",
  "updatedAt": "2026-12-06T08:00:00Z"
}
```

<!-- example:generations.get.response -->
```json
{
  "id": "gen_1",
  "modelId": "fake-image",
  "status": "succeeded",
  "outputs": [
    {"kind": "image", "contentType": "image/png", "url": "https://cdn.example.test/out/gen_1.png"}
  ],
  "creditsCharged": 10,
  "error": null,
  "pollAfterMs": 0,
  "createdAt": "2026-12-06T08:00:00Z",
  "updatedAt": "2026-12-06T08:00:03Z"
}
```

提交的错误：`INSUFFICIENT_CREDITS`、`MODEL_NOT_FOUND`、`UPSTREAM_FAILED`（上游在提交时就拒绝，不扣费）、`IDEMPOTENCY_CONFLICT`、`INVALID_REQUEST`、`TOKEN_INVALID`、`TOKEN_EXPIRED`。轮询的错误：`GENERATION_NOT_FOUND`、`TOKEN_INVALID`、`TOKEN_EXPIRED`。上游在处理中途出错时，任务以 `status: "failed"` 返回（HTTP 200），`error.code` 为 `UPSTREAM_FAILED`，积分退回。

## 6. `POST /v1/chat/completions`

OpenAI 兼容的对话接口，给文本模型用。OpenAI 兼容客户端把 `<MIAOJU_CLOUD_ORIGIN>/api/v1/desktop/v1` 当作 base URL、桌面端令牌当作 API key 即可，所以请求和响应用 OpenAI 的字段名。`model` 必须是 `/models` 里 `type` 为 `text` 的模型 ID。

- 请求 `stream` 为 `true` 时返回 `text/event-stream`：若干 `data: {chat.completion.chunk}`，倒数第二条是 `choices` 为空数组且带 `usage` 的块，最后是 `data: [DONE]`。流式总会带用量，不需要客户端传 `stream_options`。
- `stream` 缺省或为 `false` 时返回一个 `chat.completion` 对象，带 `usage`。
- 云端按用量结算积分，扣了多少在响应头 `X-Credits-Charged`。
- 错误体是上面统一的错误体。流开始前出错是普通非 2xx 响应；流开始后出错，云端直接断开连接，客户端按网络错误处理。

<!-- example:chat.request -->
```json
{
  "model": "fake-chat",
  "messages": [{"role": "user", "content": "你好"}],
  "stream": false
}
```

<!-- example:chat.response -->
```json
{
  "id": "chatcmpl-1",
  "object": "chat.completion",
  "created": 1780000000,
  "model": "fake-chat",
  "choices": [
    {"index": 0, "message": {"role": "assistant", "content": "你好，这是回复。"}, "finish_reason": "stop"}
  ],
  "usage": {"prompt_tokens": 3, "completion_tokens": 8, "total_tokens": 11}
}
```

流式示例（每个事件之间一个空行）：

<!-- example:chat.stream -->
```text
data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1780000000,"model":"fake-chat","choices":[{"index":0,"delta":{"role":"assistant","content":"你好"},"finish_reason":null}]}

data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1780000000,"model":"fake-chat","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1780000000,"model":"fake-chat","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":8,"total_tokens":11}}

data: [DONE]
```

错误：`INSUFFICIENT_CREDITS`、`MODEL_NOT_FOUND`、`UPSTREAM_FAILED`、`INVALID_REQUEST`、`TOKEN_INVALID`、`TOKEN_EXPIRED`。

## 7. `POST /uploads`

把本机文件临时放到云端，换一个可公网读取的地址，给只接受 URL 的上游模型当输入用。

- `multipart/form-data`，文件字段名 `file`。
- 大小上限 20 MiB，超过返回 `FILE_TOO_LARGE`（HTTP 413）。
- 返回的地址不需要令牌就能读，24 小时后失效（`expiresAt`）。地址是不可猜的随机串。
- 桌面端不要把地址当永久链接保存。

<!-- example:uploads.response -->
```json
{
  "url": "https://cdn.example.test/tmp/up_0123456789abcdef.png",
  "expiresAt": "2026-12-07T08:00:00Z",
  "size": 68,
  "contentType": "image/png"
}
```

错误：`FILE_TOO_LARGE`、`INVALID_REQUEST`（没有 `file` 字段）、`TOKEN_INVALID`、`TOKEN_EXPIRED`。

## 本机假云端

`node scripts/ratchet/fake-cloud.mjs` 按本文实现全部接口，只监听 `127.0.0.1`，用于不花钱、不连公网地验证。它的约定不属于契约，这里只列出便于使用的几条。

- 启动：打印 `fake cloud listening on http://127.0.0.1:<端口>` 和 `request log: <路径>`。把 `MIAOJU_CLOUD_ORIGIN` 设成打印的地址。
- 登录页自动放行：`GET /auth/login` 直接 302 回 `redirect_uri`；`/auth/exchange` 认任何非空授权码，只在授权码来自登录页且带了 `code_challenge` 时校验 PKCE。
- 模型：`fake-image`（10 积分）、`fake-video`（100）、`fake-audio`（20）、`fake-chat`（对话，每次 1）。余额从 1000 起，按固定价扣。
- 产物是脚本内生成的极小字节，由假云端自己托管：`/fixtures/sample.png`、`/fixtures/sample.mp4`（占位容器，不保证可播放）、`/fixtures/sample.wav`。生成参数里 `inline: true` 时图片以 `dataBase64` 内联返回。
- 故障注入（任何请求都可加查询参数 `?fault=<名字>`）：`insufficient_credits`（生成与对话返回 402）、`upstream_error`（提交返回 502；轮询时任务变 `failed` 并退款）、`token_expired`（任何带令牌的接口返回 `TOKEN_EXPIRED`）、`stuck`（仅提交生成时：任务永远 `processing`）。
- 轮询：提交后的第一次 `GET` 返回 `processing`，之后返回 `succeeded`（`--polls <N>` 改成前 N 次）。
- 请求日志只记时间、方法、路径、状态码、耗时和故障名，不记令牌、请求头、请求体和查询串。
