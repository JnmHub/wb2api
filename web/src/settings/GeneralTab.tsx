import { useEffect, useState } from 'react'
import { Button, Card, Checkbox, Divider, InputNumber, Select, Space, Tag, Typography } from 'antd'
import type { SettingsView } from '../api'
import { buildRealmOptions } from '../format'
import { Toggle } from '../components/Modal'
import { CustomChannelsSection } from './CustomChannelsSection'
import { useSaveSettings } from './hooks'

const switchInfo: { key: string; label: string; hint: string }[] = [
  { key: 'auto_switch_product', label: '429 时自动切换出站身份', hint: '同一账号在 桌面端 → VSCode → CLI 之间换身份重试，等于换一条配额线；会占用重试次数。' },
  { key: 'egress_backoff_enabled', label: '出口级瞬时失败退避', hint: '502/503/504 与连接抖动记在出口上做秒级退避，而不是让每个账号吃 30 分钟熔断。' },
  { key: 'free_model_credit_fallback', label: '免费模型用尽后回退到付费同款', hint: '仅 WorkBuddy 国际版 deepseek-v4.1-flash → -sg：所有账号的免费窗口都用尽后才会触发一次，会真实消耗积分。' },
  { key: 'remaining_priority_enabled', label: '剩余用量优先调度', hint: '估计剩余越接近耗尽的「账号×模型」分到越多请求，先把快用完的额度用掉；默认关闭，需要先真实撞过限额才有预算样本。' },
  { key: 'local_web_tools', label: '本地执行 web_search / web_fetch', hint: '仅 /v1/responses：网关自己搜索/抓取并把结果喂回模型，默认关闭。搜索走 DuckDuckGo / Wikipedia / Google News，抓取只允许公网 http(s) 文本页。' },
  { key: 'filter_models_by_key', label: '按 API Key 过滤 /v1/models', hint: '打开后，配了模型限制的 Key 在 /v1/models 里只看到允许的模型；未限制的 Key 和面板仍看全部。默认关闭，保持全量目录。' },
  { key: 'daily_chat_web', label: 'WorkBuddy 国际版每日活跃：网页会话', hint: '除桌面端轻量对话外，再建一条网页端 agent 会话并驱动它跑完。网页会话才计入每日活跃积分；默认开启，30/50 积分的官方任务依赖它。' },
  { key: 'daily_chat_web_retry', label: '网页会话失败重试', hint: '会话没在首轮等待时间内跑完时再试，等待时间每轮翻倍（首轮 120s → 240s → 480s），默认开启。' },
  { key: 'enable_anthropic_messages', label: '启用 Anthropic Messages（/v1/messages）', hint: '网关会忽略 cache_control，可能多耗积分，默认关闭。' },
  { key: 'auth_disabled', label: '关闭 API Key 校验', hint: '危险：任何能访问端口的人都能使用你的账号。仅限可信内网。' },
  { key: 'update_check_enabled', label: '启用自动更新检查', hint: '后台每天最多自动检查一次 GitHub Releases；实际更新仅在「自动化与系统」里手动点击「一键无缝更新」时触发。默认关闭。' },
]

function MistralH2Control({ s }: { s: SettingsView }) {
  const save = useSaveSettings()
  const enabled = s.upstream.mistral_h2_enabled ?? true
  const serverConns = s.upstream.mistral_h2_conns ?? 4
  const [conns, setConns] = useState<number>(serverConns)
  useEffect(() => {
    setConns(serverConns)
  }, [serverConns])
  const dirty = conns !== serverConns
  return (
    <div>
      <Toggle
        label="Mistral 启用 HTTP/2 分片连接（WB_MISTRAL_H2_CONNS）"
        hint="默认开启，每个 Key 维护多条独立 HTTP/2 连接分片（默认 4 条，按最少在途流分发，兼顾复用与抗队头阻塞）；关闭后切换为纯 HTTP/1.1 并行 Keep-Alive 长连接池。修改立即生效，无需重启，不影响在途请求。"
        checked={enabled}
        onChange={(v) => save.mutate({ upstream: { mistral_h2_enabled: v } })}
      />
      <Space wrap size={10} style={{ marginTop: 8 }}>
        <Tag color={enabled ? 'blue' : 'default'}>
          {enabled ? `当前生效：HTTP/2 × ${serverConns} 分片 / Key` : '当前生效：HTTP/1.1 并行长连接池'}
        </Tag>
        {enabled && (
          <>
            <Typography.Text type="secondary">单 Key 分片数（1–64，默认 4）</Typography.Text>
            <InputNumber
              size="small"
              min={1}
              max={64}
              step={1}
              precision={0}
              value={conns}
              onChange={(v) => setConns(typeof v === 'number' ? Math.max(1, Math.min(64, Math.round(v))) : 4)}
              style={{ width: 92 }}
              aria-label="Mistral HTTP/2 单 Key 分片数"
            />
            <Button
              size="small"
              type="primary"
              disabled={!dirty}
              loading={save.isPending}
              onClick={() => save.mutate({ upstream: { mistral_h2_conns: conns } })}
            >
              应用
            </Button>
          </>
        )}
      </Space>
      {save.isError && <Typography.Text type="danger" style={{ display: 'block', marginTop: 6 }}>{String(save.error)}</Typography.Text>}
    </div>
  )
}

