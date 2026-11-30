# Mistral 渠道（Vibe $300 / Studio $30）

mistral.ai 是一个 OpenAI 兼容端点，和一个账号上两份互不相通的钱包。wb2api 把
它做成一等渠道（realm = `mistral`），一个账号记录 = 一把 API Key。

代码入口：

| 关注点 | 位置 |
| --- | --- |
| 上游契约（URL、Header、body 改写、错误码） | `internal/upstream/mistral` |
| 调度（scope 路由、park 规则） | `internal/pool/mistral.go` |
| 网关编排（分类、用量记账、目录） | `internal/gateway/openai/mistral.go` |
| 目录/额度刷新 | `internal/mistralsync` |
| 导入 | `internal/ops/import_mistral.go` |

## 1. 两个钱包

| scope | 面值 | 谁花 |
| --- | --- | --- |
| `vibe` | $300/月 | Mistral 自家产品（vibe-acp / IDE 客户端） |
| `studio` | $30/月 | 普通 API 调用 |

上游用**同一把 Key** 就能花两份预算，Key 本身不区分。所以 wb2api 用记录上的
`extra.mistral.scope` 标注这把 Key 属于哪一档，路由时按档位筛选：

- 账本上是 `vibe` 的 Key 只能花 $300；
- `studio` 的只能花 $30；
- 不标（空）= 池子自己决定顺序。

### 计费事实（2026-11-30 抓包实测）

**哪一份额度被扣，取决于请求体里的 metadata 块，而不是 UA、协议或凭据。**

用 mitmproxy 抓 `vibe-acp` 3.1.5（官方 Vibe 客户端）发出的请求：它打的也是
`POST /v1/chat/completions`，同一个 bearer，差别只在 body 多了这一块：

```json
"metadata":{"agent_entrypoint":"acp","agent_version":"3.1.5","client_name":"zed",
            "client_version":"0.1.0","os":"windows","arch":"amd64","version":"3.1.5",
            "terminal_emulator":"unknown","session_id":"<uuid>","call_type":"main_call",
            "call_source":"vibe_code","host_kind":"local","message_id":"<uuid>"}
```

把这份 body 用普通 HTTP 重放（python-requests 的 UA、没有 vibe-acp 进程、没有 OAuth），
每次前后各读一次 `GET /v1/billing/budget`：

| 请求 | HTTP | vibe Δ | api Δ | 扣谁 |
| --- | --- | --- | --- | --- |
| 原始 14 键 metadata | 200 | +4.9e-06% | 0 | Vibe |
| 仅 `{"call_type":"main_call"}` | 200 | +4.9e-06% | 0 | Vibe |
| 仅 `{"call_source":"vibe_code"}` | 200 | +4.9e-06% | 0 | Vibe |
| 仅 `{"agent_entrypoint":"acp"}` | 402 | 0 | 0 | — |
| 空 metadata `{}` | 402 | 0 | 0 | — |
| 完全没有 metadata | 402 | 0 | 0 | — |

`call_type` / `call_source` / `agent_entrypoint` 三个键任取一个有值就够，值本身不校验
（`call_type=Main_Call`、`vibe`、`bogus` 全部照扣 Vibe）。`session_id`、`message_id`、
`x-affinity` 头、`stream`、`tools` 都不影响判定。

**不带这块 body 时**，调用记到 $30 的 api_budget；api 打满后回
`HTTP 402 {"type":"billing_api_budget_exhausted","code":"2303"}`，而 vibe_budget 还是满的。
这就是"同一把 Key 有两份钱、只花得动一份"的原因，不是某份额度失效。

代码落点：

| 位置 | 行为 |
| --- | --- |
| `internal/upstream/mistral/metadata.go` | `CallMetadata` 生成 vibe-acp 同款 14 键块；`StampMetadata` 写进出站 body（保留调用方已有键，空 `call_type` 补回）；`HasRoutingMetadata` 供诊断与测试 |
| `internal/gateway/openai/chat_loop.go`（mistral 分支） | `PrepareBody` 之前调 `StampMetadata(payload, q.sessionKey, q.turnID)`，网关每次 chat 都从 Vibe 额度扣 |
| `internal/api/mistral_budget.go` / `ops.go` | `vibe_billable: true`、`billing_route: "metadata"`，并把 `vibe_official` / `api_official` 两份官方数字一起回给面板 |
| 面板 | 抽屉标"双额度可用"，列表两条进度条都是活的 |

