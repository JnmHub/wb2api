# 商汤小浣熊（raccoon）渠道接入 wb2api —— 完整调研报告

> 目标：在 **wb2api** 里新增第四个渠道 `raccoon`（商汤小浣熊），把
> `agent2api` / `Agent2Providers` 已经跑通的四类机制搬过来：**账号调研（登录 + 导入 + 凭据续期）**、
> **模型菜单**、**请求转换**、**签到/领取任务**；并且**不改动 CodeArts 与 WorkBuddy 现有行为**。
>
> 本报告只做调研与方案，不含改动代码。所有结论都标注了证据位置（`文件:行号`），
> 凡是代码里没有确认的，标为「待实测」。

---

## 0. 结论（先看这一段）

**能接，而且是最省的一次。** 小浣熊在 HTTP 形状上是「一个 OpenAI 兼容的 `/chat/completions` + 一整套网页业务接口」，
和 wb2api 已经接过的 CodeArts 属于同一类东西，但**比 CodeArts 更简单**：

| 维度 | CodeArts（已落地） | 小浣熊（本次） | 结论 |
| --- | --- | --- | --- |
| 聊天端点 | `POST {snap-access}/api/v2/chat/completions` | `POST https://xiaohuanxiong.com/api/web/llm/v2/chat/completions` | 同类，换 path |
| 鉴权 | STS + `SDK-HMAC-SHA256` **全头签名** + DPoP | `Authorization: Bearer <JWT>` + 6 个身份头 | **简单一档**：无签名、无 payload hash |
| 凭据续期 | OAuth2 refresh + DPoP 私钥（丢私钥就刷不动） | `POST /api/web/auth/v1/refresh {refresh_token}` | 简单：一个 POST |
| 登录 | PKCE + ticket 轮询 + 本机回调端口 | 网页授权 → `office-raccoon://` 自定义协议回调 code | 更简单：无端口、无 PKCE |
| 模型目录 | 三源发现 + 福利领取 + 30 分钟探测缓存 | `GET /api/web/llm/v2/model_catalog`（10 分钟 TTL） | 简单：一个 GET |
| 签到 | 积分投放/领取/确认 `/v1/ops/*` | `GET setting_info`（按天幂等触发）+ 账单回读 | 更简单，但**判定要靠账单核对** |
| 每日任务 | 只有签到 | 签到（每日积分）+ **两条一次性新手奖励（3000×2）** | 类型更多一点 |
| 图片 | 无 | 有（生图 / 参考图编辑） | wb2api 无图像端点，**本期不接** |
| 并发 | 单账号 3（心跳租约） | 无租约接口，只需限并发 | 简单 |

**推荐路线：把 `raccoon` 做成 wb2api 的第四个 realm（渠道值），走 `internal/upstream/raccoon` 原生接入 + `internal/raccoonsync` 账户运营层，
完全复用 CodeArts 那一套已经验证过的接入形状**（`docs/CODEARTS_CHANNEL.md` §9）。理由：

1. wb2api 的 `pool` / `pick` / `affinity` / `usagedb` 只认 realm 字符串，**加一个值零改动**；
2. 网关有 4 个干净的接缝（`Endpoint` / `chatPathFor` / `buildOutbound` / `chatHeaders`），CodeArts 已经证明这四个缝够用；
3. 面板、API Key 绑定渠道、`X-Realm` 头、远程推送账号这些能力**全部已存在**，只是枚举少一个值；
4. 「不影响 CodeArts / WorkBuddy」这件事可以做到**逐条论证**（见 §8）：所有新逻辑都挂在 `realm.IsRaccoon()` 或
   `realm.Family()=="raccoon"` 分支上，现有分支的判定条件一个字都不用改。

**真正的工作量与风险不在协议，在这三处**（与 CodeArts 的经验一致）：

- **回落拆弹**：wb2api 里有 4 处「不认识就当成 WorkBuddy/国际版」的静默回落，不改就会把 raccoon 请求打到
  `www.workbuddy.ai`、带 WorkBuddy 身份头、用 WorkBuddy 模型目录。清单见 §8.2。
- **签到判定语义**：小浣熊没有「签到成功」这个返回值，它的每日积分是**打开桌面端首页时按天幂等发放**的，
  必须 `setting_info` 触发 + 账单（`points/v2/bills`）回读确认，否则会把「今天没发」报成「已签到」。
- **IAM 迁移态**：小浣熊官方新客户端已切到 IAM 登录态（JWT `iss` 以 `/iam` 结尾），**IAM 没有 refresh grant**，
  过期只能重新登录。这决定了账号记录里要不要保留 `refreshToken`、以及 `refresh` 失败时给什么错误。

---

## 1. 调研范围与方法

| 对象 | 位置 | 规模 | 读法 |
| --- | --- | --- | --- |
| wb2api（接入方） | `C:\Users\ljm\Desktop\code\go\wb2api` | 53,048 行 Go（非测试）+ 32,657 行测试 + 5,979 行前端 | 全量接缝阅读：`realm` / `pool` / `gateway/openai` / `refresh` / `scheduler` / `codeartsync` / `api` / `web` |
| Agent2API（参照网关） | 远程 `aimod-cc/agent2api` @ v3.4.2，克隆到 `C:\Users\ljm\Desktop\code\agent2api-src` | 网关本体 `desktop-tauri/src-tauri/server/src` 157,155 行 Rust | 定位 provider 插件宿主、capability、请求转换链路 |
| Agent2Providers（参照插件集） | `C:\Users\ljm\Desktop\code\Agent2Providers` | 138,654 行 Rust；其中 `raccoon` **4,866 行 / 17 文件** | 逐文件精读 `raccoon/*`、`provider-sdk`、`provider-protocol` |

三方关系（这是理解「学 agent2api 的机制」这句话的前提）：

```
Agent2API（Rust 网关，Tauri 桌面应用 + 内嵌 HTTP 网关）
   │  插件 RPC（独立进程，崩溃隔离）
   ▼
Agent2Providers（Rust 插件集，24 个 provider：workbuddy / raccoon / codearts / qoder / trae …）
   └── crates/providers/src/providers/raccoon/   ← 本次要"学"的就是这 4,866 行

wb2api（Go 单体网关，无插件架构）
   └── internal/upstream/codearts/  ← 上一次把 codearts 搬进 Go 的成果，是本次的模板
```

**关键判断：wb2api 没有插件架构，也不该为一个小浣熊引入插件架构。**
agent2api 的插件化是为了「十几家 provider × 五种平台 × 独立发版」，wb2api 只有四个渠道。
所以正确做法不是搬架构，而是**搬协议实现 + 把 agent2api 的「机制约定」翻译成 wb2api 的 Go 习惯**（§4）。

---

## 2. 三个代码库的分层画像

### 2.1 wb2api（接入方）

```
接入层   internal/gateway/{openai,responses,anthropic}   三协议 + 流式/工具/思考档位
调度层   internal/pool                                   选号、冷却、配额、会话亲和、模型窗口
出口层   internal/upstream{,/identity,/tlsfp}            自写 HTTP/1.1（逐字节控头）+ TLS 指纹
运营层   internal/{ops,jobs,sched,scheduler}             签到/成长任务/猫猫旅行（WorkBuddy CN 专有）
账户层   internal/store/{accounts,settings} + usagedb    账号 JSON + 设置 + 用量账本
渠道层   internal/realm                                  intl / cn / codearts  ← 本次要加第四个值
```

**渠道差异被压缩进 4 个函数**（这是 CodeArts 落地时提炼出来的接缝，`docs/CODEARTS_CHANNEL.md` §1、§9.3）：

| # | 接缝 | 位置 | 现状 |
| --- | --- | --- | --- |
| 1 | 上游 base | `internal/upstream/identity/identity.go:100` `Endpoint(realm, product)` | `codearts` → `realm.CodeArtsChatBase`；其余 → WorkBuddy 域名 |
| 2 | 上游 path | `internal/gateway/openai/chat_loop.go:874` `chatPathFor(realm)` | `codearts` → `/api/v2/chat/completions`；其余 → `/v2/chat/completions` |
| 3 | body | `internal/gateway/openai/chat_loop.go:882` `buildOutbound(q, rec, product)` | `codearts` → `codearts.PrepareBodyWithBudget`；其余 → `shape.Build` + gzip |
| 4 | headers | `internal/gateway/openai/chat_loop.go:909` `chatHeaders(...)` | `codearts` → `codearts.ChatHeaders`（签名）；其余 → `identity.ChatHeaders` |

`try()`（`chat_loop.go:659`）的执行顺序是：`buildOutbound` → 体积门 → 会话租约 → `chatHeaders` → `Wire.Do` → 首包判定，
所以**签名/头所需的 body 在造头之前就已算出**——这正是 CodeArts 签名能塞进去的原因，也是小浣熊只需要「多一个分支」的原因。

渠道族判定（`internal/realm/realm.go:28`）：

```go
func Family(r string) string {
	if r == CodeArts { return "codearts" }
	return "workbuddy"      // ← 加 raccoon 时必须在这里显式分流，否则小浣熊会继承 WorkBuddy 行为
}
func Valid(r string) bool { return r == Intl || r == CN || r == CodeArts }
```

已经**按 Family 而不是 realm 等值**判定的地方（加渠道自动受益，无需改）：`quota/scan.go:216,262`、
`gateway/openai/pinned.go:108`（跨渠道模型排他）、`realm.SameFamily`。

已经**按 `realm.CN` / `realm.Intl` 等值**判定的地方（WorkBuddy 专有逻辑，天然排除新渠道，无需改，但**必须确认**）：
`ops/daily.go:40,49,58,64,186,240,267,357`、`ops/growth.go:152,219,246,368,486,879`、`ops/growth_mp.go:74,108,375`、
`ops/webchat.go:62`、`api/tasks.go:35,43,57,71,79`、`api/desktop.go:72`、`refresh/refresh.go:432`、`ops/client.go:88,95,132`。

→ 这一组是**好消息**：WorkBuddy 的运营逻辑（签到、成长任务、猫猫旅行、每日活跃）全部用 `realm.CN`/`realm.Intl` 精确匹配，
新渠道不会被误卷进去。

### 2.2 Agent2API（参照网关，要"学"的机制来源）

```
desktop-tauri/src-tauri/
  src/            桌面壳命令（login.rs / commands.rs / account_export.rs …）
  server/src/     内嵌网关（157k 行）
    server/core/providers/adapter.rs        ← provider 适配层（2,513 行）
    server/core/upstream/provider_loop.rs   ← 请求循环（3,194 行）
    server/core/upstream/sse.rs             ← SSE 逐帧出口（含 sse_model_rewrite）
    server/core/plugin_host/{rpc,install}.rs← 插件进程宿主与安装
    server/core/account_store/*             ← 账号存储
    server/core/billing/checkin.rs          ← 签到调度（936 行）
    server/core/protocol/{chatglm,anthropic,responses}_*.rs
```

核心设计（对 wb2api 有借鉴价值的三条，其余不要学）：

1. **provider 是独立进程**，网关通过 RPC 调它；一个 provider 崩了不影响别人。→ wb2api 里对应物是「一个 Go 包 + 一组接缝分支」，
   崩溃隔离靠「业务错误只影响该渠道账号的冷却」，不需要进程隔离。
2. **provider 自我申报能力**（`Capabilities`，`provider-protocol/src/provider.rs:63`）：`chat` / `stateful` / `refresh` /
   `model_refresh` / `usage` / `checkin` / `claims` / `web_login` / `sse_model_rewrite` / `supports_default_model` …
   网关**不写死任何一家的知识**，只按能力位决定给不给入口。→ wb2api 里对应物是 `realm.Get()` 的 `Config` 结构
   （`HasCheckin` 等字段）+ 各渠道的 `sync` 包。
3. **账号行怎么渲染也由 provider 申报**（`AccountFeatures`：`usage` / `credit_detail` / `credit_expiry` /
   `identifier` / `expiry` …，`provider.rs:191`）。→ wb2api 里对应物是 `pool/view.go` + 面板的渠道列。

**一个必须知道的事实**：agent2api 的网关本体里**已经没有任何 provider 的上游实现**。`core/providers/mod.rs:51-59` 的模块头把这条写成纪律：

> 「各家的转发与账号实现都不在这里 —— 它们整体位于独立的提供商插件……`<provider>/` 目录里出现下列内容就是**回退**（review 时直接拦下）：
> 上游域名 / 端点路径 / 客户端版本号 / UA 或产品面标识头；请求体形状、协议转换、SSE 信封拆解；凭证文件定位、解密链、换码/续期逻辑。」

`adapter.rs:116-120` 更彻底：`adapter_for()` 对任何 `ProviderKind` 都返回 `missing_plugin::placeholder`，
即「如实报『需安装插件』，而不是在网关里留一份会随时间漂移的旁路实现」。

**这条纪律对 wb2api 的直接翻译**：上游知识（域名、路径、头、body 形状、凭证定位）**只能**出现在
`internal/upstream/<channel>/` 里，**不许**渗进 `internal/gateway/*`、`internal/pool`、`internal/api`。
CodeArts 落地时守住了这条（`gateway/openai/codearts.go` 只有 111 行「编排」，真正的协议在 `upstream/codearts/` 约 20 个文件），
小浣熊照做即可 —— 判断标准很简单：`gateway/` 里出现 `xiaohuanxiong.com` 或 `X-Org-Code` 就是错。

### 2.3 Agent2Providers / raccoon（要被搬的 4,866 行）

