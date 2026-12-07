# 云端契约（桌面端 ↔ huabu_studio）

喵剧桌面端的数据全部留在本机。云端只做两件事：用户登录，和模型接口（鉴权、计费、转发上游）。本文是 sidecar 与云端之间唯一的接口约定，客户端实现是 `server/internal/cloud/`，本机假云端是 `scripts/ratchet/fake-cloud.mjs`（实现与本文逐条对照，`scripts/ratchet/fake-cloud.test.mjs` 会解析本文里的示例做校验）。

本文里带 `<!-- example:<编号> -->` 标记的代码块是测试用的权威示例，改接口先改示例。

字段命名尽量跟云端现有接口走：云端已有对应物的就用云端的名字（`balanceCredits`、`inputs`、`Idempotency-Key`、`accessToken`、`expiresAt` 等）。

## 通则

- 所有接口挂在 `/api/v1/desktop/` 下。下文路径省略这个前缀，例如 `GET /me` 即 `GET /api/v1/desktop/me`。
- 云端地址由环境变量 `MIAOJU_CLOUD_ORIGIN` 给出（形如 `https://host`，只有协议、主机、可选端口，不带路径、查询串、片段、用户名密码）。仓库里不写死任何地址；没设置时客户端返回「未配置云端」错误，不发请求。
- 鉴权：`Authorization: Bearer <令牌>`。令牌的受众（audience）必须是 `desktop`，别的受众的令牌一律拒绝。只有 `auth/login` 和 `auth/exchange` 不需要令牌。令牌只出现在 `Authorization` 头里，绝不出现在任何 URL 里。
- 请求和响应体是 JSON（UTF-8），上传是 `multipart/form-data`，流式对话是 `text/event-stream`。字段名用 camelCase；`/v1/chat/completions` 沿用 OpenAI 的 snake_case。
- **所有 ID（用户、任务）都是不透明字符串。** 云端可以把内部整数 ID 转成十进制字符串返回，客户端不得解析、比较大小或做算术，只原样保存和回传。
- 积分是整数。余额、价格、扣费都在云端结算，客户端只展示。
- 时间用 RFC 3339（UTC）。
- 应用层不做重试，是否重试由调用方看错误体的 `retryable` 决定。连接层要分开说：Go 的 `net/http` 在复用的空闲连接被对端关闭时，会自动重发幂等请求，也就是 GET，以及带 `Idempotency-Key` 请求头的 POST（同样的键、同样的请求体）。所以云端必须按幂等键去重，不能假设一次调用只会到达一次。不带幂等键的 POST（估价、对话、上传、换令牌）在云端已经收到请求之后不会被连接层重发。
- 客户端不跟随重定向。契约里除了登录页的 302 之外没有任何重定向，收到 3xx 按错误处理。

### 错误体

所有**错误响应**（非 2xx，登录页给浏览器的 302 不算）都是同一个形状。

```text
{"error": {"code": "...", "message": "...", "retryable": false}}
```

| 字段 | 含义 |
|---|---|
| `error.code` | 错误码，见下表，只含大写字母、数字、下划线，不超过 64 个字符，客户端按它分支。缺失、为空、不是字符串或形状不符时，客户端当 `UNKNOWN_ERROR`（不原样进入错误文本），HTTP 状态码和 `retryable` 照云端给的 |
| `error.message` | 给人看的说明，不含令牌 |
| `error.retryable` | 原样重试同一请求是否可能成功 |
| `error.requestId` | 可选。排障用，与响应头 `X-Request-ID` 同值 |
| `error.details` | 可选。附加信息，结构不固定 |

客户端忽略不认识的字段。客户端不把 `message` 写进日志或错误文本（云端可能回显请求里的内容），要给用户看时由调用方显式读取。