端到端实测（网关端口 18910、真实 Key、api_budget 已 100%）：

```
POST /v1/chat/completions -> HTTP 200
vibe Δ +4.25e-05%   api Δ 0
```

同一把 Key 不带 metadata 直连上游是 402。**结论：网关现在花的是 Vibe 额度。**

## 2. 账号记录形状

```json
{
  "uid": "ms-1a2b3c4d5e6f7a8b",
  "realm": "mistral",
  "platform": "mistral",
  "accessToken": "mstrl_...",
  "refreshToken": "",
  "expiresAt": 0,
  "source": "mistral-import",
  "mistral": {
    "apiKey": "mstrl_...",
    "scope": "vibe",
    "faceUsd": 300,
    "account": "ops@example.com",
    "memo": "",
    "usedUsd": 0,
    "requests": 0,
    "models": ["mistral-large-4", "..."],
    "modelsDiscoveredAt": 0
  }
}
```

要点：

- **API Key 是不透明字符串，不是 JWT**：没有 exp，没有 refresh grant。
  `expiresAt` 恒为 0，`internal/refresh` 对它直接返回 `false`（`due`）和
  `ErrNeedsLogin`（`refreshObserved`）。Key 被拒的唯一修法是重新导入。
- **uid 由 Key 的 sha256 前 8 字节派生**（`ms-` + 16 hex），因此重复导入落在
  同一条记录上，且日志里不会出现 Key 本体。
- 私钥字段放在 `extra.mistral` 里（也兼容平铺写法），Key 本体同时在
  `accessToken` 上，这样池子的就绪检查不用特判。

## 3. 路由

```
客户端 → X-Mistral-Scope / ?scope= / key 绑定的 mistral_scope
       → pool.EligibleScopes（按持有情况 + 时间点排序）
       → pool.MistralExclusions（把不可用档位的账号塞进排除集，选中的第一档先抽干）
       → 既有 picker（权重、冷却、亲和、容量照旧）
```

- 请求级 header `X-Mistral-Scope: vibe|studio` 优先，其次 key 绑定。
- 没有显式绑定时按上面的时间点顺序自动挑。
- 想在面板上钉住某个 key 的档位：`POST /api/v2/accounts/batch`
  `{"action":"set_mistral_scope","uids":["ms-..."],"params":{"scope":"vibe"}}`。

## 4. 就绪与 park

`pool.MistralKeyUsable` 三条：

1. 记录上得有 Key；
2. `extra.mistral.rejectedReason` 为空（401/402/403 会写进去）；
3. 本地估算没花超面值（`faceUsd - usedUsd > 0`）。

任一不满足 → 该账号 `Ready()` 为 false，调度直接跳过，不再往上游撞。

## 5. 错误分类

`mistral.Classify` 的输出映射到池子既有的机制：

| 类 | 触发 | 动作 |
| --- | --- | --- |
| `ClassKeyDead` | 401 / 403（无额度语义） | 写 `rejectedReason`，账号 park |
| `ClassQuota` | 402、`insufficient_quota`、`credit`/`balance` 字样 | 同上 + 余额冷却 |
| `ClassRateLimited` | 429 | 只冷该模型，账号保留 |
| `ClassBlocked` | 内容审核 | 直接交给客户端，这个渠道不改写 prompt，重试同一段没意义 |
| `ClassFatal` | 其它 | 原样上报 |

## 6. 模型

`model.go` 里是一张静态表（上下文窗口、max output、模态、思考档位、每百万
token 单价）。上游没公布的字段用**前缀补全**（`CompleteModel`），不会写成 0：

- `mistral-large*` → 1M / 262k
- `mistral-medium*` → 262k / 262k
- `mistral-small*`、`ministral*` → 262k / 256k
- `codestral*` → 262k / 8k
- `devstral*` → 268k / 268k
- `zai-glm*`、`deepseek-*` → 1M / 131k