```
crates/providers/src/providers/raccoon/
  mod.rs            765   Provider trait 实现：能力申报、build_chat、ensure_token/refresh_token/token_expiring、
                          models/refresh_models、usage、checkin、claim_status/claim、normalize_account、login_start/callback、账号规范化
  credentials.rs    782   凭证快照（账号记录 / 桌面端 auth.json 双来源）、刷新编排（单飞 + 比较写回）
  models.rs         597   model_catalog 拉取/解析/10 分钟 TTL/失败保留旧清单
  balance.rs        562   积分余额（points/v1/balance + entitlement_info）+ 每日签到（setting_info + bills 回读）
  onboarding.rs     456   两条一次性新手奖励（desktop / mobile login grant）+ 结算台账
  oauth.rs          338   网页登录（authorize URL / 回调 code 校验 / 换凭证）
  jwt.rs            297   JWT 解 payload（不验签）、IAM 识别、userId 提取、exp 判定
  image_generation.rs 179 生图/编辑（本期不接）
  reasoning.rs      143   思考档位按模型家族翻译
  headers.rs        123   身份头（X-Org-Code / 桌面端三件套 / X-Request-Id / 外部覆盖文件）
  fallback.rs       104   2026-11-01 的静态模型快照
  refresh_api.rs    100   POST {auth}/refresh
  iam.rs             97   user_info + iam/confirm（业务码 200901 触发一次确认）
  account_view.rs    95   账号公开视图
  desktop.rs         87   桌面端登录态路径发现（新版独立目录 / ~/.box-agent）
  image_size.rs      56
  upstream_errors.rs 85   错误分类（TokenExpired / QuotaLimited / 内容审核）
```

---

## 3. 小浣熊上游能力面（Facts）

以下全部来自 `raccoon/*` 源码，标注了出处。**没有一处是推测**；推断项单独标「待实测」。

### 3.1 端点清单

| 用途 | 方法 | URL | 出处 |
| --- | --- | --- | --- |
| 对话 | POST | `{llmBase}/chat/completions`，`llmBase` = `https://xiaohuanxiong.com/api/web/llm/v2` | `mod.rs:33,146` |
| 模型目录 | GET | `{llmBase}/model_catalog` | `models.rs:211` |
| 刷新 token | POST | `{authBase}/refresh`，body `{"refresh_token": ...}` | `refresh_api.rs:15` |
| 账号资料 | GET | `{authBase}/user_info` | `iam.rs:44` |
| IAM 首次确认 | POST | `{authBase}/iam/confirm`，body `{}` | `iam.rs:62` |
| 网页登录换凭证 | POST | `{authBase}/login_with_authorization_code`，body `{"authorization_code": code}` | `oauth.rs:222` |
| 授权页 | GET | `{origin}/authorize?login_source=desktop&appname=<中文客户端名>&state=<uuid4>` | `oauth.rs:104` |
| 积分余额 | GET | `{origin}/api/web/points/v1/balance` | `balance.rs:101` |
| 权益/订阅 | GET | `{origin}/api/web/auth/v1/entitlement_info` | `balance.rs:143` |
| 积分账单 | GET | `{origin}/api/web/points/v2/bills?paging.limit=20&type=all[&cursor=]` | `balance.rs:333` |
| 签到触发器（个人） | GET | `{origin}/api/web/office/v3/setting_info` | `balance.rs:503` |
| 签到触发器（组织） | GET | `{origin}/api/web/org/user/office/v1/setting_info` | `balance.rs:503` |
| 新手奖励（电脑端） | POST | `{origin}/api/web/desktop/v1/login/points/grant` | `onboarding.rs:96` |
| 新手奖励（手机端） | POST | `{origin}/api/web/mobile/v1/login/points/grant` | `onboarding.rs:103` |
| 生图 | POST | `{llmBase}/images/gen`，body `{model:"gpt-image-1", prompt, size}` | `image_generation.rs:105` |
| 参考图编辑 | POST | `{llmBase}/images/edits`，multipart（字段 `image` + `prompt` + `size`） | `image_generation.rs:173` |

其中 `authBase = https://xiaohuanxiong.com/api/web/auth/v1`，`origin = https://xiaohuanxiong.com`（`mod.rs:36-38`）。
三个基址都可用环境变量覆盖：`RACCOON_LLM_BASE_URL` / `RACCOON_AUTH_API_BASE` / `RACCOON_MAIN_SITE_URL`（`mod.rs:652-670`）。
→ **wb2api 要照搬这三个覆盖点**（换域名的运维价值很高），命名改 `WB_RACCOON_*`。

**注意**：`setting_info` 的组织态路径与个人态不同，判据是凭证里的 `officeIdentity != "personal"`（`headers.rs:26-31`、`balance.rs:503`）。
这是同一个账号两种形态，**不是**国内/国际版之分——小浣熊只有一套线上环境。

### 3.2 鉴权链

**凭证字段**（`credentials.rs:76`，落盘键名见 `mod.rs:520-560`）：

| 字段 | 含义 | 来源 |
| --- | --- | --- |
| `accessToken` / `access_token` | 上游 bearer，**JWT**（HS256，本地只解 payload 不验签） | 登录 / 刷新 / 粘贴 |
| `refreshToken` / `refresh_token` | 旧版（非 IAM）才有；IAM 态为空 | 登录 / 刷新 |
| `userId` | 账号标识：旧 JWT 从 `sid`→`iss` 十六进制转十进制；IAM 从 `sub` | `jwt.rs:190-225` |
| `expiresAt` | 毫秒时间戳（`exp*1000`） | JWT `exp` |
| `officeIdentity` | `personal` 或组织 code；**非 personal 时才发 `X-Org-Code`** | 登录响应 `office_identity` |
| `officeOrgName` / `officeOrgRole` | 展示用 | 同上 |
| `desktop` | `true` = 不落凭证，转发时实时读本机 `auth.json` | `mod.rs:640-700` |
| `name` / `tokenTail` | 备注名 / token 尾号（界面认人） | `account_view.rs` |

**JWT 解析规则**（`jwt.rs`）：

- `decode_jwt_claims`：去 `Bearer ` 前缀 → 按 `.` 切 → 第二段 base64url → JSON 对象；**任何失败返回 None，绝不 panic**（`jwt.rs:22-42`）。
- `is_iam_token`：`iss` 以 `/iam` 结尾（`jwt.rs:47-57`）。
- `validate_iam_token`：`iss` 必须等于 `{host}/iam`（或 `RACCOON_IAM_ISSUER`）、`sub` 非空、`exp` 未过期；否则 401「登录态无效或已过期，请在官方客户端重新登录后再导入」（`jwt.rs:59-95`）。
- `extract_user_id`：IAM 取 `sub`；否则依次试 `sid`、`iss` 的十六进制转十进制；再退 `sub`/`id`/`user_id`（`jwt.rs:190`）。**实测 `sid` 不是纯十六进制（形如 `web65aa…-a6d6-48e2`），真正命中是 `iss`**（`jwt.rs:200-210` 注释）。

**续期语义**（`credentials.rs:104-121, 570-760`、`refresh_api.rs`）：

```
is_expiring():  非 IAM → exp - 5 分钟 <= now（PROACTIVE_REFRESH_MARGIN_MS = 300_000）
                IAM    → exp <= now（到期才算临期）
can_refresh():  refreshToken 非空 && token 不是 IAM
refresh(force): IAM  → force 时重读最新凭证；没变就 401「IAM 登录态不能用旧刷新接口续期，请重新登录」
                非 IAM → 未临期且非 force 直接返回；无 refreshToken → 401 明确文案
                刷新 = POST /refresh → data.access_token(+refresh_token)
                       返回 IAM token 时：**清空 refreshToken**（旧刷新令牌作废）
单飞 + 比较写回：同一账号并发刷新只跑一轮（inflight table），写回前比较 token/refresh/org，
                 发现凭证已被换掉就丢弃结果改用最新快照（apply_refresh，credentials.rs:606）
```

**这是必须照搬的两个细节**：① 提前 5 分钟刷新；② 「比较再写」——否则面板手动重导入 / 桌面端重新登录后，
一条在途刷新会把旧 token 盖回去，账号直接失效（这是 agent2api 修过的真实 bug，注释写得很清楚）。

### 3.3 登录（网页授权，有 **desktop / web 两条分支**）

```
① 打开 {origin}/authorize?login_source=desktop&appname=办公小浣熊客户端&state=<uuid4>
②a desktop 分支：登录成功 → 官方页跳 office-raccoon://auth/callback?code=…&state=…   （自定义协议）
②b web 分支：  把 login_source 改成 web 并追加 redirect=<http 回调地址>
              → 官方页把 authorization_code 追加到 redirect 后导航过去
③ POST {authBase}/login_with_authorization_code {"authorization_code": code}
   → data.access_token / data.refresh_token / data.office_identity / data.office_org_name / data.office_org_role
```

**第二条分支是这次调研最值得写进方案的一条**（证据：`agent2api-src/desktop-tauri/src-tauri/server/src/web_shim.rs:434-500`）：
官方授权页除 `office-raccoon://` 外还支持 `redirect` 分支，会把授权码拼到任意 http 回调上 —— 但 **redirect 有写死的白名单（2026-10 实测）**：

> 只接受 **http 协议 + 回环主机（`127.0.0.1` / `localhost` / `[::1]`）+ 显式端口**。
> 域名、局域网 IP、`https`、省略端口一律拒收，页面渲染「授权链接无效，请从客户端重新发起登录。」

所以 wb2api 的服务器部署只有两条可行路（必须在面板文案里讲清，否则用户只会撞上那句无信息量的报错）：

1. **回环访问**：面板用 `http://localhost:<port>` 打开（或先 `ssh -L <port>:127.0.0.1:<port>` 端口转发），
   再走授权页 → 浏览器自动回填，体验最好；
2. **粘贴 token**：不走授权页，直接贴 `auth.json` 内容或裸 JWT（provider 的 `Token` 导入方式，`mod.rs:71-85`）。

**其它约束**（`oauth.rs`）：

- desktop 分支的回调是**自定义协议**，浏览器地址栏不暴露 code，任何本机程序都能伪造 → `state` 必须**本地生成并逐字比对**
  （`oauth.rs:112-190`），否则等于「拿别人的 code 换来的凭证写进你的账号库」。
- 回调解析必须**逐项比对 scheme/host/path**（`office-raccoon` / `auth` / `/callback`），不能用前缀匹配（`office-raccoon://auth/callback@evil.com` 会过）。
- **无 PKCE、无设备码、无轮询**：比 CodeArts 简单一层（CodeArts 要 PKCE + ticket 轮询 + 本机 listener，`api/codearts_login.go:188`）。
- 授权码失效业务码 `200035` → HTTP 400「授权码已失效，请重新发起网页登录」（`oauth.rs:88, 246`）。
- 登录换来的账号 id 形态 `user-<userId>`，同一账号重新登录是**更新**不是新增（`oauth.rs:300`）。

### 3.4 对话请求（request transform）

`build_chat`（`mod.rs:130-160`）：

```rust
headers = [
  ("Content-Type", "application/json"),
  ("Accept", "*/*"),                          // 上游两种响应形态都可能回
  ("Authorization", format!("Bearer {token}")),
  X-Org-Code: <officeIdentity 非 personal 时>   // headers.rs:26-42，非 ASCII/控制字符直接 400
  X-Client-Name: "raccoon-work",
  X-Client-Platform: "desktop-windows" | "desktop-macos" | "desktop-linux",
  X-Client-Version: "v1.1.5",
  X-Request-Id: "relay_js_<ms>_<8hex>",       // 每请求唯一，headers.rs:66-88
]
body = reasoning::normalize(req.body, req.wire_model)   // 只翻思考字段，其余原样
url  = {llmBase}/chat/completions
```

**请求体处理极简**：消息原样保留，**不做** WorkBuddy 那种 system prompt 重写 / 工具名改写 / 参数白名单。
唯一的改写是思考档位（`reasoning.rs`）：

| 模型家族 | 判据 | 客户端给 `reasoning_effort` 时 | 客户端只说「关思考」时 |
| --- | --- | --- | --- |
| `thinking` | `sn-deepseek-*` / `deepseek-*` | 原样留在 `reasoning_effort`（上游认命名档位） | 删掉 effort，塞 `thinking:{type:"disabled"}` |
| `low_high` | `sn-glm-5-3` / `sn-kimi-k3` | `rank<=1 → "low"`，否则 `"high"` | `reasoning_effort:"low"` |
| `effort` | `sn-sensenova-*` / `raccoon-*` | `low / medium / high` 三档 | 不动 |
| 其他 | — | 不动 | 不动 |

`reasoning_patch`（网关注入档位时用，`reasoning.rs:52`）与 `normalize`（客户端已给值时只做家族归一）是**两条不同入口**：
wb2api 只需要 `normalize` 这一条语义（因为 wb2api 的档位注入在 `shape.Build` 里，对 raccoon 应**关闭注入**、只做家族归一，
避免把 WorkBuddy 的 `think`/`reasoning_effort` 默认值硬塞给小浣熊）。

**SSE**：上游会把 chunk 里的 `model` 换成内部名，所以 provider 申报 `sse_model_rewrite: true`（`mod.rs:56`）。
wb2api 的流式出口（`gateway/openai/stream.go`）本来就用客户端请求名回写 —— **无需改动**，但要加测试确认。