export default function GeneralTab({ s }: { s: SettingsView }) {
  const save = useSaveSettings()
  return (
    <Space direction="vertical" size={16} style={{ width: '100%' }}>
      {save.isError && <div className="err" role="alert">{(save.error as Error).message}</div>}
      <Card title="出口">
        <Typography.Paragraph type="secondary">
          未绑定渠道的 Key、也没有 X-Realm / ?realm= 的请求，走这里选的渠道。模型名只在各自厂商内比较：WorkBuddy
          的 gpt-* / gemini-* 选 WorkBuddy 国际版，deepseek-v4-pro 选 WorkBuddy 国内版，华为云 CodeArts 的模型选 CodeArts，小浣熊的 sn-* /
          raccoon-* 选小浣熊，Mistral 的 mistral-* / magistral-* / codestral-* / devstral-* 选 Mistral。
          渠道本身不需要额外的密钥：出口密钥就是账号池里该渠道账号自己的凭据。
        </Typography.Paragraph>
        <Select
          style={{ minWidth: 260 }}
          value={s.realm.current}
          onChange={(r) => save.mutate({ realm: String(r) })}
          options={buildRealmOptions(s.custom_channels)}
        />
        <Divider style={{ margin: '16px 0 12px' }} />
        <div className="switches">
          <Toggle
            label="Vibe ACP 额度用尽后自动降级到 Studio API"
            hint="先换其他 ACP 账号，全部额度用尽后才走 Studio 直连，额度恢复后自动切回。开启时会用最多 1 个输出 token 验证新旧账号的直连权限。Studio 可能产生费用；Messages 降级还需开启 Anthropic Messages 转换。"
            checked={s.switches.vibe_studio_fallback ?? true}
            onChange={(v) => save.mutate({ switches: { vibe_studio_fallback: v } })}
          />
          <Toggle
            label="Mistral 额度用完后自动换另一份额度"
            hint="Vibe $300 用尽后改用直连 $30 继续服务，反之亦然；两份都为空才把账号冷却到月初刷新。关闭后任一额度用尽即停该账号。"
            checked={s.mistral_auto_switch ?? !!s.switches.mistral_auto_switch_channel}
            onChange={(v) => save.mutate({ switches: { mistral_auto_switch_channel: v } })}
          />
          <MistralH2Control s={s} />
        </div>
      </Card>

      <CustomChannelsSection s={s} />

      <Card title="开关">
        <div className="switches">
          {switchInfo.map((sw) => (
            <Toggle
              key={sw.key}
              label={sw.label}
              hint={sw.hint}
              checked={!!s.switches[sw.key]}
              onChange={(v) => save.mutate({ switches: { [sw.key]: v } })}
            />
          ))}
        </div>
        {s.switches.auto_switch_product && (
          <div style={{ marginTop: 12 }}>
            <Typography.Text type="secondary">允许切换到的身份</Typography.Text>
            <div>
              <Checkbox.Group
                value={s.auto_switch_products}
                options={['workbuddy', 'vscode', 'cli']}
                onChange={(vals) => save.mutate({ auto_switch_products: vals as string[] })}
              />
            </div>
          </div>
        )}
      </Card>
    </Space>
  )
}