别名（客户端可能用的短名）也在这里：`deepseek-v4.1-flash` 等，由
`Canonical` 解析；未知 id 一律在网关侧 400 拒绝，不让上游用它自己的默认模型
默默地顶上。

思考档位：`deepseek-*` 用 `thinking:{type:disabled|enabled}` +
`reasoning_effort`；`zai-glm*`、`mistral-{large,medium,small}`、`magistral*`
只认 `reasoning_effort`，越档会被 clamp（`ClampEffort`）；其余族一律删掉两个
字段（发了就 400）。

## 7. 用量与成本

上游对 API Key 只有一个精确预算信号：**HTTP 402**。其余全靠本地记账：

- `noteMistralUsage` 在每次成功调用后把 `prompt/completion/cached` 累加进
  `extra.mistral.usedUsd`（按 `PriceFor` 的每百万 token 单价；
  `store.pricing` 里配了就以配置为准）。
- 缓存命中的 prompt token 按 `CachedDiscount = 0.1` 计，否则一段重缓存的会话会
  被高估一个数量级。
- 没有单价的模型只记 token，不编造成本，并置 `unpriced = true`。

面板 `credits` 动作会顺带打一次 `GET /v1/billing/subscription`：多数部署只回
套餐名，不回余额；回了就显示官方数字，没回就显示本地估算并注明。

## 8. 面板与 API

| 动作 | 端点 |
| --- | --- |
| 导入 Key | `POST /api/v2/accounts/import`（`{"realm":"mistral","accessToken":"mstrl_..."}`）或 `/api/v2/accounts/push` |
| 刷新目录 | `POST /api/v2/accounts/batch {"action":"discover_models"}` / 单账号 `.../discover-models` |
| 查额度 | 单账号 `.../credits`（plan + 本地估算） |
| 改档位 | `{"action":"set_mistral_scope","params":{"scope":"vibe"}}` |
| 模型列表 | `GET /v1/models?realm=mistral` |
| 面板目录 | `GET /api/v2/settings/models?realm=mistral` |

导入接受的四种形状：

```json
{"realm":"mistral","accessToken":"mstrl_...","scope":"vibe","account":"a@b"}
{"realm":"mistral","mistral":{"apiKey":"mstrl_...","account":"a@b","faceUsd":300}}
{"uid":"ms-...","realm":"mistral","mistral":{...}}
{"apiKey":"mstrl_..."}
```


## 9. 图片上限（每请求 8 张）

上游在这个 Key 上拒绝第 9 张图，实测（2026-11-29，真实 Key）：

```
HTTP 400 code 3051
{"object":"error","message":"Total number of images exceeds the maximum allowed of 8.",
 "type":"invalid_request_invalid_args","raw_status_code":400}
```

边界实测结果：

| 请求形状 | 结果 |
| --- | --- |
| 单条消息 8 张（https 或 data: URL 同算） | 200 |
| 单条消息 9 张 | **400 3051** |
| 8 张 + 第 9 张放在另一条消息 | **400 3051** |
| 12 轮历史各 1 张 + 当前 1 张 | **400 3051** |
| 10 个 tool_result 各带 1 张截图 | **400 3051** |
| 6 个 tool_result 各带 1 张截图 | 200 |

也就是说：**计数是整条请求的、跨消息的、含 tool_result 的**，跟 `max_tokens`、流式无关，换 Key 也一样（改的是请求不是账号）。

### 上限是**按模型**的，不是一个数

实测（2026-11-29，同一把 Key，逐个把每种模型顶到拒绝）：

| 模型 | 上限 | 实测 |
| --- | --- | --- |
| `mistral-large-4` | **100** | 100 张 200，101 张 → `maximum allowed of 100` |
| `deepseek-v4-1-flash-1017` | **20** | 20 张 200，21 张 → `maximum allowed of 20` |
| `mistral-small / medium / vibe-cli / vibe-cli-fast / vibe-cli-with-tools` | 8 | 8 张 200，9 张 → `maximum allowed of 8` |
| `zai-glm-5-3-flash` | 8 | 8 张 200，9 张 → `maximum allowed of 8` |
| `devstral-latest` | 8 | 目录写的是纯文本，**实际收图**：8 张 200，9 张 → `maximum allowed of 8` |
| `zai-glm-5-3`（非 flash） | 无 | 1 张就 `Image input is not enabled for this model` |
| `codestral-latest` | 无 | 同上，纯文本 |