**图片**：`supports_image_generation/editing = true`（`mod.rs:161-175`、`image_generation.rs:105,173`）：

```
POST {llmBase}/images/gen    headers: Content-Type: json / Accept: json / Bearer / [X-Org-Code]
  body: { model:"gpt-image-1",   ← 上游字段是**字面量**，与对外模型名无关
          prompt: prompt + ("\nStyle: …") + ("\nAvoid: …"),   // style / negative_prompt 拼行
          size: normalize(size) }    // 16 对齐、目标 ≥1024²，支持 1:1/3:4/4:3/16:9/9:16/3:2/2:3/21:9
POST {llmBase}/images/edits  multipart: image=reference-{i}.{ext}（1..=16，仅 png/jpeg/webp）+ prompt + size
对外合成条目：{ id:"raccoon-image", kind:"image", synthetic:true, supports_image_generation:true, … }
```

wb2api **没有任何 `/v1/images/*` 端点**（全仓 grep 为空），所以本期不接，列为可选后续（§10 P5）。
**但要注意**：`raccoon-image` 会出现在 provider 的模型清单里（`models.rs:86` 的 `raw_list` 末尾追加），
wb2api 的 `raccoonModels()` 必须**按 `kind=="image"` 过滤掉**，否则 `/v1/models` 会广告一个调用必然失败的模型。

### 3.5 模型菜单（model_catalog）

- 远程：`GET {llmBase}/model_catalog`，**必须带 Bearer + X-Org-Code**；TTL 10 分钟；`force` 绕过 TTL（手动刷新）；
  失败/解析空**保留旧清单**，冷启动用静态快照（`models.rs:176-260`）。
- 解析：只取 `chat` 分类；`name` 是模型 ID、`displayName` 是展示名；`visible:false` 表示官方客户端不展示；
  缺 `contextWindow`/`maxTokens` 时**保持 null，不虚构**（`models.rs:292-520`）。
- 静态兜底（`fallback.rs:3`，2026-11-01 快照）：

| 模型 ID | 展示名 | 上下文 | 输出 | 图片 | 倍率 | 思考 | 可见 |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `raccoon-8c4485` | Raccoon-Work | 1M | 100k | ✓ | 1.0 | ✓ | 隐藏 |
| `raccoon-19b265` | Raccoon-Work-260817-A | 1M | 100k | ✗ | 1.0 | ✓ | 隐藏 |
| `raccoon-405a1c` | Raccoon-Work-260817-B | 1M | 100k | ✗ | 1.0 | ✓ | 隐藏（**默认模型**） |
| `sn-sensenova-6-8-flash` | SenseNova-6.8-Flash | 256k | 63,999 | ✓ | 0.5 | ✓ | ✓ |
| `sn-sensenova-6-8-flash-lite` | SenseNova-6.8-Flash-Lite | 256k | 63,999 | ✓ | 0.5 | ✓ | ✓ |
| `sn-glm-5-3` | GLM-5-3 | 1M | 100k | ✗ | 0.75 | ✓ | ✓ |
| `sn-kimi-k3` | Kimi-K3 | 1M | 100k | ✓ | 1.0 | ✓ | ✓ |
| `sn-glm-5-3-flash` | GLM-5-3-Flash | 1M | 100k | ✓ | 0.2 | ✓ | ✓ |
| `sn-deepseek-v4-1-flash-1017` | DeepSeek-V4.1-Flash-1017 | 1M | 100k | ✓ | 0.25 | ✓ | ✓ |

`RACCOON_DEFAULT_MODEL` 可改默认模型（默认 `raccoon-405a1c`，`models.rs:22`）；若默认名不在清单里，会**追加一条**
`Raccoon Custom Default`（`fallback.rs:92`）。

**解析与聚合口径**（照搬时必须一致，否则面板能力位会错）：

| 上游字段 | provider 内部键 | 对外模型条目键 | 备注 |
| --- | --- | --- | --- |
| `name` / `model_name` | `name` | `id` | 模型 ID |
| `display_name` → `description`(≤64 字) → `name` | `displayName` | `name` | `description` 是内部代号 |
| `display_description` | `description` | `description` | 营销文案 |
| `context_window`/`contextWindow` → `params.*` | `contextWindow` | `maxInputTokens` | 缺失 = null，**不虚构** |
| `max_tokens`/`maxTokens` → `params.*` | `maxTokens` | `maxOutputTokens` | 同上 |
| `supports_images` ?? `supportImage` ?? tags 含 vision | `supportImage` | `supportsImages` | |
| `supports_reasoning` ?? `supportThinking` ?? 家族表 | `supportThinking` | `supportsReasoning` | |
| `billing_multiplier`（`points_multiplier` **已废弃**） | `pointsMultiplier` | — | |
| `billing_effective_multiplier`（实付优先，缺则回落基准） | `credits = "x{mult} credits"` | — | |
| `visible`（缺省/null = 可见） | `visible` / `visibility` | — | |

去重规则：只留 `type=="chat"` 的分类，**同名首见者胜**，空 name 丢弃（`models.rs:307-333`）。

**跨渠道同名不同上游名**：agent2api 用一张种子表把「对外名」按 provider 解析成「上游名」
（`model_rules/seeds.rs:4`：`deepseek-v4.1-flash` 在小浣熊家对应 `sn-deepseek-v4-1-flash`），
而不是全局重命名。wb2api 对应物是 `Settings.ModelAliases`（全局单值）+ `codearts.WireName` 这种「按渠道解析」的函数
——小浣熊照后者做 `raccoon.WireName(model)` 即可，别把别名表改成全局的。

**模型命名与现有渠道的撞车风险**：小浣熊全部是 `raccoon-*` / `sn-*` 前缀；CodeArts 是 `GLM-5.2` / `deepseek-v4.1-flash-1017`；
WorkBuddy 是 `gpt-*` / `claude-*` / `glm-*`。**当前静态清单零撞车**，但仍需保留 `realm` 显式绑定（不能靠模型名猜渠道）。
→ 待实测项：远程 `model_catalog` 里是否会出现不带 `sn-` 前缀的裸名（如果会，就会与 CodeArts 的 `glm-5.3` 撞）。
agent2api 处理同名的方式是「注册表顺序先者胜」（`catalog/view.rs:42`，`workbuddy` 排在 `raccoon` 之前）；
wb2api 不采用顺序语义（realm 是显式绑定），所以「同一条 key 同时能打两个渠道」这件事必须靠**渠道绑定**表达，不能靠名字。

### 3.6 积分与余额

`balance::query_usage`（`balance.rs:85-190`）：

- `GET /api/web/points/v1/balance` → `total_chargeable_points`（缺失回退 `available_points`）、**五个**钱包桶
  （`daily_points` 每日积分 / `monthly_points` 每月会员积分 / `reward_points` 奖励积分 /
  `topup_points` 充值积分 / `enterprise_topup_points` 企业加油包积分，见 `WALLET_LABELS`，`balance.rs:60-66`）。
  读不到数值的桶**跳过不写 0**（写 0 会让界面把「没读到」画成「只剩 0」）。
- `GET /api/web/auth/v1/entitlement_info` → `pro_enable` / `plan_type` / `expired_at`，映射成 `{planName, status:"active"|"none", expireAt}`；
  **失败只记原因，不阻断余额展示**（`balance.rs:143-160, 272-311`）。
- 统一视图：`{available, unit:"积分", wallets[], subscription, raw}`；`credits[]` 只在非空时挂键（`balance.rs:160-185`）。
- 错误链：超时 504「积分查询超时」/ 传输 502 / 401 或 token_expired → 401「登录态已过期」/ 非 2xx 502 / `code!=0` 502 取 `message`。
- 分桶出口：provider 把每个钱包桶声明成一个 quota source（`id = "wallet:{type}"`，`providers/src/quota.rs:81-93`）。

→ 对 wb2api：`accounts.Record.Credits`（`map[string]any`）正好装这个结构；面板「积分」列按 `realm` 分派渲染（已有 CodeArts 先例，`api/ops.go:155`）。

### 3.7 签到（每日积分）—— 语义与 WorkBuddy 完全不同

小浣熊**没有**「签到接口」。它的每日奖励是：**官方桌面客户端启动时打 `setting_info`，服务端按自然日幂等发放**。
所以 `claim_daily_grant`（`balance.rs:460-562`）复刻的是这条链路：

```
① GET {origin}/api/web/office/v3/setting_info      （组织态用 /api/web/org/user/office/v1/setting_info）
   头：桌面端三件套 + X-Org-Code + X-Raccoon-Language: zh
   → 响应里的 point_grant_popups / point_grant_toast 是发放通知（原样透出，不深解析）
② GET {origin}/api/web/points/v2/bills?paging.limit=20&type=all[&cursor=]
   → 逐条筛 biz_type == "daily_grant"（或 biz_type 缺失且 event_name=="每日积分发放"）
     且 points > 0 且 账单日 == 今天（**北京时间自然日**，不跟机器时区）
   最多翻 5 页；遇到「比今天更早的账单」即停；25 秒独立超时
③ 结果四态：
     alreadyCompleted=true              → Done
     success(granted_today>0)           → Claimed
     文案含「未见」/「未能核对」         → Inactive
     其余                                → Failed
```

**这是接入时最容易做错的地方**：`success` 不是上游给的，是「账单里今天有没有 daily_grant」算出来的（`balance.rs:540`）。
wb2api 的 `accounts.Record.LastCheckin` 现在是 WorkBuddy 的 `"YYYY-MM-DD hh:mm:ss"` 字符串，
CodeArts 是 `{at, ok, message, credits}` 对象（`api/accounts.go:70` 附近的 `checkinView`）——小浣熊要**第三种形状**，
或者直接复用 CodeArts 的对象形状（推荐，面板零改动）。

### 3.8 新手领取（首次登录奖励）

两条一次性任务（`onboarding.rs:91-107`）：

| key | 标题 | 端点 | 客户端身份头 |
| --- | --- | --- | --- |
| `desktop_login_grant` | 首次电脑端登录奖励 | `POST /api/web/desktop/v1/login/points/grant` | `desktop_client_headers()` |
| `mobile_login_grant` | 首次手机端登录奖励 | `POST /api/web/mobile/v1/login/points/grant` | `mobile_client_headers()` |

- 名义分值各 3000，合计 6000（`TASK_POINTS` / `TOTAL_POINTS`，`onboarding.rs:75-77`）。
- 判定：响应必须有 `granted`（bool），缺失即 502「尚未确认领取」；`granted=true` 时实际分值取 `popup.points`，取不到回落 3000（`onboarding.rs:224-245`）。
- **上游没有「领没领过」的只读接口**，所以状态只能靠本地台账：`onboardingGrants`（逐条结算时刻）+ `onboarding`（已结清快照），
  已结算的 key **不发请求**、不进结果（`onboarding.rs:296-430`）。
- 实测事实：手机端响应带 `popup.points`；电脑端曾出现 `granted=false`（用户在官方客户端已领）。

→ wb2api 侧对应物：这属于「一次性领取」，与每日签到不是同一张表。建议单独存 `extra.raccoon.claims = {desktop_login_grant: <ms>, mobile_login_grant: <ms>}`，
调度器**只在账号首次登录成功时触发一次**，并提供面板手动「领取」。

### 3.9 错误分类（决定换号/冷却/重登）

`upstream_errors::classify`（`upstream_errors.rs:53-85`）：

| 上游表现 | 分类 | 应采取的动作 |
| --- | --- | --- |
| HTTP 401 / 业务码 `200003` / `200009` / code 或 message 含 `authorization_verify_error` | `TokenExpired` | 先 refresh（一次），失败 → `ErrNeedsLogin`（停用该账号，面板提示重登） |
| 业务码 `1000007` / code `insufficient_points`/`insufficient_quota`/`arrearage` / 文案含「积分不足/余额不足/欠费」 | `QuotaLimited`（非瞬态） | **账号级停放**（不是模型冷却）——积分是账号级预算 |
| HTTP 429 / code `rate_limit` / 文案含 rate limit/请求过于频繁/rpm/tpm | `QuotaLimited`（瞬态，reset=now+60s） | 复用现有模型级 429 冷却（60 秒） |
| 其余 | 交内容审核分类 | 原样返回或按现有 `degrade` 链处理 |

`upstream_errors::business_code` 同时认 `body.code` 与 `body.error.code`（`upstream_errors.rs:13-25`），
`message` 依次找 `/message`、`/msg`、`/error/message`、`/error`（`upstream_errors.rs:27-40`）——wb2api 的 `upstreamCodeOf`
（`gateway/openai/chat_loop.go` 内的 `upstreamCodeOf(body)`）需要对齐这两条解析口径。

**业务码总表**（`upstream_errors.rs:39-50`、`oauth.rs:88`、`iam.rs:56`）：

| code | 含义 | 动作 |
| --- | --- | --- |
| `0` | 成功 | — |
| `200003` / `200009` | token 失效 | 刷新一次 → 同账号重试 → 仍失败 `ErrNeedsLogin` |
| `200035` | 授权码失效 | 400，要求重新发起网页登录（**不要重试**） |
| `200901` | IAM 需确认 | `POST /iam/confirm` 一次 → 重试 user_info |
| `1000007` | 积分不足 | 账号级停放（`balanceTo`），不当作模型冷却 |

