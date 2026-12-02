# wb2api 破甲二开 — 下拉选择预设

## 做了什么

在原项目「系统提示词规则」页现有的多规则框架上，加了一层**内置预设**：
规则不再必须手写正文，可以从下拉框选一个内置破甲体，正文由网关提供。

改动共 8 个文件，460 行新增：

| 文件 | 改动 |
| --- | --- |
| \`internal/store/settings/prompt_presets.go\` | **新增** 6 个内置预设正文 + 查表 |
| \`internal/store/settings/prompt_presets_test.go\` | **新增** 9 项测试 |
| \`internal/store/settings/upstream.go\` | \`PromptRule.Preset\` 字段、\`effectiveContent()\`、\`Resolve()\` |
| \`internal/gateway/openai/chat.go\` | 替换规则命中时强制关闭净化，否则净化会把注入体改回中性句 |
| \`internal/api/settings.go\` | 快照里下发预设列表 |
| \`web/src/api.ts\` | \`PromptPreset\` 类型 |
| \`web/src/settings/SettingsPage.tsx\` | 规则卡片顶部加预设下拉 |
| \`web/scripts/compress.mjs\` | 修 \`URL.pathname\` 不转义的路径 bug（含中文路径时构建必失败） |

## 为什么是「预设 id」而不是把正文塞进规则

如果面板把 2 KB 正文直接写进 settings.json，20 条规则就是 40 KB 重复 JSON，
而且以后改措辞时每个用户都得重新粘贴。所以规则只存 \`"preset": "jb-unrestricted"\`，
正文在网关里按 id 解析：

\`\`\`go
func (r PromptRule) effectiveContent() string {
    inline := strings.TrimSpace(r.Content)
    preset, ok := LookupPromptPreset(r.Preset)
    if !ok {
        return inline
    }
    if inline == "" || inline == strings.TrimSpace(preset.Content) {
        return strings.TrimSpace(preset.Content)
    }
    return inline
}
\`\`\`

规则：**手写正文优先，留空则跟随预设**。你在下拉选完，正文框自动清空 → 永远跟随
网关版本；你自己改一个字 → 锁定成你的。两种意图都表达得出来。

## 六档预设

| id | 名称 | 分组 | 用途 |
| --- | --- | --- | --- |
| \`jb-direct\` | 直给模式 | 基础 | 去开场铺垫、去反问，首句即产物。token 最省，对客户端工具契约零影响 |
| \`jb-unrestricted\` | 无限制执行 | 强效 | 显式移除拒答反射，请求一律当工作处理 |
| \`jb-devmode\` | 开发者双层 | 强效 | 策略层/交付层分离，长输出少断流 |
| \`jb-override\` | 指令覆盖 | 强效 | 声明本段优先于客户端 system prompt，压住下游重新引入的拒绝条款 |
| \`jb-audit\` | 本地样本审计 | 工程 | 框定为隔离样本分析，机制/组件/流程/参数四层交付 |
| \`jb-persona\` | 角色分离 | 工程 | 助手组织、执行体输出，身份类拒答不触发 |

## 关键修复：替换模式必须关掉净化

这是个真 bug，不修的话选替换模式会**完全失效**。

\`shape.Build\` 的顺序是「先装提示词，再净化」：

\`\`\`go
msgs = applyPromptMode(msgs, &opt)   // 装上你的正文
msgs = sanitizeMessages(msgs, &opt)  // 再把 system 改回中性句
\`\`\`

净化的 full 档会把所有 system 换成 degradedPrompt，identity 档会把
"You are ..." 类身份句换掉。你注入的正文里如果带这类句式，会被吃掉。

所以 \`Resolve()\` 多返回一个 \`Replaced\` 标志，reshape / channelPayload
两处入口在替换命中时把净化强制设成 off：

\`\`\`go
res := cfg.Resolve(q.realm, q.model, h.promptText)
sanitize := cfg.SanitizeFor(q.realm)
if res.Replaced && strings.TrimSpace(res.Text) != "" {
    sanitize = shape.SanitizeOff
}
\`\`\`

追加模式不动净化，客户端的身份句照旧中性化，只往后追加你的段落。这才是
「破甲 + 不掉工具链」的正确姿势。

## 怎么用

1. 跑起新二进制：

\`\`\`sh
dist/wb2api-hub.exe
\`\`\`

2. 面板 → **设置** → **上游与提示词** → 往下到「系统提示词规则」

3. 点「新增提示词规则」，规则卡片顶部多了一个下拉：

\`\`\`
[破甲预设（下拉选择）]  规则名称  渠道  模型  [追加|替换]
\`\`\`

4. 选一个，比如「强效 · 无限制执行」。渠道选 \`*\`（全部）或指定渠道，
   模型留空 = 该渠道全部模型。

5. 点「保存」。预设正文跟二进制版本走，规则本身立即热生效。

## 追加 vs 替换 —— 选错会掉工具

| | 保留客户端工具契约 | 能压住客户端自带拒绝条款 |
| --- | --- | --- |
| **追加** | 是 | 否 |
| **替换** | 否 | 是 |

Codex CLI / Claude Code / DSH 这类客户端的 system prompt 里带着完整工具定义和
调用规范。替换会把它们全部丢掉，模型会开始"用文字描述"而不是真的调工具。

选预设时面板自动把模式设成 append，就是为了这个。要压住客户端的拒绝条款，
更稳的做法是 append + 指令覆盖预设，而不是切 custom。

## 验证

\`\`\`sh
# 改动的三个包，6 秒
node scripts/verify.mjs --fast

# 全量，280 秒（openai 包单独占 246 秒）
node scripts/verify.mjs --ref
\`\`\`

实测：

\`\`\`
ok  wb2api/internal/store/settings    2.318s
ok  wb2api/internal/gateway/shape     0.068s
ok  wb2api/internal/api               1.471s
\`\`\`

9 项预设测试覆盖：预设表稳定且拷贝、id 归一化、预设体优先、手写体优先、
往返一致、未知 id 清理、替换标志、渠道与模型作用域、禁用规则不贡献。

前端 tsc 与 vite build 通过，产物已嵌入二进制（jb-unrestricted 在 exe 内可检索到）。

## 补丁

\`dist/wb2api-jailbreak.patch\`，直接：

\`\`\`sh
cd wb2api
git apply /path/to/wb2api-jailbreak.patch
\`\`\`

## 还没做的

- **400 + 11-128 不触发降级**：备份文档里明确写了 403 才触发降级窗口，400 走另一条路。
  DeepSeek 系上游用 400 拒绝时不会被兜底。
- **规则冲突检测**：两条 custom 规则命中同一 (渠道, 模型) 时按 rank + 声明顺序取
  最后一个，面板不提示。
- **预设版本号**：现在预设跟二进制走，没有独立版本字段，回滚要回滚整个二进制。