| 错误码 | HTTP | retryable | 含义 |
|---|---|---|---|
| `TOKEN_INVALID` | 401 | false | 令牌缺失或伪造。需要重新登录 |
| `TOKEN_EXPIRED` | 401 | false | 令牌已过期。需要重新登录 |
| `TOKEN_REVOKED` | 401 | false | 令牌已被撤销（例如改密码）。需要重新登录 |
| `AUDIENCE_DENIED` | 403 | false | 令牌受众不是 `desktop`，或账号类型不允许登录桌面端 |
| `INSUFFICIENT_BALANCE` | 400 | false | 可用余额不足，没有冻结 |
| `MODEL_NOT_FOUND` | 404 | false | 模型不存在或未对桌面端开放 |
| `GENERATION_NOT_FOUND` | 404 | false | 任务不存在，或不属于当前用户 |
| `NOT_FOUND` | 404 | false | 路径不存在（未知接口） |
| `INVALID_REQUEST` | 400 | false | 参数缺失或格式错误 |
| `CODE_INVALID` | 400 | false | 授权码未知、已用过、回调地址不符或 PKCE 校验失败 |
| `FILE_TOO_LARGE` | 413 | false | 上传文件超过大小上限 |
| `IDEMPOTENCY_KEY_REUSED` | 409 | false | 同一个幂等键带了不同的请求内容 |
| `IDEMPOTENCY_IN_PROGRESS` | 409 | true | 同一个幂等键的请求还在处理，稍后用同一个键重试 |
| `RATE_LIMITED` | 429 | true | 请求太频繁 |
| `UPSTREAM_FAILED` | 502 | true | 上游模型服务出错。已冻结的积分会退回 |
| `UPSTREAM_UNAVAILABLE` | 503 | true | 上游或云端暂时不可用 |

未知路径一律返回 404 `NOT_FOUND`，包括 `/api/v1/desktop/` 之外的路径。`/api/v1/desktop/` 之下的接口先鉴权：令牌缺失或无效时，未知路径和已知路径一样先得 401，令牌有效才得 404；前缀之外的路径不看令牌，直接 404。新增错误码只加不改。客户端遇到不认识的错误码，按 HTTP 状态码和 `retryable` 处理。响应是合法 JSON 且带 `error` 对象时就算契约错误体，`code` 有问题也不再按状态码推断（见上表）。响应不是契约错误体时（非 JSON，或没有 `error` 对象，例如网关错误页），客户端按 HTTP 状态码归类：401 当 `TOKEN_INVALID`，429 当 `RATE_LIMITED`，502 当 `UPSTREAM_FAILED`，503、504 当 `UPSTREAM_UNAVAILABLE`，其余 5xx 当 `UPSTREAM_FAILED`，413 当 `FILE_TOO_LARGE`，400 当 `INVALID_REQUEST`，别的（402、403、404 等）当 `UNKNOWN_ERROR`，不回显响应内容。

<!-- example:error.token_invalid -->
```json
{"error":{"code":"TOKEN_INVALID","message":"令牌无效","retryable":false}}
```

<!-- example:error.token_expired -->
```json
{"error":{"code":"TOKEN_EXPIRED","message":"令牌已过期，请重新登录","retryable":false}}
```

<!-- example:error.insufficient_balance -->
```json
{"error":{"code":"INSUFFICIENT_BALANCE","message":"可用余额不足","retryable":false}}
```

<!-- example:error.model_not_found -->
```json
{"error":{"code":"MODEL_NOT_FOUND","message":"模型不存在","retryable":false}}
```

<!-- example:error.upstream_failed -->
```json
{"error":{"code":"UPSTREAM_FAILED","message":"上游模型服务出错","retryable":true,"requestId":"req_0123456789"}}
```

<!-- example:error.file_too_large -->
```json
{"error":{"code":"FILE_TOO_LARGE","message":"文件超过 20 MiB 上限","retryable":false}}
```

<!-- example:error.idempotency_key_reused -->
```json
{"error":{"code":"IDEMPOTENCY_KEY_REUSED","message":"同一个幂等键带了不同的请求内容","retryable":false}}
```

<!-- example:error.idempotency_in_progress -->
```json
{"error":{"code":"IDEMPOTENCY_IN_PROGRESS","message":"同一个幂等键的请求还在处理","retryable":true}}
```