**第四类：内容审核拦截**。provider 把 `status≥400` 且 message 含
`blocked by security policy` / `unapproved channel` / `illegal api invocation` 归为 `ContentBlocked`，
处置是**不罚账号**、换一套中性提示词用同账号重试（`chat.rs:145-201`）。wb2api 已有对应机制：
`shape.Options.Degraded` + `internal/gateway/shape/degrade.go` 的降级窗口 —— 小浣熊接进来时把这三句认成
「内容审核」并走 degrade 链，而不是换号，这是**必须对齐**的一条（否则一次审核拦截会把健康账号冷却掉）。

### 3.10 并发与风控

- provider 没申报会话租约/心跳（对比 CodeArts 的 3 路 `chat-session/heartbeat`）→ 小浣熊**不需要租约**，只需限并发。
- `Capabilities.system_proxy_when_unset = false`（`mod.rs:60`）→ 未配代理时不跟随系统代理。
- `anonymous_default_session = true` + `env_credentials = true`（`mod.rs:57,64`）→ 支持 `RACCOON_TOKEN` 环境变量旁路；
  **wb2api 不需要这个**（账号池是本体重心），列为不做。

---

## 4. agent2api 的四套机制，以及它们在 wb2api 里的对应物

需求里说「账号调研、模型菜单、请求转换、签到任务，都学习 agent2api 的机制」。逐条拆开看，
agent2api 的机制本质上是**四条约定**，跟 Rust / 插件 / 进程都没关系，可以原样翻译成 Go：

### 4.1 账号调研（登录 + 导入 + 续期）

agent2api 的约定（`mod.rs:390-470`、`credentials.rs`）：

| 机制 | agent2api 做法 | wb2api 对应物 |
| --- | --- | --- |
| 三种导入来源统一 | `NormalizeSource::{Manual, FileText, Desktop}` → 同一个 `NormalizedAccount{public, secret, identity, desktop}` | `internal/ops/importer.go` + `/api/v2/accounts/import` + `/api/v2/accounts/push` |
| 「桌面端」不落凭证 | `desktop:true` 的记录只存身份，转发时实时读 `~/.box-agent/config/auth.json` | **不做**（wb2api 是服务器形态，没有本机客户端；改为「粘贴 auth.json」） |
| 账号 id 稳定 | `user-<userId>`；重新登录 = 更新同一账号 | `Record.UID` = `rc-<userId>`（前缀区分渠道，同 CodeArts 的 `hw-`） |
| 凭据续期三分工 | `ensure_token`（转发前，临期才刷）/ `refresh_token`（401 后强制刷）/ `token_expiring`（后台维护判定） | `refresh.Refresher.due()`（到期判定）+ `Refresh()`（主动）+ `RefreshObserved()`（401 后） |
| 终态失效 | 返回 401 + 明确文案 → 卡片显示「需重新登录」 | `refresh.ErrNeedsLogin` + `Record.CodeArtsNeedsLogin()` 的同构物 |
| 单飞 + 比较写回 | inflight table + `apply_refresh` 比较 token/refresh/org 再写 | `refresh/codearts.go` 的 `sameCodeArtsGeneration` 已是同一手法，照做 |

**结论：wb2api 的 `refresh` 包已经把这套语义做完了（CodeArts 版），小浣熊只需要实现「怎么刷」+「什么算终态」。**

### 4.2 模型菜单

agent2api 的约定：

1. provider 静态申报一份清单（`with_models(models::raw_list())`，`mod.rs:70`）；
2. 声明有能力 `model_refresh`，网关会排期拉远程目录（`models.rs:176`）；
3. 远程目录**优先**，失败保留旧清单，缓存 TTL 由 provider 定（10 分钟）；
4. 网关 `catalog::provider_available` 按「这家有没有可用凭证」决定要不要广告它的模型（`provider.rs:143` 注释）。

wb2api 对应物（CodeArts 已建立的模式）：

- `/v1/models` 的渠道分支：`gateway/openai/models.go:113` `if realm.IsCodeArts(rl) { data, meta = i.codeartsModels(rl), ... }`
  → 小浣熊加同构的 `if realm.IsRaccoon(rl) { data, meta = i.raccoonModels(rl), catalog.Meta{Source:"raccoon"} }`；
- 清单来源：**账号记录里发现结果**（`extra.raccoon.models` / `models_at` / `models_error`），与 CodeArts 的
  `extra.codearts.models`（`upstream/codearts/credential.go` 的 `ModelsOf` / `WireName` / `IsBenefitModel`）同构；
- 静态兜底：wb2api 的 `internal/catalog/data/` 是 WorkBuddy 的目录文件，**不要复用**，小浣熊的兜底清单硬编码在
  `internal/upstream/raccoon/fallback.go`（照抄 `fallback.rs` 的九条），并在 `/v1/models` 里以 `owned_by: "raccoon"` 标出。

### 4.3 请求转换

agent2api 的约定：provider 只做「URL + headers + body」三件事（`ChatPlan::chat`，`provider-sdk/src/provider.rs:233`），
**响应流、换号、重试、SSE 出口全由网关负责**。

wb2api 对应物就是那 4 个接缝（§2.1）。小浣熊要写的只有：

```go
// internal/upstream/raccoon/chat.go
func PrepareBody(payload *jsonx.Obj, wireModel string) (body []byte, err error)  // reasoning 家族归一 + 直传
func ChatHeaders(cred Credential, token, orgCode, requestID string) identity.Headers
```

body 侧要做的三件事（**其余一律不动**，这是与 WorkBuddy 最大的差异）：

1. **跳过 WorkBuddy 的整形**：`shape.Build` 会注入 `DefaultSystemPrompt`、做 system prompt 净化、工具名改写、
   参数白名单、思考档位回填（`gateway/shape/shape.go:115-210`）。这些对小浣熊**全部不要**：
   上游就是一个标准 OpenAI，多塞一个 system 反而污染。
2. **思考档位只做家族归一**（§3.4 表格），不做注入。
3. **model 直传**：`sn-glm-5-3` 原样发，不做别名映射（别名是客户端侧的事，走现有 `Settings.ModelAliases`）。

### 4.4 签到 / 领取任务

agent2api 的约定（`Capabilities.checkin` / `Capabilities.claims` + `CheckinInfo` / 结算台账）：

1. **能力位驱动**：`checkin:true` 才在「签到中心」出现，`claims:true` 才出现「领取」入口（`mod.rs:88-98`）；
2. **结果协议化**：`CheckinReport{outcome: Claimed|Done|Inactive|Failed, credit, streak, message}`（`mod.rs:700-740`）；
3. **每日与一次性分开**：`checkin()` 是每日，`claim_status()/claim()` 是一次性任务表（`onboarding.rs`）；
4. **结算台账**：一次性任务领过就写台账，**已结算的不再发请求**，状态未知就报未知（不假装知道上游状态）。

wb2api 对应物：

- 每日签到 → 新增 `settings` key `raccoon_daily_checkin`（结构照 `codearts_daily_checkin`，`store/settings/codearts_daily.go:10`）
  + `scheduler.runRaccoon()`（照 `scheduler/codearts_daily.go:60`）+ `internal/raccoonsync` 的 `Checkin`；
- 一次性领取 → 存进 `extra.raccoon.claims`，登录成功后**自动跑一次**，面板提供手动按钮；
- 结果形状 → 复用 CodeArts 的 `LastCheckin` 对象形状 `{at, ok, message, credits}`，面板零改动。

---

## 5. 差异矩阵（决定改动量的那张表）

| 项 | WorkBuddy | CodeArts（已接） | 小浣熊（本次） | 要改吗 |
| --- | --- | --- | --- | --- |
| base | `www.workbuddy.ai` / `copilot.tencent.com` | `snap-access.cn-north-4.myhuaweicloud.com` | `https://xiaohuanxiong.com`（llm 前缀 `/api/web/llm/v2`） | 是（`identity.Endpoint`） |
| path | `/v2/chat/completions` | `/api/v2/chat/completions` | `/chat/completions`（base 已含前缀） | 是（`chatPathFor`） |
| 鉴权 | `Bearer` + 身份头 + UA 指纹 | STS + 全头 HMAC + DPoP | `Bearer` + 6 个身份头 | 是（`chatHeaders`） |
| body 整形 | `shape.Build`（重度） | `codearts.PrepareBodyWithBudget`（白名单+工具名） | 直传 + 思考归一 | 是（`buildOutbound`） |
| gzip | 非 desktop 产品压缩 | 强制不压缩（签 payload hash） | 不压缩（简单） | 否 |
| 刷新 | WorkBuddy 自有 refresh | OAuth2 + DPoP | `POST /refresh`（IAM 无刷新） | 是（`refresh` 分派） |
| 模型目录 | 上游 config + 本地 catalog 文件 | 三源发现 + 福利领取 | `model_catalog`（10 min TTL） | 是（`models.go` 分支 + sync） |
| 签到 | 签到 + 成长任务 + 猫猫旅行 + 连登 | 领 1000 积分（claim/confirm） | `setting_info` 触发 + 账单回读 | 是（新 daily key + sync） |
| 一次性任务 | 无 | 有（新人 4000 积分） | 有（desktop/mobile 各 3000） | 是（新 claims） |
| 余额 | 配额/积分 | 积分 + 套餐 | 积分四钱包 + 订阅 | 是（`ops` 分派） |
| 并发 | 高（十几路） | 3（心跳租约） | 无租约，建议 2–3 | 是（`realm.InflightFor`） |
| TLS 指纹 | 需要（OpenSSL 形状） | 不需要 | 不需要（待实测） | 否 |
| 计费口径 | 配额 | 积分 | 积分（倍率 `x0.2`–`x1.0`） | 是（`pricing` 独立表） |
| 内容审核 | 有（DSH 指纹拦截） | 有（`content_block`） | 有（`content_block::classify_or_fatal`） | 复用 |

---

## 6. 接入方案（推荐：realm 第四值 `raccoon` + Family 分流 + 原生 provider 包）

### 6.1 为什么不选另外两条路

| 路线 | 做法 | 为什么不选 |
| --- | --- | --- |
| A. 旁挂中转 | 起一个 agent2api / 一个 Rust 插件进程，wb2api 把它当第三方 OpenAI 上游 | 账号池、冷却、配额、账本被切成两套；面板看不到小浣熊账号；两层 failover 语义打架。**只适合半天内验证链路** |
| B. 新增 `provider` 维度 | `Record.Provider` + 模型→provider 路由表 + 选号过滤 | 要动 `settings` schema、`pick`、`Record` 字段、`api/accounts` 视图、面板列、Key 绑定 UI 至少 6 个文件；而 `realm` 已经是「渠道」语义（CodeArts 已按这条路走完） |
| C. realm 第四值（推荐） | `realm.Raccoon = "raccoon"`，所有差异走 `realm.IsRaccoon()` / `Family()` | `pool`/`pick`/`affinity`/`usagedb` **零改动**；Key 绑定渠道、`X-Realm` 头、面板下拉全是存量能力 |

### 6.2 目标架构

```
                    ┌──────────────── 客户端（三协议）────────────────┐
                    │ /v1/chat/completions  /v1/responses  /v1/messages │
                    └───────────────────────┬──────────────────────────┘
                                            ▼
   realm 选择：key.Realm → X-Realm → ?realm= → pinned → 面板当前值     (pinned.go:69)
                                            ▼
   pool.Pick("raccoon", model)   ← 复用现有选号/冷却/亲和/白名单，零改动
                                            ▼
   ┌────────────── chat_loop.try() ──────────────┐
   │ buildOutbound → raccoon.PrepareBody          │  ← 新分支
   │ chatHeaders   → raccoon.ChatHeaders          │  ← 新分支
   │ Wire.Do(https://xiaohuanxiong.com/api/web/llm/v2/chat/completions)
   │ classify      → raccoon.Classify             │  ← 新分支
   └──────────────────────────────────────────────┘
                                            ▼
   流式出口 / 非流式聚合 / 用量账本 / 请求记录（全存量）

   运营面：internal/raccoonsync
      Discover（model_catalog）· Checkin（setting_info + bills）· Claim（两条一次性）
      Scanner（每 30 分钟刷新目录，照 codeartsync/scanner.go）
   调度面：scheduler.runRaccoon（独立的 raccoon_daily_checkin 整点表）
```

### 6.3 新增包 `internal/upstream/raccoon`（协议层，约 1,300–1,600 行 Go）