所以**不能用一个全局 8 去裁**：那样 deepseek 的 12 张会被白丢 4 张、large-4 的 30 张会被白丢 22 张。上限跟着模型走：

- `MaxRequestImages(id)`：preset 显式覆盖 → 已知前缀（`deepseek*` = 20，`mistral-large*` = 100）→ 默认 8；
- preset 里 `MaxRequestImages: ImageCapNone`（= -1）表示「这模型不吃图」，此时**不裁**，把上游原文透给客户端，而不是悄悄把用户的附件删成 0 张。

### 处理：发送前裁剪，不报错

`mistral.PrepareBody` 在渲染请求体时调用 `mistral.TrimImages`：

1. `CountImages` 逐条消息数图（认得 `image_url` / `image` / `input_image`，认得 `image_url` 是字符串还是 `{url:...}`，也钻进 `tool_result` 的嵌套 `content`）；
2. 超限时**从最旧的开始**把图片换成文本占位 `[image omitted: ...]`；
3. **保留最新 N 张**（N = 该模型的上限，见上表）—— 当前这轮问的那几张不能丢；
4. 文字、role、tool_call/tool_result 配对**一个不动**，只换图块的 type；
5. 上限来自 `ModelPreset.MaxRequestImages`（deepseek 20 / large-4 100），没配就是 `DefaultMaxRequestImages = 8`。

不选「直接 400 给客户端」的理由：长会话攒截图是常态，不是滥用；上游一拒就是整轮失败，而客户端拿到的 400 里没有任何可操作信息。裁剪之后模型至少知道「这里本来有张图，被截掉了」。

### 错误分类

`Classify` 新加 `ClassRejected`：图片超限、`extra_forbidden`、`is not supported for this model` 这类**请求体本身**的问题都归这里。

- **不** park 账号（Key 没问题）；
- **不** 换号重试（同一个 body 换谁都是同一个 400，纯烧钱）；
- 直接把上游原文回给客户端，`kind: stop`。

顺带修了 `errorMessage`：FastAPI 的校验错误把内容放在 `detail: [...]` **数组**里，原实现只认 `detail` 字符串，422 的说明整条丢失、分类退化成 `ClassFatal`。现在会拼成 `extra_forbidden.body.thinking: Extra inputs are not permitted` 这种可读文本。
## 10. 环境变量

| 变量 | 默认 | 作用 |
| --- | --- | --- |
| `WB_MISTRAL_BASE` | `https://api.mistral.ai` | 上游根（代理/测试） |
| `WB_MISTRAL_INFLIGHT` | `4` | 单 Key 并发上限（0 = 不限） |
| `mistral_history_limit_mib`（设置项） | `0` | 历史裁剪上限（MiB），0 = 不裁 |

## 11. 测试

```bash
# 离线（全部 fixture，不打网络）
go test ./internal/upstream/mistral/ ./internal/pool/ ./internal/ops/ ./internal/gateway/openai/

# 真实 Key（打完就走，不进常规跑）
WB_MISTRAL_LIVE_KEY=mstrl_... go test ./internal/upstream/mistral/ -run 'LiveProbe|LiveEffort|LiveImage' -v
WB_MISTRAL_LIVE_KEY=mstrl_... go test ./internal/gateway/openai/ -run LiveMistral -v
```

- `live_probe_test.go`：目录 63 个模型 + 套餐读取。
- `live_effort_test.go`：11 个 preset × 6 个档位的矩阵，断言一个 400 都不出。
- `live_images_test.go`：12 张图原样发出去必须被拒，`PrepareBody` 之后必须 200 —— 这是裁剪逻辑的回归锚点。
- `live_images_per_model_test.go`：逐个模型顶到上限+1 张，断言拒绝文案里的数字正好等于 `MaxRequestImages`，再断言正好上限张数必须 200。上游哪天改了数，这条先红。