## 1. 登录与换发令牌

桌面端用系统浏览器走授权码流程（PKCE），本机起一个只监听 `127.0.0.1` 的回调。令牌不出现在任何 URL 里，URL 里只有一次性授权码。

1. 桌面端生成 `state`（随机串）和 `codeVerifier`，算出 `code_challenge = base64url(sha256(codeVerifier))`。
2. 打开浏览器：`GET /auth/login?redirect_uri=<本机回调>&state=<state>&code_challenge=<challenge>&code_challenge_method=S256`。这是一个网页，用户在页面上登录；`redirect_uri` 只允许 `http://127.0.0.1:<端口>/…`、`http://localhost:<端口>/…`、`http://[::1]:<端口>/…`（端口必须写出，包括 `:80`；不允许用户名密码、`https`、其他主机名）。
3. 登录成功后云端 302 回 `<redirect_uri>?code=<授权码>&state=<state>`。桌面端必须核对回跳里的 `state` 与自己生成的一致。
4. 桌面端调用 `POST /auth/exchange` 用授权码换令牌。

### `POST /auth/exchange`

不需要令牌。授权码只认登录页签发过的，并且**一次有效**：兑换一次后，不管成功与否都作废，再兑换、未知的码都返回 `CODE_INVALID`（所以 PKCE 校验失败后要重新走登录）。`state` 原样带回，供桌面端再核对一次。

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
  "accessToken": "desk_0123456789abcdef0123456789abcdef",
  "tokenType": "Bearer",
  "expiresAt": "2026-12-07T08:00:00Z",
  "state": "st_0123456789abcdef",
  "user": {
    "id": "1001",
    "email": "user@example.test",
    "balanceCredits": 1000
  }
}
```

错误：`CODE_INVALID`（授权码未知、已用、回调地址不符、PKCE 不匹配）、`INVALID_REQUEST`（缺字段）、`AUDIENCE_DENIED`（账号类型不允许登录桌面端）。

### 令牌续期

没有刷新接口。`exchange` 返回 `expiresAt`，客户端可以在到期前提示用户。收到任一 `TOKEN_INVALID`、`TOKEN_EXPIRED`、`TOKEN_REVOKED` 时，客户端转为未登录状态并要求重新登录。重新登录后，可以用任务 ID 继续轮询登录之前提交的任务（任务属于用户，不属于令牌）。

## 2. `GET /me`

返回当前用户。桌面端用它显示邮箱和积分余额。`balanceCredits` 是**可用余额**，已扣除在途任务冻结的积分。

<!-- example:me.response -->
```json
{
  "id": "1001",
  "email": "user@example.test",
  "balanceCredits": 1000
}
```

错误：`TOKEN_INVALID`、`TOKEN_EXPIRED`、`TOKEN_REVOKED`、`AUDIENCE_DENIED`。

## 3. `GET /models`

返回对桌面端开放的模型，已裁剪。**不返回**请求模板、上游路径、上游地址、计价公式、任何上游密钥；桌面端只需要渲染参数表单、展示价格说明、限制输入。

字段名沿用本地 `ModelConfig` 里已有的：`modelId`、`type`（`text`/`image`/`video`/`audio`）、`name`、`priceNote`、`uiSchema`（每个字段是 `{label, options[{value,label}], default}`，`value` 可以是字符串或数字）。输入限制 `inputLimits` 的语义同本地 `genControl.inputLimits`：按媒体类型给 `{min,max}`，缺失即不限，`max` 为 0 即禁止连接该类型。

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

错误：`TOKEN_INVALID`、`TOKEN_EXPIRED`、`TOKEN_REVOKED`、`AUDIENCE_DENIED`。

## 4. `POST /models/estimate`

按模型和入参估算要冻结多少积分。只估算，不冻结，不扣费。入参字段叫 `inputs`，缺省等价于 `{}`。

返回的是**提交时会冻结的额度**。对按量计费的模型它是上限，不是实价；终态按实际用量结算（见第 5 节）。

<!-- example:estimate.request -->
```json
{"modelId": "fake-image", "inputs": {"prompt": "一只猫", "ratio": "1:1"}}
```

<!-- example:estimate.response -->
```json
{"modelId": "fake-image", "credits": 10}
```

错误：`MODEL_NOT_FOUND`、`INVALID_REQUEST`、`TOKEN_INVALID`、`TOKEN_EXPIRED`、`TOKEN_REVOKED`、`AUDIENCE_DENIED`。

## 5. 生成：`POST /generations` 与 `GET /generations/{id}`

### 计费

提交时云端按预估额**冻结**积分（可用余额立即减少）。任务到终态时按实际用量**结算**，多退少补；失败全额退回。所以：

- `creditsCharged` 在 `processing` 期是冻结额，在终态是结算额。结算额可以与冻结额不同，也可能因为补差让余额变得更低甚至为负。
- `failed` 时 `creditsCharged` 为 0。
- 想知道当前余额，重新调 `GET /me`。

### 提交

请求头：`Idempotency-Key`（必填，调用方生成的唯一串，建议 UUID）。请求体字段：`modelId`、`inputs`（对象，内容由模型的 `uiSchema` 和提示词等决定，云端透传给上游；缺省等价于 `{}`）。幂等键不放请求体。

幂等规则：

- 键的作用域是用户，云端至少保留 24 小时。
- 同一用户同一键、同样内容重复提交，返回同一个任务，不重复冻结。「同样内容」按 `modelId` 和 `inputs` 的 JSON 值比较，与对象键的顺序无关。
- 同一个键带了不同的 `modelId` 或 `inputs`（包括换了模型），返回 409 `IDEMPOTENCY_KEY_REUSED`，不论新请求本身是否合法。
- 同一个键的上一次请求仍在处理，返回 409 `IDEMPOTENCY_IN_PROGRESS`（可重试），稍后用同一个键重试。
- 客户端遇到网络超时，用同一个键重试是安全的。
- `failed` 是终态，用同一个键重放只会得到同一个失败任务。要重做就换一个新键。
- 缺少 `Idempotency-Key` 返回 `INVALID_REQUEST`。

文本模型不走这个接口（走第 6 节）。

<!-- example:generations.submit.request -->
```json
{
  "modelId": "fake-image",
  "inputs": {"prompt": "一只猫", "ratio": "1:1"}
}
```

提交成功返回 HTTP 200 和任务对象。

### 任务对象

| 字段 | 含义 |
|---|---|
| `id` | 任务 ID，不透明字符串 |
| `modelId` | 模型 ID |
| `status` | `processing`、`succeeded`、`failed`。`succeeded` 和 `failed` 是终态 |
| `outputs` | 产物数组，只在 `succeeded` 时非空 |
| `outputs[].kind` | `image`、`video`、`audio` |
| `outputs[].contentType` | 产物的 MIME 类型 |
| `outputs[].url` | 可直接下载的地址，自返回起至少 1 小时有效，客户端应立即下载到本机。云端不为桌面端长期保存产物 |
| `outputs[].dataBase64` | 内联字节（Base64），与 `url` 二选一。小产物用 |
| `creditsCharged` | `processing` 期是冻结额，终态是结算额，`failed` 为 0 |
| `error` | `failed` 时是错误对象 `{code,message,retryable}`，否则为 `null` |
| `pollAfterMs` | 建议下次轮询前等待的毫秒数，只在 `processing` 时有意义，否则为 0 |
| `createdAt`、`updatedAt` | 时间 |

### 轮询语义

- 提交后任务通常是 `processing`，云端也可以直接返回 `succeeded`。
- 客户端按 `pollAfterMs`（缺失或为 0 时用自己的默认值）间隔调用 `GET /generations/{id}`，直到终态。
- `GET` 本身不改变任务，重复调用安全。
- 等待上限由客户端自己定。放弃等待不会取消云端任务，也不退款；契约里没有取消接口。
- `failed` 的任务不会再变。
- 任务只对提交它的用户可见，别人的或不存在的 ID 返回 `GENERATION_NOT_FOUND`。
- 令牌过期后重新登录，可以用任务 ID 继续轮询登录前提交的任务。

<!-- example:generations.submit.response -->
```json
{
  "id": "5001",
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
  "id": "5001",
  "modelId": "fake-image",
  "status": "succeeded",
  "outputs": [
    {"kind": "image", "contentType": "image/png", "url": "https://cdn.example.test/out/5001.png"}
  ],
  "creditsCharged": 10,
  "error": null,
  "pollAfterMs": 0,
  "createdAt": "2026-12-06T08:00:00Z",
  "updatedAt": "2026-12-06T08:00:03Z"
}
```

提交的错误：`INSUFFICIENT_BALANCE`、`MODEL_NOT_FOUND`、`UPSTREAM_FAILED`（上游在提交时就拒绝，不冻结）、`IDEMPOTENCY_KEY_REUSED`、`IDEMPOTENCY_IN_PROGRESS`、`RATE_LIMITED`、`INVALID_REQUEST`、`TOKEN_INVALID`、`TOKEN_EXPIRED`、`TOKEN_REVOKED`、`AUDIENCE_DENIED`。轮询的错误：`GENERATION_NOT_FOUND`、`TOKEN_INVALID`、`TOKEN_EXPIRED`、`TOKEN_REVOKED`、`AUDIENCE_DENIED`。上游在处理中途出错时，任务以 `status: "failed"` 返回（HTTP 200），`error.code` 为 `UPSTREAM_FAILED`，积分全额退回。

## 6. `POST /v1/chat/completions`

OpenAI 兼容的对话接口，给文本模型用。OpenAI 兼容客户端把 `<MIAOJU_CLOUD_ORIGIN>/api/v1/desktop/v1` 当作 base URL、桌面端令牌当作 API key 即可，所以请求和响应用 OpenAI 的字段名。`model` 必须是 `/models` 里 `type` 为 `text` 的模型 ID；模型不存在，或不是 `text` 类型，都返回 404 `MODEL_NOT_FOUND`。

- 请求 `stream` 为 `true` 时返回 `text/event-stream`：若干 `data: {chat.completion.chunk}`，倒数第二条是 `choices` 为空数组且带 `usage` 的块，最后是 `data: [DONE]`。流式总会带用量，不需要客户端传 `stream_options`。
- `stream` 缺省或为 `false` 时返回一个 `chat.completion` 对象，带 `usage`。
- **计费**：云端在响应结束之后按用量结算，响应头里没有扣费信息。客户端想知道余额就重新调 `GET /me`。
- **流中途断开**：云端按已知用量（没有用量时按冻结额）结算。客户端按网络错误处理，**不自动重试**，因为对话没有幂等键，重试会再次计费。
- **错误体**：这个入口的错误一律是上面统一的错误体，云端不原样转发上游的错误体。流开始前出错是普通非 2xx 响应；流开始后出错，云端直接断开连接。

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

错误：`INSUFFICIENT_BALANCE`、`MODEL_NOT_FOUND`、`UPSTREAM_FAILED`、`UPSTREAM_UNAVAILABLE`、`RATE_LIMITED`、`INVALID_REQUEST`、`TOKEN_INVALID`、`TOKEN_EXPIRED`、`TOKEN_REVOKED`、`AUDIENCE_DENIED`。

## 7. `POST /uploads`

把本机文件临时放到云端，换一个可公网读取的地址，给只接受 URL 的上游模型当输入用。

- `multipart/form-data`，文件字段名 `file`。
- 大小上限 20 MiB，超过返回 `FILE_TOO_LARGE`（HTTP 413）。云端在回 413 之前要把请求体读完丢弃，免得客户端写到一半被断连、看不到错误码。
- 返回的地址不需要令牌就能读，24 小时后失效（`expiresAt`）。地址是不可猜的随机串，**地址本身就是凭据**：客户端和云端都不应把它写进日志。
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

错误：`FILE_TOO_LARGE`、`INVALID_REQUEST`（没有 `file` 字段）、`TOKEN_INVALID`、`TOKEN_EXPIRED`、`TOKEN_REVOKED`、`AUDIENCE_DENIED`。

## 本机假云端

`node scripts/ratchet/fake-cloud.mjs` 按本文实现全部接口，只监听 `127.0.0.1`，用于不花钱、不连公网地验证。它的约定不属于契约，这里只列出便于使用的几条。

### 启动参数

| 参数 | 含义 |
|---|---|
| `--port <N>` | 监听端口，默认 0（随机） |
| `--log <文件>` | 请求日志路径，默认在一个新建的临时目录里 |
| `--polls <N>` | 提交后前 N 次轮询返回 `processing`，默认 1 |
| `--credits <N>` | 初始余额，默认 1000 |
| `--max-upload-bytes <N>` | 上传上限，默认 20 MiB |
| `--token-ttl-ms <N>` | 令牌有效期（毫秒），默认 24 小时；设 0 则令牌一发出就过期，测试用 |
| `--fault <名字>` | 对之后所有受影响的请求都注入这个故障（见下） |

启动后打印 `fake cloud listening on http://127.0.0.1:<端口>` 和 `request log: <路径>`。把 `MIAOJU_CLOUD_ORIGIN` 设成打印的地址。