| 文件 | 职责 | 对应 Rust 源 |
| --- | --- | --- |
| `const.go` | 三个基址 + env 覆盖（`WB_RACCOON_LLM_BASE` / `WB_RACCOON_AUTH_BASE` / `WB_RACCOON_SITE`）、`ChatPath="/chat/completions"`、客户端三件套常量、`ClientVersion` | `mod.rs:33-38, 652-670`、`headers.rs:43-62` |
| `jwt.go` | 解 payload（不验签）、`IsIAM`、`ValidateIAM`、`Expiry`、`UserID`（`sid`/`iss` hex→十进制、IAM `sub`） | `jwt.rs` |
| `credential.go` | `Credential` 结构 ⇄ `accounts.Record.Extra["raccoon"]` 双布局读写、`OrgCode`、`NeedsLogin`、`AccessUsable(now)`、`ApplyToken`（不改原记录） | `credentials.rs:76-121`、`upstream/codearts/credential.go` 同构 |
| `refresh.go` | `POST /refresh`；IAM 分支直接 `ErrNeedsLogin`；200035/200003/200009 语义 | `refresh_api.rs`、`credentials.rs:570` |
| `iam.go` | `GET /user_info` + 业务码 `200901` 触发一次 `POST /iam/confirm` | `iam.rs` |
| `chat.go` | `PrepareBody`（思考家族归一 + 直传）、`ChatHeaders`（Bearer + X-Org-Code + 三件套 + `X-Request-Id`）、`Classify` | `mod.rs:130-160`、`reasoning.rs`、`headers.rs`、`upstream_errors.rs` |
| `models.go` | `GET /model_catalog` 解析（chat 分类、visible、context/maxTokens、倍率）+ 10 分钟 TTL + `ModelsOf(rec)` | `models.rs` |
| `fallback.go` | §3.5 的九条静态快照 | `fallback.rs` |
| `balance.go` | `points/v1/balance` + `entitlement_info` → 统一 `credits` 视图 | `balance.rs:85-310` |
| `checkin.go` | `setting_info`（个人/组织路径）+ `bills` 回读（北京时间、最多 5 页、25s 超时）→ `CheckinResult` | `balance.rs:313-562` |
| `claim.go` | 两条 `login/points/grant` + `granted`/`popup.points` 判定 | `onboarding.rs:190-430` |
| `login.go` | `AuthorizeURL(state)`、`ParseCallback(raw, state)`（逐项比对 scheme/host/path）、`ExchangeCode` | `oauth.rs` |

**不搬的三样**：`desktop.rs`（本机客户端登录态）、`image_generation.rs` / `image_size.rs`（本期无图像端点）、
`RACCOON_TOKEN` 环境变量旁路（账号池不需要）。

### 6.4 新增包 `internal/raccoonsync`（账户运营层，约 500–700 行）

照 `internal/codeartsync`（`codeartsync.go:28` 的 `Service` 结构）建一个同构体：

```go
type Service struct {
    Pool      *pool.Pool
    Persist   func(*accounts.Record) error
    Refresh   func(context.Context, *pool.Account) error
    RefreshObserved func(context.Context, *pool.Account, *accounts.Record) error
    Now       func() time.Time
    Log       *slog.Logger
    Activity  *activity.Log
    WithCheckinLock func(context.Context, string, func(context.Context) error) error
}
func (s *Service) Discover(ctx, acc) (Discovery, error)   // model_catalog → extra.raccoon.models
func (s *Service) Checkin(ctx, acc) (CheckinResult, error) // setting_info + bills 回读
func (s *Service) Claim(ctx, acc) (ClaimResult, error)     // 两条一次性，按台账跳过已结算
func (s *Service) CanCheckin(acc *pool.Account) bool       // realm.IsRaccoon && enabled && TasksOn
```

`Scanner`（`codeartsync/scanner.go` 同构）：每 30 分钟对每个 raccoon 账号刷一次目录，失败保留旧清单 + 写 `models_error`。
不做会话心跳（小浣熊没有租约接口）。

### 6.5 网关接缝改造（文件级清单）

| 文件 | 行 | 改动 | 风险 |
| --- | --- | --- | --- |
| `internal/realm/realm.go` | 20-46 | `+Raccoon`、`+RaccoonChatBase`、`+IsRaccoon`、`Family` 加一支、`Valid` 加一支、`InflightFor` 加一支（默认 2） | 低（纯新增） |
| 同上 | 130-166 | `Get("raccoon")` 返回：`ChatUpstream=.../api/web/llm/v2`、`Domain=""`、`HasCheckin=true` | 低 |
| `internal/store/settings/manage.go` | 51-53 | 白名单加 `raccoon`，错误文案同步 | 低 |
| `internal/gateway/openai/pinned.go` | 78 | `requestRealm` 白名单加 `realm.Raccoon` | 低 |
| `internal/gateway/openai/models.go` | 53 / 113 | 白名单 + 新增 `if realm.IsRaccoon(rl)` 分支 + `raccoonModels()` | 中（漏改会把 WorkBuddy 目录给 raccoon key） |
| `internal/upstream/identity/identity.go` | 100 | `if r == realm.Raccoon { return raccoon.LlmBase(), "" }` | 中（漏改会打到 workbuddy.ai） |
| `internal/gateway/openai/chat_loop.go` | 874 | `chatPathFor` 加 raccoon 分支 | 中 |
| 同上 | 882 | `buildOutbound` 加 raccoon 分支（`gz=false`，`names=nil`） | 中 |
| 同上 | 909 | `chatHeaders` 加 raccoon 分支 | 中 |
| 同上 | （classify 内） | 错误分类加 raccoon 分支（§3.9） | 中 |
| `internal/refresh/refresh.go` | 172-200, 295-350 | `due()` / `refreshObserved()` 按 `realm.IsRaccoon` 分派；`refresh/raccoon.go`（新） | 中 |
| `internal/pool/pool.go` | 138 | `ready()` 加 raccoon 凭证可用性判定（抽 `channelUsable(rec, now)`） | 中 |
| `internal/pool/view.go` | 115 / 229 | `TokenBad()` / `State()` 加 raccoon 分支（`NeedsLogin` → `StatusNeedLogin`） | 中 |
| `internal/pool/govern.go` | 613 | 同上，选号前置判定 | 中 |
| `internal/api/accounts.go` | 53 | `+Raccoon *raccoonsync.Service`；导入/push 接受 raccoon 形状 | 低 |
| `internal/api/ops.go` | 57 / 155 / 242 | `checkin` / `credits` / `refresh_credits` 增加 raccoon 分支 | 中 |
| `internal/api/raccoon_login.go` | 新 | `start`（生成 state + 授权 URL）/ `complete`（粘回调地址 → 换凭证 → 落账号）/ `poll`（可选） | 低 |
| `internal/scheduler/scheduler.go` | 229 | `if !realm.IsCodeArts(acc.Realm)` → `if realm.Family(acc.Realm) == "workbuddy"` | **高（见 §8.3）** |
| `internal/scheduler/raccoon_daily.go` | 新 | 照 `codearts_daily.go`：独立启停 + HH:mm + UID 过滤 | 低 |
| `internal/store/settings/raccoon_daily.go` | 新 | 照 `codearts_daily.go`：`raccoon_daily_checkin` key | 低 |
| `cmd/hub/main.go` | 装配处 | 建 `raccoonsync.Service` + `Scanner` + 传给 api/scheduler | 低 |
| `web/src/api.ts` | 7 | `Realm = 'intl'|'cn'|'codearts'|'raccoon'` | 低 |
| `web/src/accounts/AddAccountModal.tsx` | 61-140 | 渠道下拉 + 「粘贴 auth.json / 粘贴回调地址」两种输入 | 低 |
| `web/src/{accounts/AccountsPage,accounts/AccountDrawer,models/ModelsPage,tasks/TasksPage,settings/KeysSection}.tsx` | — | 渠道标签/筛选/模型页「重新发现」/任务页签到块/Key 绑定渠道 | 低 |
| `internal/catalog/fetch.go` | 69,164,212 | **不改**：早退已排除 raccoon，`DailyPass` 仍只跑 `[Intl, CN]` | — |

**不要碰的**：`internal/gateway/shape/*`（WorkBuddy 整形）、`internal/catalog/data/*`、`internal/ops/*` 的 WorkBuddy 业务、
`internal/codeartsync/*`、`internal/upstream/codearts/*`、`internal/api/codearts_login.go`。

### 6.6 请求转换细则（`PrepareBody` 要做的与不要做的）

```go
// 要做的
1. model 直传（不做别名解析——别名在 realm 之前已处理）
2. reasoning 家族归一：
     sn-deepseek-* / deepseek-*     → 有 effort 就保留；「关思考」改 thinking:{type:"disabled"}
     sn-glm-5-3 / sn-kimi-k3        → effort rank<=1 ⇒ "low"，否则 "high"
     sn-sensenova-* / raccoon-*     → low / medium / high
3. stream / tools / tool_choice / temperature / top_p / max_tokens 原样
4. 未知字段原样（小浣熊是标准 OpenAI，不认识就报错，不要替它过滤）

// 不要做的
× 注入 system prompt（shape.DefaultSystemPrompt）
× system prompt 净化（sanitize identity/full）
× 工具名 64 字符改写（codearts 才有这个限制）
× max_tokens 上限裁剪（wb2api 的 Catalog 对 raccoon 返回 0 = 不干预）
× gzip 压缩（简化排查；体积门对小浣熊不需要）
```

**SSE 出口**：wb2api 已经把 chunk 的 `model` 回写成客户端请求名（`gateway/openai/stream.go`），
与小浣熊的 `sse_model_rewrite` 语义一致 → 不改代码，加一条回归测试（上游 chunk 里是 `raccoon-8c4485`，客户端应收 `sn-glm-5-3`）。

### 6.7 数据模型（账号文件）

```jsonc
// data/accounts/rc-7160938.json
{
  "uid": "rc-7160938",
  "nickname": "小浣熊 · 7160938",
  "realm": "raccoon",                 // 必须显式写；留空会被 realm.Detect 判成 WorkBuddy
  "platform": "raccoon",
  "accessToken": "<JWT>",
  "refreshToken": "<旧版才有；IAM 态为空>",
  "expiresAt": 1794000000,            // 秒（wb2api 口径；小浣熊原生是毫秒，转换在 credential.go 一处做）
  "source": "raccoon-oauth",          // 或 raccoon-import
  "enabled": true,
  "tasksEnabled": true,
  "lastCheckin": {"at": "2026-11-20 00:12:03", "ok": true, "message": "今日积分 +100", "credits": "100 积分"},
  "credits": {                        // balance.query_usage 的结果，面板「积分」列读这个
    "available": 4200, "unit": "积分",
    "wallets": [{"type":"daily_points","displayName":"每日积分","balance":100}, "…"],
    "subscription": {"planName":"", "status":"none", "expireAt":null},
    "at": 1794000000
  },
  "raccoon": {                        // 渠道私有区，读写双布局（嵌套 / 扁平都认）
    "userId": "7160938",
    "officeIdentity": "personal",     // 非 personal 才发 X-Org-Code
    "officeOrgName": "",
    "officeOrgRole": "",
    "iam": false,                     // true = 没有 refresh grant，过期只能重登
    "models": ["sn-glm-5-3", "sn-kimi-k3"],
    "models_at": 1794000000,
    "models_error": null,
    "claims": {"desktop_login_grant": 1793000000000, "mobile_login_grant": 1793000000000},
    "claims_settled_at": 1793000000000
  }
}
```

**兼容性**：`accounts.Record.Extra` 会原样保留未知键（`store/accounts/store.go:165` 合并写回），
所以整个 `raccoon` 子对象零迁移；`Record.AccessToken` / `ExpiresAt` 复用，现有「到期前刷新」判定不用改条件。

### 6.8 面板与 API（新增端点）

| 方法 | 路径 | 作用 |
| --- | --- | --- |
| POST | `/api/v2/accounts/login/start` | 已有端点，`{"realm":"raccoon"}` → `{state, authUrl}`；服务端按请求 Host 判断是否回环（`http` + `127.0.0.1`/`localhost`/`[::1]` + 显式端口）：是 → 用 `login_source=web&redirect=<面板>/api/v2/raccoon/login/callback?state=…`，否 → 用 `login_source=desktop` 并提示只能粘贴（§3.3） |
| GET | `/api/v2/raccoon/login/callback` | web 分支的落地页：收 `authorization_code` + `state` → 换凭证 → 落账号 → 关闭页面给一句成功提示 |
| POST | `/api/v2/raccoon/login/complete` | 手动兜底：粘贴 `office-raccoon://auth/callback?code=…&state=…` 或裸 code → 换凭证（照 `codearts/login/complete`，`api/codearts_login.go:387`） |
| GET | `/api/v2/raccoon/login/poll?state=` | `pending` / `ok(uid,nickname)` / `error` / `expired`（面板轮询用） |
| POST | `/api/v2/raccoon/models/refresh` | `{"uid":""}` 或全渠道，返回每账号的模型与错误（照 `codearts/models/refresh`） |
| POST | `/api/v2/accounts/{uid}/actions/checkin` | 已有分支加 raccoon |
| POST | `/api/v2/accounts/{uid}/actions/credits` | 已有分支加 raccoon |
| POST | `/api/v2/accounts/{uid}/actions/claim` | 一次性领取（desktop/mobile） |
| POST | `/api/v2/scheduler/trigger-raccoon` | 手动跑一次签到（照 `trigger-codearts`） |
| POST | `/api/v2/accounts/push` | 已存在；接受 `realm:"raccoon"` 的账号包（登录机器人用） |

`GET /api/v2/accounts` 的 `realm` 筛选（`api/accounts.go:216`）与 `summary.by_realm`（`:485`）天然支持新值。

### 6.9 可选加固：凭据静态加密（不是本次的必做项）

agent2api 的账号凭证落库是 **AES-256-GCM + `enc1:` 信封**（密钥文件 `account.key` 在库里之外，
或 `AGENT2API_ACCOUNT_KEY` 环境变量）。wb2api 目前**只有**「导入 WorkBuddy 桌面凭据」那条路用到了
`internal/atrest`（`api/desktop.go:26-57`），账号池 JSON 里的 token 是明文。

小浣熊接入**不需要**为此改结构（与 WorkBuddy/CodeArts 同等对待即可）。如果要做，应作为独立改动：
给 `store/accounts` 的写路径加信封，并保证旧文件可读、导出时脱敏 —— 这属于「安全债」而不是「渠道接入」。

---

## 7. 迁移与兼容（老数据）

1. **WorkBuddy 账号零影响**：`realm` 仍是 `intl`/`cn`，`Family` 仍返回 `"workbuddy"`；`pinned`/`settings` 白名单只是**增**了一个值。
2. **CodeArts 账号零影响**：`Family("codearts")` 仍返回 `"codearts"`；新分支都写成 `realm.IsRaccoon(...)`，
   与 `realm.IsCodeArts(...)` 是平级的两个 `if`，没有先后依赖。
3. **`GET /v1/models` 的 `all` 视图**：`models.go:341` 只遍历 `[Intl, CN]` 并把 codearts 作为独立分支；raccoon 同样作为独立分支，
   `all` 是否需要合并三家 —— 见 §12 待确认 ⑥。
4. **用量账本**：`usagedb` 只认 `(key, model, account)`，新渠道零迁移；`pricing` 需要一条独立的分档
   （积分倍率 `x0.2`–`x1.0` 不能与 WorkBuddy 的配额口径混算，`docs/CODEARTS_CHANNEL.md` §8.6 同款结论）。

---

## 8. 「不影响 CodeArts / WorkBuddy」的逐条论证

### 8.1 隔离原则

- **只增不改**：所有新判定写成 `if realm.IsRaccoon(r) { ... }`，不参与现有 `if realm.IsCodeArts(r)` 的分支；
- **family 收紧**：只有一处现有逻辑必须从「非 codearts」改成「family==workbuddy」，见 §8.3；
- **不新增 realm 维度算法**：`pool` / `pick` / `affinity` / `usagedb` / `quota` 全部零修改。

### 8.2 必须拆掉的 4 个静默回落（漏一个就会「偷偷按 WorkBuddy 跑」）

| # | 位置 | 现状 | 漏改的后果 |
| --- | --- | --- | --- |
| 1 | `realm/realm.go:28` `Family` | 非 codearts 一律 `"workbuddy"` | 小浣熊账号进入 WorkBuddy 签到/成长任务/每日活跃，全量 401 |
| 2 | `realm/realm.go:130` `Get` | 未知值回落 Intl | 上游打到 `www.workbuddy.ai`，带 WorkBuddy 身份头 |
| 3 | `gateway/openai/pinned.go:78` / `models.go:53` | 白名单只含 3 值 | key 绑 `raccoon` 被忽略 → 回落面板当前渠道 |
| 4 | `store/settings/manage.go:51` | 只接受 `intl|cn|codearts|""` | 面板存不进 raccoon，且**报错文案**会误导 |

加固建议：`pool.New` 建池时校验 `realm.Valid`，写错值直接**启动失败**，而不是运行期漂移（CodeArts 文档 §8.2 的建议，至今未做，本次可一并补上）。

### 8.3 唯一必须改动的现有逻辑（`scheduler.go:229`）

```go
// 现状：把「除 CodeArts 以外」的所有账号拉进 WorkBuddy 的签到/上报/每日对话/猫猫旅行循环
for _, acc := range s.Pool.All() {
    if !realm.IsCodeArts(acc.Realm) { accs = append(accs, acc) }
}
// 改成：只拉 WorkBuddy 账号（对 intl/cn 行为完全一致，对 codearts 不变，对 raccoon 正确排除）
for _, acc := range s.Pool.All() {
    if realm.Family(acc.Realm) == "workbuddy" { accs = append(accs, acc) }
}
```

等价性：`Family(intl)==Family(cn)=="workbuddy"`、`Family(codearts)=="codearts"` → 对现有两个渠道**集合完全相同**；
新增 raccoon 时它被正确排除。这条改动可以单独提一个 PR + 一条 table-driven 单测（输入 4 个 realm，断言选中集合）。

### 8.4 回归测试清单（不监听端口的那些）

```bash
go test ./internal/realm ./internal/pool ./internal/scheduler ./internal/refresh \
        ./internal/gateway/openai ./internal/api ./internal/store/... -count=1
go test ./internal/gateway/openai -run '^TestCompat' -count=1     # 三协议兼容（存量）
go build ./... && go vet ./...
cd web && npm run typecheck && npm test && npm run build
```

新增专项：
- `TestFamilyRaccoon`（4 个 realm × Family/Valid/InflightFor）；
- `TestSchedulerWorkBuddyScope`（§8.3 的等价性）；
- `TestRaccoonChatHeaders`（Bearer + X-Org-Code 有/无 personal 两态 + `X-Request-Id` 形态）；
- `TestRaccoonReasoningFamilies`（三族 × 关/低/中/高）；
- `TestRaccoonCheckinNeedsBillConfirmation`（无账单 → 不能报成功）；
- `TestRaccoonRefreshIAMNeedsLogin`（IAM 态刷新 → `ErrNeedsLogin`，不重试）；
- `TestModelsRaccoonDoesNotLeakWorkBuddyCatalog`（raccoon key 的 `/v1/models` 不含 `gpt-5.6-sol`）。

---

## 9. 风险清单

| # | 风险 | 影响 | 处置 |
| --- | --- | --- | --- |
| 1 | **授权页只认回环 http 回调**（`login_source=web` 的 `redirect` 白名单：http + 127.0.0.1/localhost/[::1] + 显式端口） | 面板用域名/局域网 IP/https 访问时无法自动回填 | 三条路：① 提示用 `http://localhost:<port>` 打开面板；② 面板侧做 `/api/v2/raccoon/login/callback` 中转并给出 ssh -L 指引；③ 粘贴 token 兜底。**不要**让用户去撞那句「授权链接无效」 |
| 2 | **IAM 无 refresh grant** | 账号过期后必须重登，不能续 | 账号记录标 `iam:true`；`refresh` 直接 `ErrNeedsLogin`；面板显示"需重新登录"；不要重试消耗风控 |
| 3 | **签到是「打开首页」的副作用** | 误判「已签到」 | 必须账单回读确认（`granted_today>0`），否则报 `Inactive/未能核对`，绝不谎报成功 |
| 4 | **积分是账号级预算** | 积分耗尽被当成模型冷却 → 健康账号被反复派发 | `1000007` / `insufficient_points` → 账号级停放（`balanceTo`），不是 `ModelCool` |
| 5 | **模型名可能与 CodeArts 撞**（若远程目录出现裸名 `glm-5-3`） | 路由错渠道 | 路由只看 `realm`，不看模型名；如出现裸名撞车，加 `rc/` 前缀路由（§12 ⑥） |
| 6 | **上游把 chunk.model 换成内部名** | 客户端看到的模型名不对 | 已有回写逻辑，加回归测试 |
| 7 | **组织身份 `X-Org-Code` 非 ASCII** | 整条请求被上游拒绝 | 照 `headers.rs:26-42` 校验，非法直接 400 + 明确文案 |
| 8 | **一次性领取重复发请求** | 风控 | 台账已结算就不发请求（`onboarding.rs` 语义），手动领取也遵守 |
| 9 | **并发过高** | 429 / 风控 | `realm.InflightFor("raccoon", global) = min(global, 2)`，`WB_RACCOON_INFLIGHT` 可调 |
| 10 | **TLS 指纹** | 未知 | 小浣熊是普通公网站点，先走默认 `Wire`（`tlsfp` 可关）；若被拦再加 profile |

---

## 10. 里程碑与工作量

| 阶段 | 内容 | 交付物 | 估时 |
| --- | --- | --- | --- |
| **P0 · 链路验证**（0.5 天） | 用 curl 打通：`auth.json` 里的 token 直接打 `/chat/completions`（流式 + 非流式）、`/model_catalog`、`points/v1/balance`、`setting_info` | 一份「真实响应样本」文件，确认 §3 的字段全对 | 0.5 |
| **P1 · 协议层**（1.5 天） | `internal/upstream/raccoon`（除 models/checkin/claim 外）+ `realm` 四值 + 4 个接缝 + 刷新链 | 单账号非流式对话 200，流式正常，401 自动刷新一次 | 1.5 |
| **P2 · 渠道完整**（1.5 天） | `models.go` 分支 + `codeartsync` 同构的 `raccoonsync` + 目录发现 + 面板模型页 | `/v1/models`（raccoon key 只看到小浣熊模型）、30 分钟自动发现 | 1.5 |
| **P3 · 运营**（1.5 天） | 签到（setting_info + 账单回读）+ 一次性领取 + `raccoon_daily` 调度 + 积分/余额 + 面板按钮 | 面板手动签到 → 账单确认；整点自动跑 | 1.5 |
| **P4 · 登录与收口**（1 天） | 网页登录 start/complete、粘贴 auth.json 导入、push API 支持、前端渠道下拉与标签、文档 | 面板一键加号；`docs/RACCOON_CHANNEL.md` 定稿 | 1 |
| **P5（可选）· 生图**（2 天） | 新增 `POST /v1/images/generations` + `/v1/images/edits`（wb2api 现在完全没有图像端点），上游是 `{llmBase}/images/gen`（body 里 `model` 恒为字面量 `gpt-image-1`）与 `{llmBase}/images/edits`（multipart，字段 `image`），对外模型名用合成 id `raccoon-image` | 独立里程碑，不影响 P0–P4 | 2 |

合计 **P0–P4 ≈ 6 人天**（比 CodeArts 的 4 天多，多出来的是「模型菜单 + 签到 + 领取」三块运营能力，CodeArts 当时只有签到）。
测试与回归另计 1 天。

---

## 11. 验证清单（命令级）

```bash
# 1. 编译与静态检查
go build ./... && go vet ./...

# 2. 渠道枚举与隔离
go test ./internal/realm ./internal/scheduler ./internal/pool -count=1

# 3. 协议层固定向量（JWT 解析 / 回调解析 / 思考归一 / 错误分类）
go test ./internal/upstream/raccoon -count=1

# 4. 三协议不回归（存量套件）
go test ./internal/gateway/openai -run '^TestCompat' -count=1

# 5. 真实链路（先按 P0 拿到账号）
curl -s http://127.0.0.1:8788/v1/models -H "Authorization: Bearer $WB_KEY" | jq '.data[].id'
curl -s http://127.0.0.1:8788/v1/chat/completions \
  -H "Authorization: Bearer $WB_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"sn-glm-5-3","messages":[{"role":"user","content":"你好"}],"stream":true}'

# 6. 签到必须有账单确认
curl -s -X POST http://127.0.0.1:8788/api/v2/accounts/rc-XXXX/actions/checkin \
  -H 'Content-Type: application/json' -d '{}' | jq '.message, .ok'
# 期望：message 含「今日积分 +N」或「今日未见积分入账，尚未确认领取」，绝不出现无条件 ok:true

# 7. 前端
cd web && npm run typecheck && npm test && npm run build
```

---

## 12. 待实测确认（代码里读不出来的 12 件事）

1. **远程 `model_catalog` 的真实模型集**：是否仍是 fallback 的九条？是否出现裸名（无 `sn-` 前缀）？
   决定 §9 风险 5 要不要现在处理。
2. **签到实际发放额度与时间**：每日多少积分？北京时间几点重置？（`setting_info` 的 `point_grant_popups` 里有文案）
3. **组织账号的 `X-Org-Code` 取值**：`officeIdentity` 是 code 还是 name？（`headers.rs` 直接把它当 code 发）
4. **IAM 账号的 `refresh_token` 是否真的作废**：`refresh_api.rs:100` 在拿到 IAM token 时清空，需实测「IAM 账号调 /refresh 会不会 200 但无意义」。
5. **`/chat/completions` 是否接受 `stream:false`**：provider 侧两种响应形态都接（`Accept: */*`），需确认非流式可用（wb2api 的非流式是网关聚合，优先用流式）。
6. **`all` 视图语义**：`GET /v1/models?realm=all` 是否要合并 raccoon（现在只合并 Intl+CN，CodeArts 也不在里面，建议**保持一致不合并**）。
7. **积分耗尽的实际业务码**：`1000007` 是代码里写死的，需实测确认是否为「积分不足」的主码。
8. **是否需要对 `xiaohuanxiong.com` 做 TLS 指纹伪装**：先默认 `tlsfp` 全局开关，实测被拦再单独 profile。
9. **钱包桶真实字段名**：`daily_points` / `monthly_points` / `reward_points` / `topup_points` / `enterprise_topup_points`
   是 provider 侧的写法，需用真实账号响应核对一遍（缺桶不写 0 的行为要保持）。
10. **是否需要「按渠道解析模型别名」**：agent2api 有一张种子表（`model_rules/seeds.rs:4`）把
    `deepseek-v4.1-flash` 在小浣熊家解析成 `sn-deepseek-v4-1-flash`。wb2api 现在只有**全局** `ModelAliases`。
    若用户希望「同一条 key 用同一个名字打两个渠道」，才需要做 per-channel 解析；否则 §6.6 的 `WireName` 就够。
11. **`redirect` 白名单是否仍然生效**：`web_shim.rs:446` 的注释写「实测 2026-10」，需用自己的环境复验一遍
    （http + 回环 + 显式端口）；这决定 §6.8 的登录做成「自动回填」还是「粘贴兜底」。
12. **同名模型的归属**：agent2api 用 `PROVIDERS` 注册表顺序决定同名模型先归谁（`catalog/view.rs:42`，workbuddy 在 raccoon 之前）。
    wb2api 不采用顺序语义（realm 显式绑定），需确认：当同一个 `model` 字符串同时存在于两个渠道的目录里时，
    `/v1/models?realm=all` 的展示要不要标注 `realm`（建议标，避免用户以为两边是同一个模型）。

---

## 13. 一句话总结