### 行为

- 登录页自动放行：`GET /auth/login` 校验回调地址后直接 302 回 `redirect_uri`，要求带 `state`、`code_challenge`、`code_challenge_method=S256`。授权码只认登录页签发过的，一次有效，PKCE 和回调地址都校验。
- 回调地址只放行 `http://127.0.0.1|localhost|[::1]:<端口>`，端口必须显式写出；带用户名密码、`https`、别的主机名（包括 `127.0.0.1.evil.com`）都返回 400。
- 令牌有 `expiresAt`，过期后返回 `TOKEN_EXPIRED`。
- 模型：`fake-image`（10 积分）、`fake-video`（100）、`fake-audio`（20）、`fake-chat`（对话，每次 1）。余额从 1000 起，按固定价冻结和结算（结算额等于冻结额）。
- 产物是脚本内生成的极小字节，由假云端自己托管：`/fixtures/sample.png`、`/fixtures/sample.mp4`、`/fixtures/sample.wav`。生成入参里 `inline: true` 时图片以 `dataBase64` 内联返回。
- 轮询：提交后的前 `--polls`（默认 1）次 `GET` 返回 `processing`，之后返回 `succeeded`。
- 对话：先检查余额，响应结束后才扣费，没有扣费响应头。

### 故障注入

两种方式，作用相同：给任何请求加查询参数 `?fault=<名字>`（只对这个请求生效，优先于启动参数），或者用启动参数 `--fault <名字>`（对之后所有受影响的请求生效，sidecar 经 `cloud.Client` 走不到查询参数时用这个）。

| 名字 | 效果 |
|---|---|
| `insufficient_balance` | 提交生成与对话返回 400 `INSUFFICIENT_BALANCE`，不冻结 |
| `upstream_error` | 提交生成与对话返回 502 `UPSTREAM_FAILED`；轮询时已有任务变 `failed` 并退款 |
| `token_expired` | 任何带令牌的接口返回 `TOKEN_EXPIRED` |
| `stuck` | 提交生成时：任务永远 `processing` |
| `idempotency_in_progress` | 提交生成返回 409 `IDEMPOTENCY_IN_PROGRESS` |
| `stream_abort` | 流式对话发完第一个数据块后直接断开连接，按流中途断开结算 |

### 已知局限

- 只有一个用户，所以「任务只对提交者可见」测不了。
- 视频产物是占位字节（只有 `ftyp` 和空 `mdat`），不能播放。
- 令牌的撤销（`TOKEN_REVOKED`）和受众拒绝（`AUDIENCE_DENIED`）只能靠客户端测试里的 stub 验证，假云端不产生它们。
- 请求日志只记时间、方法、路径、状态码、耗时和故障名，不记令牌、请求头、请求体和查询串；上传文件的下载路径是凭据，日志里记成 `/tmp/up_<redacted>`。