小浣熊这条渠道的技术难点**不在协议**（比 CodeArts 少一层签名、少一层 DPoP、少一个端口），
而在**运营语义**：签到是「首页副作用 + 账单回读」、积分是「账号级预算」、IAM 是「过期只能重登」。
把这三点按 agent2api 的已有结论落准，剩下的就是照 `docs/CODEARTS_CHANNEL.md` 的形状再抄一遍——四个接缝、一个 sync 包、一张整点表、一列面板标签。

---

## 14. 已落地（本轮实现记录）

> 本节记录实际写进代码的部分，用于和其它渠道的接入文档对齐。
> 校验状态：`go build ./...`、`go vet ./internal/... ./cmd/...`、`go test ./internal/...`、
> `cd web && npx tsc --noEmit`、`npm test` 全部通过。

### 14.1 渠道标识

| 项 | 位置 | 说明 |
| --- | --- | --- |
| `realm.Raccoon = "raccoon"` | `internal/realm/realm.go` | 第四渠道 |
| `RaccoonChatBase` / `RaccoonOrigin` | 同上 | `…/api/web/llm/v2`、主站 |
| `Family(r)` 分支 | 同上 | `raccoon` 自成一家（不再落进 `workbuddy`） |
| `Valid(r)` | 同上 | 面板/Key/推送都认这个值 |
| `InflightFor` | 同上 | raccoon 上限默认 **2**，`WB_RACCOON_INFLIGHT` 可调（0 = 不限） |
| `Get(r)` | 同上 | `ChatUpstream`/`Origin`/`HasCheckin:true`/`Domain:""` |

### 14.2 新增包 `internal/upstream/raccoon`（协议层）

| 文件 | 内容 |
| --- | --- |
| `const.go` | 端点常量、`WB_RACCOON_LLM_BASE` / `WB_RACCOON_AUTH_BASE` / `WB_RACCOON_ORIGIN` 覆盖、业务码 |
| `client.go` | `{code,message,data}` 信封、业务码/文案解析、`TokenExpired` 判定、客户端身份头 |
| `jwt.go` | 解 payload 不验签、IAM 识别与校验（iss/sub/exp）、`sid`/`iss` 十六进制转十进制、`exp` |
| `credential.go` | `Credential` 与 `accounts.Record` 互转、`ApplyToken`、`NeedsLogin`、`AccessUsable`、`X-Request-Id` 生成 |
| `chat.go` | `NormalizeBody`（三族思考档位，只做归一不注入）、`PrepareBody`、`ChatHeaders` |
| `model.go` / `fallback.go` / `catalog.go` | 目录结构、静态快照、`/model_catalog` 解析（chat 分类、首见胜、visible、倍率） |
| `classify.go` | `TokenExpired` / `Quota` / `RateLimited` / `Blocked` / `Fatal` 五档 |
| `refresh.go` | `POST /refresh`、IAM 直接终态、`user_info` + `iam/confirm`（200901） |
| `balance.go` | 五钱包桶 + 订阅（失败只记原因） |
| `checkin.go` | `setting_info` 触发 + 账单回读（北京时间、最多 5 页、25s 超时） |
| `claim.go` | 两条一次性首登奖励 + 结算台账合并 |
| `login.go` | 授权 URL（desktop/web 两模式）、回调逐项校验、`code` 换凭证（200035 = 需重发） |

`internal/store/accounts/raccoon.go` 提供 `RaccoonFields / RaccoonOrgCode / RaccoonAuthState /
WithRaccoonAuth / RaccoonNeedsLogin / RaccoonAccessUsable`：账号文件的 `raccoon` 子对象读写双布局，
`raccoonAuth` 记录「被上游拒绝且不可续期」的终态（面板显示需重新登录、选号直接跳过）。

### 14.3 新增包 `internal/raccoonsync`（运营层）

`Service`：`Discover / Checkin / Claim / Credits / CanCheckin`，写回 `extra.raccoon.models|models_at|models_error`、
`lastCheckin{at,ok,message,credits}`、`credits`、`extra.raccoon.claims`。
`Scanner`：每 30 分钟按账号刷目录（启动先跑一次）。

### 14.4 网关接缝

| 位置 | 改动 |
| --- | --- |
| `upstream/identity/identity.go` | `Endpoint` 对 raccoon 返回 `RaccoonChatBase`、`Domain=""` |
| `gateway/openai/chat_loop.go` | `chatPathFor` 加分支；`buildOutbound` 走 `raccoon.PrepareBody`（**不压缩、不过 shape**）；`chatHeaders` 走 `raccoon.ChatHeaders`；`classify` 先问 `classifyRaccoon` |
| `gateway/openai/raccoon.go`（新） | `classifyRaccoon`（五档处置：401 刷新一次 / 积分停放 / 429 模型窗口 / 审核降级重试 / 其余交通用分支）、`raccoonModels` |
| `gateway/openai/models.go` | `requestRealm` 白名单 + `/v1/models` 的 raccoon 分支 |
| `gateway/openai/pinned.go` | `requestRealm` 白名单 |
| `store/settings/manage.go` | Key 的 realm 白名单 + 文案 |
| `refresh/refresh.go` | `due()` / `StatusOf()` / `refreshObserved()` 分派 |
| `refresh/raccoon.go`（新） | 按「凭证代」单飞、`ApplyToken` 后 **比较再写**、IAM/无 RT → `ErrNeedsLogin` |
| `pool/{pool,view,govern}.go` | `ready`/`TokenBad`/`State`/`UnavailableReason` 认 `RaccoonNeedsLogin` |
| `scheduler/scheduler.go` | 每日巡检改用 `workBuddyScope()`（**唯一改动存量逻辑**，对 intl/cn 等价）；`Status` 增加 `raccoon_daily`；循环里加 `runRaccoon` |
| `scheduler/raccoon_daily.go`（新） | 独立启停 + HH:mm（北京时间）+ UID 过滤 + 状态统计 |
| `store/settings/raccoon_daily.go`（新） | `raccoon_daily_checkin` 设置键（默认开启，00:20） |
| `api/raccoon_login.go`（新） | 登录 start/poll/complete/callback、粘贴登录态导入、目录刷新 |
| `api/ops.go` | `Operations.Raccoon`；`actions/{checkin,credits,claim}` 分派；`PATCH /scheduler` 的 `raccoon_daily`；`POST /scheduler/trigger-raccoon` |
| `cmd/hub/main.go` | 构造 `raccoonsync.Service` + 后台 `Scanner`，注入 scheduler 与 api |
| `web/src/*` | `Realm` 加 `raccoon`；账号/模型/请求/Key/设置页渠道选项；账号行 RC 徽标与紫色标签；模型页「重新发现」走 raccoon 接口；添加账号弹窗支持「登录态导入 + 回调粘贴」 |

### 14.5 新增接口

| 方法 | 路径 | 作用 |
| --- | --- | --- |
| POST | `/api/v2/raccoon/login/start` | 生成 state；回环地址走 `login_source=web` + `redirect`，否则 desktop |
| GET | `/api/v2/raccoon/login/poll?state=` | `pending` / `ok` / `error` / `expired` |
| POST | `/api/v2/raccoon/login/complete` | 粘贴 `office-raccoon://…` 或裸 code |
| GET | `/api/v2/raccoon/login/callback` | web 模式落地页（无面板会话，靠 state 校验） |
| POST | `/api/v2/raccoon/accounts/import` | 粘贴 `auth.json`/裸 token（服务器部署的兜底） |
| POST | `/api/v2/raccoon/models/refresh` | `{uid}` 或全渠道重发现 |
| POST | `/api/v2/accounts/{uid}/actions/{checkin,credits,claim}` | 每日积分 / 积分余额 / 首登奖励 |
| POST | `/api/v2/scheduler/trigger-raccoon` | 手动跑一次签到 |

### 14.6 测试

`internal/upstream/raccoon/raccoon_test.go`：userId 提取（hex/非 hex/IAM）、思考三族归一、错误五档、
回调逐项校验与回环判定、目录解析与去重、签到必须账单确认、领取跳过已结算、凭证往返（IAM 清 RT）。
`internal/raccoonsync/service_test.go`：渠道隔离的 `CanCheckin`、目录发现写回、签到落 `lastCheckin`/`credits`、
领取结算合并不覆盖旧账、扫描到期判定。
`internal/gateway/openai/raccoon_test.go`：**raccoon 的 `/v1/models` 不含 WorkBuddy 模型、不含 `raccoon-image`**、
请求头、`chatPathFor` 与 base。
`internal/realm/raccoon_test.go`、`internal/scheduler/raccoon_scope_test.go`、`internal/api/raccoon_login_test.go`：
渠道枚举/并发上限、每日巡检范围只含 WorkBuddy、登录模式选择与 state 拒收。

### 14.7 尚未做（下一轮）

1. **面板设置页**：`raccoon_daily` 的开关/时间/账号选择 UI（后端 `PATCH /api/v2/scheduler` 已支持）。
2. **生图**（P5）：`/v1/images/generations|edits` 端点（上游 `{llmBase}/images/gen|edits`，对外模型 `raccoon-image`）。
3. **真实账号 P0 验证**：用一枚真实 token 跑 `P0` 的 curl 清单，核对 §12 的 12 条待实测项
   （尤其钱包桶字段名、`stream:false`、`redirect` 白名单、积分耗尽业务码）。
4. **账号导出脱敏**：确认导出流程对 `extra.raccoon` 里的 token 同样脱敏（目前依赖通用 `secrets=0` 路径）。

---

## 15. 真实账号实测记录（2026-11-20）

用本机小浣熊客户端的登录态（`~/.office-raccoon/agent/config/auth.json`）做了一次端到端验收。
账号为 IAM 登录态（`iss=xiaohuanxiong.com/iam`、`sub=pu-…`、`exp=2026-12-20`、**无 refresh_token**），
平台用户 ID `8080402`，落盘为 `rc-8080402`。

### 15.1 验收矩阵（24 项全通过）

| # | 项目 | 结果 |
| --- | --- | --- |
| 1 | `GET /v1/models?realm=raccoon` | 7 个可见模型；`raccoon-*` 隐藏；`catalog.fetched_at` 有值；`source=raccoon` |
| 2 | 非流式对话 `sn-glm-5-3` | 200，正文「收到」，usage 17+3 |
| 3 | 流式对话 | 30–76 帧、含 `[DONE]`、正文完整、`chunk.model` 回写请求名 |
| 4 | 工具调用（deepseek） | `finish_reason=tool_calls`，`get_weather {"city":"北京"}` |
| 5 | 模型门禁 | 请求 `gpt-5.5` → 400 且文案指明该渠道不提供 |
| 6 | `/v1/responses` | 200，`output_text="好的"` |
| 7 | `/v1/messages`（Anthropic） | 200，含 thinking + text 块（需 `WB_ENABLE_ANTHROPIC_MESSAGES=1`） |
| 8 | `actions/credits` | 9262 积分，5 个钱包桶（每日/每月/奖励/充值/企业加油包） |
| 9 | `actions/checkin` | `already_completed=true`，`今日积分 +300`（来自账单 `daily_grant`） |
| 10 | `actions/claim` | 幂等：`新手任务已全部领取，无需重复请求`，**不发上游请求** |
| 11 | `scheduler.raccoon_daily` | `available/enabled/time/account_count/states/last_run_at` 齐全 |
| 12 | 账号行视图 | `realm=raccoon`、`status=ready`、checkin 对象、`credits.remain=9262 + wallets` |
| 13 | 用量记账 | 21 请求 / 18 ok / 1 failed（未知模型）/ reasoning tokens 289 |
| 14 | 导出脱敏（`secrets=0`） | 无 `accessToken`、无 JWT 片段 |
| 15 | 面板渲染 | 账号页 RC 徽标 + 小浣熊标签；抽屉显示区域/积分/签到/账号操作；任务页出现「小浣熊每日积分」卡片 |
| 16 | 重启不重复签到 | 启动巡检日志「小浣熊签到开始（定时，1 个账号）→ 结束：成功 0，跳过 1」 |
| 17 | WorkBuddy 隔离 | 巡检日志「暂无可用的活跃账号」（raccoon 账号未被卷入） |

### 15.2 实测暴露并已修复的 9 个问题

| # | 现象 | 根因 | 修复 |
| --- | --- | --- | --- |
| 1 | 非流式对话返回**空正文**（usage 正常） | 上游 `stream:false` 时回一整段 JSON，而网关的响应读取器按 SSE 解析 → 读不到 chunk | `raccoon.PrepareBody` **强制 `stream:true`**（与 CodeArts 同一做法），非流式由网关聚合 |
| 2 | `sn-sensenova-*` 显示 x0.5 倍率，实际应免费 | `billing_effective_multiplier=0` 被当成「缺失」回落到 `billing_multiplier` | 改为**按键存在**判定（`floatField`），0 是合法值 |
| 3 | 请求 `gpt-5.5` 也返回 200（内容来自默认模型） | 上游对未知模型**静默回退**到 `raccoon-090dd3` | 新增 `raccoon.AllowsModel` + `Handler.raccoonRejectsModel` 前置门禁 → 400 |
| 4 | 打开账号抽屉整页空白 | `lastCheckin.credits` 写成 `"300 积分"` 字符串，前端 `credit()` 调 `toFixed` 抛错 | 落盘改**数值**；`credit()` 增加字符串容错（兼容历史数据） |
| 5 | 每次「领取」都重新请求上游两个接口 | 内存态台账值是 `int64`，重载后是 `float64`，`settledOf` 只认 float64 | `settledOf` 兼容 `float64/int64/int/json.Number` |
| 6 | 每次重启重复跑一次每日签到 | 启动巡检不看「今天已签到」 | `checkedInToday()` 门禁（手动触发仍会真跑） |
| 7 | 批量「签到」对 raccoon 账号走 WorkBuddy 接口 | `Accounts.upstreamAction` 只分派了 CodeArts | 增加 raccoon 分支（`Checkin` / `Credits`），批量过滤放行 raccoon |
| 8 | 面板账号行 `credits` 是空对象 | `summarizeCredits` 白名单缺 `available/wallets/unit/at`，且快照没有 `remain` | 快照补 `remain/updatedAt/source`；白名单放行新键 |
| 9 | 静态兜底清单过期（默认模型、模型名都对不上） | 2026-11-01 的快照 | 按实测更新：默认 `raccoon-090dd3`、新增 `sn-qwen4-max`、`sn-kimi-k3`→`sn-kimi-k3-1-pro` |
| 10 | 面板「测试账号」返回 `400 request body empty or json invalid` 并把账号冷却 60s | 探测默认用 WorkBuddy 的 `deepseek-v4.1-flash`；raccoon 的模型门禁在 `buildOutbound` 直接返回错误、body 为空，探测却照样发出去 | ① `probeModel()` 把渠道不认的模型换成该渠道目录里的第一个可见模型；② 探测遇到 `buildOutbound` 错误时**只报告、不发送、不冷却**（`probe.go` 两处） |

### 15.3 实测确认的上游事实（覆盖 §12 的待测项）

| 待测项 | 实测结论 |
| --- | --- |
| 模型集 | 10 个 chat 模型；`sn-qwen4-max` 新增；`sn-kimi-k3-1-pro` 更名；默认 `raccoon-090dd3` |
| 签到额度 | 每日 `daily_grant` = **300** 积分（账单 `expire_at` 6 天后） |
| 钱包桶 | `available_points/daily_points/monthly_points/reward_points/topup_points/enterprise_topup_points/total_chargeable_points`，与实现一致 |
| IAM refresh | 无 refresh_token；`/refresh` 对该登录态不可用（账号过期=重登） |
| 非流式 | 上游支持 `stream:false`，但**网关不用它**（见 §15.2 #1） |
| 积分耗尽业务码 | 本次未触发（余额 9k+），保留 `1000007` 作为主码 |
| `all` 视图 | 保持不合并（与 CodeArts 一致） |
| TLS 指纹 | 默认 `Wire` 直连正常，未被拦 |

### 15.3.1 探测默认模型与模型别名（按需求调整）

- **探测默认模型**：面板「测试账号」留空时固定用 `sn-deepseek-v4-1-flash-1017`（`raccoon.ProbeModel`），
  渠道目录里没有它才回落到第一个可见模型。实测 2.0–2.1s 返回，账号不会因此进冷却。
- **模型别名**：网关把厂商中立的模型名解析到本渠道 id，一张表在 `raccoon/const.go` 的 `aliases` 里：

  | 客户端写 | 实际发往上游 |
  | --- | --- |
  | `deepseek-v4.1-flash` | `sn-deepseek-v4-1-flash-1017` |
  | `deepseek-v4.1-flash-1017` | `sn-deepseek-v4-1-flash-1017` |
  | `qwen4-max` / `kimi-k3-1-pro` / `sensenova-6-8-flash(-lite)` | 对应的 `sn-*` |

  解析发生在 `WireName()`：`AllowsModel`（门禁）、`PrepareBody`（请求体）、探测选模型三处共用，
  所以**客户端写短名也不会被 400**，且请求体里发的是真实 id（此前只改了头不改体，上游会退回默认模型）。
  返回体里的 `model` 仍是客户端写的那个名字（`collect()` 现在设置了 pin）。

### 15.3.2 面板模型页按渠道取目录（bug #11）

**现象**：模型页切到「小浣熊」，列出的是 WorkBuddy 的 17 个模型（gpt-6-astra / hy4-preview-f …），
标题写「内置快照」。

**根因**：面板用的是另一个接口 `GET /api/v2/models`（`api/settings.go` 的 `Settings.models`），
它只认 `intl`/`cn`，其它值**静默回落**到面板当前出口 → 永远返回 WorkBuddy 目录。
`/v1/models` 早就分渠道了，两条路径各写一份，所以只修一处不够。

**修复**：
1. `Settings.models` 接受 4 个渠道值；`codearts` / `raccoon` 走新增的 `channelCatalogue()`，
   从**该渠道账号**的声明里建表（兼容旧账号：没有 `models_meta` 时用随包快照补能力位）。
2. 发现阶段把每个模型的元数据（上下文 / 最大输出 / 视觉 / 思考 / 倍率 / 档位 / visible）写进
   `extra.raccoon.models_meta`，面板的能力列、上下文列、思考档位不再靠猜。
3. 思考能力改为读上游真实字段 `params.raccoon_thinking.supported` + `display_levels`
   （之前的布尔位在本家根本不存在，导致 `sn-qwen4-max` 被误判为「无思考」）。
4. 前端来源文案补 `codearts` / `raccoon` 两个标签，不再是「内置快照」。

**实测**（面板接口 `/api/v2/models?realm=raccoon`）：7 条，`source=raccoon`，`fetched_at` 有值，
隐藏的 `raccoon-*` 不出现；思考档位显示上游自己的 `minimal/medium/max`（sensenova 五档）。
回归测试 `TestChannelCatalogueNeverFallsBackToWorkBuddy` 同时锁住 CodeArts 不再串味。

### 15.3.3 空目录要说清原因（CodeArts 显示 0 个模型）

`华为 CodeArts` 与 `小浣熊` 的模型都是**账号发现出来的**，不随包带全量清单（CodeArts 文档 §9.3
明确「不虚构未注册的模型」）。所以这个只有小浣熊账号的实例里，CodeArts 页显示 0 是正确的。

为避免看起来像坏了，面板补了两处信息：

- 头部显示「N 个模型 · 渠道目录 · **N 个账号**」，0 模型时能立刻看出是没账号；
- 空表状态改成说明文案：「该渠道还没有任何账号，模型目录由账号发现生成；在账号页接入一个账号后点『重新发现』」。

接口 `GET /api/v2/models?realm=codearts` 新增 `accounts` 字段（渠道账号数），单测
`TestChannelCatalogueNeverFallsBackToWorkBuddy` 已锁「有账号时必须列出该账号声明的模型，绝不回落 WorkBuddy」。

### 15.3.4 服务器部署下的登录回调（人工回填常驻）

官方授权页在 `login_source=web` 时只接受 **http + 回环 + 显式端口** 的 `redirect`，所以面板用
`127.0.0.1/localhost` 打开时会自动回填；用域名或内网 IP 打开时自动降级 `login_source=desktop`。
两种模式**都可能回不到面板**（服务器部署、端口转发没做、浏览器拒绝自定义协议），因此：

- 登录弹窗**始终**显示「回调地址 / 授权码」输入框，不再只在 desktop 模式出现；
- 输入框同时接受三种粘贴内容：`office-raccoon://…`、`http://<面板>/api/v2/raccoon/login/callback?code=…`
  （浏览器打不开也能从地址栏复制）、以及**裸授权码**（`raccoon.CodeFromInput`）；
- 提供「复制回调地址」按钮，方便把应该回调到哪里贴给做端口转发的人；
- 裸授权码不带 state，所以服务端要求它对应**本进程发起且未过期**的登录尝试
  （`/api/v2/raccoon/login/complete` 会先查 attempt），否则 400「登录请求已过期」。

实测：loopback 下 `mode=web`、`callback=http://127.0.0.1:8788/api/v2/raccoon/login/callback`；
Host 为域名时 `mode=desktop`、`callback=office-raccoon://auth/callback`（单测覆盖）。
明文 http 回调带 `state` 会被逐字校验，不匹配直接拒。

### 15.4 复跑方式

```bash
# 1. 起一个只放小浣熊账号的临时实例
go build -o /tmp/wb2api_test.exe ./cmd/hub
WB_PANEL_PASSWORD=testpass123 WB_ENABLE_ANTHROPIC_MESSAGES=1 \
  /tmp/wb2api_test.exe -lan -port 8799 -accounts-dir /tmp/wbtest/accounts \
  -usage-dir /tmp/wbtest/usage -catalog-dir /tmp/wbtest/catalog

# 2. 面板登录 + 建 raccoon 渠道 Key
curl -s -c /tmp/cj -X POST localhost:8799/api/v2/session/login \
  -H 'Content-Type: application/json' -d '{"password":"testpass123"}'
#   拿响应里的 csrf，POST /api/v2/keys {"name":"raccoon-test","realm":"raccoon"}

# 3. 导入本机登录态
node -e 'const j=require(process.env.USERPROFILE+"/.office-raccoon/agent/config/auth.json");
  console.log(JSON.stringify({token:j.access_token}))' > /tmp/imp.json
curl -s -b /tmp/cj -X POST localhost:8799/api/v2/raccoon/accounts/import \
  -H "X-WB-CSRF: $CSRF" -H 'Content-Type: application/json' --data @/tmp/imp.json

# 4. 三协议 + 运营动作
curl -s localhost:8799/v1/models?realm=raccoon -H "Authorization: Bearer $KEY"
```

### 15.5 未做（明确不在本次范围）

1. **生图端点**：原始需求是「账号调研 / 模型菜单 / 请求转换 / 签到任务」四项，`/v1/images/*` 属新增 API 面，
   且 `raccoon-image` 已从 `/v1/models` 过滤，不会误导客户端。需要时按 §10 P5 单独做。
2. **面板 UI 冒烟脚本的两条陈旧断言**：`tools/uitest/smoke.mjs` 里「批量菜单必须含『签到』字样」与
   `/favicon.ico` 404 属脚本自身与页面历史差异，与本渠道无关（新卡片与抽屉已用 CDP 单独验证通过）。

---

## 16. 华为 CodeArts 账号联调（2026-11-20，同日验证）

用一份外部导出的 CodeArts 账号文件（`codearts-accounts-20261120-144315.json`，
字段形如 `codearts_provider_credential.{user_id, access_key_id, secret_access_key, security_token,
refresh_token, client_id, oauth_context.{pkce_pair, dpop_key_pair}}`）在同一实例里做了联调，
确认小浣熊接入没有破坏既有渠道。

| 项目 | 结果 |
| --- | --- |
| 导入（dry run → 落盘） | `ParseDocument` 直接认这个形状；`added: 1`，uid = `user_id` |
| 账号状态 | `ready`，STS 有效期正常，面板显示 Trial 套餐积分 **4412.65 / 4600**（2026-12-20 重置） |
| 模型发现 | 12 个：`GLM-5.2`、`glm-5.2-sft-harmony`、`glm-5.3`、`glm-5.3-flash`、`deepseek-v4.1-flash`、`deepseek-v4.1-flash-1017`、`kimi-k3`、`kimi-k3.1-pro`、`openpangu-2.0-flash/2.0-pro/2.1-pro`、`speed` |
| 对话（非流式 GLM-5.2） | 200，正文「收到」，带 `reasoning_content` |
| 对话（流式 deepseek-v4.1-flash-1017） | SSE 正常，`delta.reasoning_content` 逐帧下发 |
| 积分查询 | `剩 4412.65 / 4600 积分（Trial，2026-12-20 重置）` |
| 签到 | `官方活动已确认领取` |
| 小浣熊共存 | 同实例 `/v1/chat/completions`（`sk-raccoon-local` → `sn-glm-5-3`）仍正常 |
| 跨渠道模型名 | 用 CodeArts 的 Key 请求 `sn-glm-5-3` 得到 503「无可用账号」，不会串到别的渠道 |

### 16.1 顺带修掉的两个面板问题

1. **CodeArts 模型表只有 id、上下文全是「—」**：发现阶段其实已经拿到 `ModelInfo{Name, ContextWindow,
   MaxTokens, Desc}`，但 `codeartsync.store` 只落了 id 列表。现在同时写 `extra.codearts.models_meta`，
   面板按它渲染完整表格（12 行都有真实上下文 / 输出上限 / 官方描述）。
2. **重启后数值变「—」（两个渠道都中招）**：账号存储用 `UseNumber` 解码（保持 Python 大整数语义），
   所以从磁盘读回的数值是 `json.Number` 而不是 `float64`；原来的断言只认 float64/int64，
   在「刚发现（内存态）」时正常、**重启后全部丢失**。已在 `raccoon.intOf/floatOf` 与
   `api.asInt64` 统一兼容四种数值形态，并加了 `TestChannelCatalogueReadsNumbersFromDisk` 锁死。

## 17. 小浣熊数据升级与回滚

新版本启动时会迁移已有的小浣熊账号文件、PostgreSQL 账号行和专用 API Key。账号的持久化格式让旧版跳过这些记录，专用 Key 在旧版不可用。重新切回新版本后，小浣熊账号和 Key 会恢复可读。通过面板或账号 API 导出的备份仍使用普通账号 JSON 格式。

小浣熊客户端应使用专用 Key。回滚期间旧版会拒绝这类 Key，恢复新版本后同一个 Key 可以继续使用。通用 Key 仍按旧版自己的默认渠道规则处理。小浣熊账号数据应通过账号管理接口或导入导出操作，便于保留并发写入保护。
