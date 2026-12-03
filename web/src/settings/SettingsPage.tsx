import { useEffect, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Alert, Button, Card, Checkbox, Col, Divider, Input, InputNumber, Popconfirm, Progress, Row, Select, Space, Switch, Tag, Typography } from 'antd'
import { Download, Plus, RefreshCw, RotateCw, Trash2 } from 'lucide-react'
import { ApiError, get, patch, post, type PromptPreset, type PromptRule, type SettingsView, type UpdateStatus } from '../api'
import { buildRealmOptions, getRealmLabel, isBuiltInRealm } from '../format'
import { Toggle } from '../components/Modal'
import { AgentsSection } from './AgentsSection'
import { ConcurrencySection } from './ConcurrencySection'
import { CustomChannelsSection } from './CustomChannelsSection'
import { KeysSection } from './KeysSection'
import { ProxySection } from './ProxySection'
import { RuntimeTuningSection } from './RuntimeTuningSection'

export function useSettings() {
  return useQuery({ queryKey: ['settings'], queryFn: () => get<SettingsView>('/api/v2/settings') })
}

/** PATCH /settings with a partial body; the answer is the fresh snapshot. */
export function useSaveSettings() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (body: Record<string, unknown>) => patch<SettingsView>('/api/v2/settings', body),
    onSuccess: (s) => qc.setQueryData(['settings'], s),
  })
}

const limitInfo: Record<string, { label: string; hint: string; unit: string }> = {
  reserve_credits: { label: '保留积分线', hint: '余额不高于此值的账号停止接单，避免被扣到零触发上游提醒短信。0 = 关闭。', unit: '积分' },
  daily_token_limit: { label: '每日 Token 上限', hint: '每个账号当天累计 token 达到后停到次日零点。0 = 不限。', unit: 'tokens' },
  daily_credit_limit: { label: '每日积分上限', hint: '每个账号当天花费达到后只停付费模型，免费模型照常。0 = 不限。', unit: '积分' },
  model_daily_token_limit: { label: '单模型每日 Token 上限', hint: '只停用到顶的那一个模型，账号的其它模型照常。0 = 不限。', unit: 'tokens' },
  expiring_window_days: { label: '临期积分优先窗口', hint: '最早到期的积分包落在此天数内的账号优先接单（偏好，不是限制）。0 = 关闭。', unit: '天' },
}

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
  { key: 'update_check_enabled', label: '启用自动更新检查', hint: '后台每天最多自动检查一次 GitHub Releases；实际更新仅在下方手动点击「一键无缝更新」时触发。默认关闭。' },
]

export function SettingsPage() {
  const q = useSettings()
  const save = useSaveSettings()
  if (q.isPending) return <div className="page dim">加载中…</div>
  if (q.isError) return <div className="page err">{(q.error as Error).message}</div>
  const s = q.data
  return (
    <div className="page settings">
      <div className="page-head">
        <div>
          <Typography.Title level={3} style={{ margin: 0 }}>
            设置
          </Typography.Title>
          <Typography.Text type="secondary">出口、Key、限额、上游与自动化；修改立即生效。</Typography.Text>
        </div>
      </div>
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
            label="Mistral 额度用完后自动换另一份额度"
            hint="Vibe $300 用尽后改用直连 $30 继续服务，反之亦然；两份都为空才把账号冷却到月初刷新。关闭后任一额度用尽即停该账号。"
            checked={s.mistral_auto_switch ?? !!s.switches.mistral_auto_switch_channel}
            onChange={(v) => save.mutate({ switches: { mistral_auto_switch_channel: v } })}
          />
          <MistralH2Control s={s} />
        </div>
      </Card>

      <CustomChannelsSection s={s} />
      <AnswerRetrySection s={s} />
      <RuntimeTuningSection s={s} />
      <ConcurrencySection s={s} />
      <CatalogSection s={s} />
      <KeysSection s={s} />

      <Card title="限额与调度偏好">
        <Typography.Paragraph type="secondary">每项有一个全局值和可选的区域覆盖（留空 = 继承全局）。修改立即生效。</Typography.Paragraph>
        <div className="limits">
          <div className="lhead">
            <span />
            <span>全局</span>
            <span>WorkBuddy 国际版</span>
            <span>WorkBuddy 国内版</span>
          </div>
          {Object.entries(limitInfo)
            .filter(([key]) => s.limits[key])
            .map(([key, info]) => (
              <LimitRow key={key} name={key} info={info} entry={s.limits[key]} onSave={(body) => save.mutate({ limits: { [key]: body } })} />
            ))}
        </div>
      </Card>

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

      <DailyChatSection s={s} />
      <OpsSection s={s} />
      <TpsSection s={s} />
      <UpstreamSection s={s} />
      <ProbeSection s={s} />
      <ModelsSection s={s} />
      <ModelRoutingSection s={s} />
      <AgentsSection />
      <UpdatesSection />
      <ProxySection s={s} />
    </div>
  )
}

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

function OpsSection({ s }: { s: SettingsView }) {
  const save = useSaveSettings()
  const [conc, setConc] = useState(s.ops_concurrency)
  const [gap, setGap] = useState(s.ops_interval_ms)
  const dirty = conc !== s.ops_concurrency || gap !== s.ops_interval_ms
  return (
    <Card
      title="批量账号任务"
      extra={
        <Button type="primary" size="small" disabled={!dirty} loading={save.isPending} onClick={() => save.mutate({ ops_concurrency: conc, ops_interval_ms: gap })}>
          保存
        </Button>
      }
    >
      <Typography.Paragraph type="secondary" style={{ marginTop: 0 }}>
        刷新积分、签到、每日活跃、批量检测共用这两个限制。账号很多时调低并发、增加间隔，可以减轻对同一个出口 IP 的突发压力，
        代价是批量任务耗时变长。正常模型请求不受这里影响。
      </Typography.Paragraph>
      <Space size={24} wrap>
        <div>
          <Typography.Text type="secondary">同时进行的上游请求（1–16）</Typography.Text>
          <div style={{ marginTop: 4 }}>
            <InputNumber min={1} max={16} value={conc} onChange={(v) => setConc(v ?? 4)} style={{ width: 160 }} />
          </div>
        </div>
        <div>
          <Typography.Text type="secondary">每个账号操作后的间隔（毫秒，0–60000）</Typography.Text>
          <div style={{ marginTop: 4 }}>
            <InputNumber min={0} max={60000} step={50} value={gap} onChange={(v) => setGap(v ?? 0)} style={{ width: 160 }} />
          </div>
        </div>
      </Space>
      {save.isError && <div className="err" style={{ marginTop: 8 }}>{String(save.error)}</div>}
    </Card>
  )
}

function TpsSection({ s }: { s: SettingsView }) {
  const save = useSaveSettings()
  const [tps, setTps] = useState<number>(s.output_tps_limit)
  const dirty = tps !== s.output_tps_limit
  return (
    <Card
      title="流式输出速度限制"
      extra={
        <Button type="primary" size="small" disabled={!dirty} loading={save.isPending} onClick={() => save.mutate({ output_tps_limit: tps })}>
          保存
        </Button>
      }
    >
      <Typography.Paragraph type="secondary" style={{ marginTop: 0 }}>
        仅限制流式响应的输出速度（token/秒），首字延迟不受影响。0 = 关闭；Key 可单独覆盖，Key 的 0 表示跟随这里，-1 表示该 Key 关闭。
        上游仍按自己的速度生成和计费，网关只控制转发节奏。
      </Typography.Paragraph>
      <div>
        <Typography.Text type="secondary">全局默认上限（token/s，0–1000）</Typography.Text>
        <div style={{ marginTop: 4 }}>
          <InputNumber min={0} max={1000} step={0.5} value={tps} onChange={(v) => setTps(v ?? 0)} style={{ width: 180 }} />
        </div>
      </div>
      {save.isError && <div className="err" style={{ marginTop: 8 }}>{String(save.error)}</div>}
    </Card>
  )
}

function DailyChatSection({ s }: { s: SettingsView }) {
  const save = useSaveSettings()
  const [attempts, setAttempts] = useState(String(s.daily_chat_web_attempts))
  const [timeout, setTimeout] = useState(String(s.daily_chat_web_timeout))
  const dirty = attempts !== String(s.daily_chat_web_attempts) || timeout !== String(s.daily_chat_web_timeout)
  return (
    <Card
      title="WorkBuddy 国际版每日活跃"
      extra={
        <Button size="small" type="primary" disabled={!dirty} loading={save.isPending} onClick={() => save.mutate({ daily_chat_web_attempts: Number(attempts), daily_chat_web_timeout: Number(timeout) })}>
          保存
        </Button>
      }
    >
      <Typography.Paragraph type="secondary">
        网页通道会创建会话、接上沙箱并驱动一轮 agent 对话；只有真正跑完的会话才计入每日活跃积分（30/50 积分任务），所以它比桌面端那次“Hi”更重要。首轮没跑完会按“次数”重试，第 N 轮等待是首轮的 2^(N-1) 倍。
      </Typography.Paragraph>
      <Row gutter={12}>
        <Col xs={24} md={8}>
          <Typography.Text type="secondary">最多尝试次数</Typography.Text>
          <InputNumber min={1} max={5} style={{ width: '100%' }} value={Number(attempts)} onChange={(v) => setAttempts(String(v ?? 1))} aria-label="网页会话最多尝试次数" />
        </Col>
        <Col xs={24} md={8}>
          <Typography.Text type="secondary">首轮等待（秒）</Typography.Text>
          <InputNumber min={30} max={600} style={{ width: '100%' }} value={Number(timeout)} onChange={(v) => setTimeout(String(v ?? 30))} aria-label="网页会话首轮等待秒数" />
        </Col>
      </Row>
      {save.isError && <Typography.Text type="danger">{String(save.error)}</Typography.Text>}
    </Card>
  )
}

function LimitRow(props: { name: string; info: { label: string; hint: string; unit: string }; entry: SettingsView['limits'][string]; onSave: (b: Record<string, unknown>) => void }) {  const { entry } = props
  const [g, setG] = useState(String(entry.global))
  const [i, setI] = useState(entry.intl == null ? '' : String(entry.intl))
  const [c, setC] = useState(entry.cn == null ? '' : String(entry.cn))
  const dirty = g !== String(entry.global) || i !== (entry.intl == null ? '' : String(entry.intl)) || c !== (entry.cn == null ? '' : String(entry.cn))
  const submit = () => {
    const body: Record<string, unknown> = { global: Number(g || 0) }
    const clear: string[] = []
    if (i === '') clear.push('intl')
    else body.intl = Number(i)
    if (c === '') clear.push('cn')
    else body.cn = Number(c)
    if (clear.length) body.clear = clear
    props.onSave(body)
  }
  return (
    <div className="lrow">
      <div>
        <b>{props.info.label}</b> <span className="dim">（{props.info.unit}）</span>
        <div className="dim hint">{props.info.hint}</div>
      </div>
      <InputNumber min={0} value={g === '' ? null : Number(g)} onChange={(v) => setG(v == null ? '' : String(v))} aria-label={props.info.label + ' 全局'} />
      <InputNumber min={0} value={i === '' ? null : Number(i)} placeholder="继承" onChange={(v) => setI(v == null ? '' : String(v))} aria-label={props.info.label + ' WorkBuddy 国际版'} />
      <InputNumber min={0} value={c === '' ? null : Number(c)} placeholder="继承" onChange={(v) => setC(v == null ? '' : String(v))} aria-label={props.info.label + ' WorkBuddy 国内版'} />
      <Button size="small" type="primary" disabled={!dirty} onClick={submit}>
        保存
      </Button>
    </div>
  )
}

function CatalogSection({ s }: { s: SettingsView }) {
  const qc = useQueryClient()
  const [msg, setMsg] = useState<Record<string, string>>({})
  const refresh = useMutation({
    mutationFn: async (realm: string) => {
      try {
        return await post<{ ok: boolean; msg: string }>('/api/v2/catalog/refresh', { realm })
      } catch (e) {
        if (e instanceof ApiError) return { ok: false, msg: e.message }
        throw e
      }
    },
    onSuccess: (r, realm) => {
      setMsg((m) => ({ ...m, [realm]: r.msg }))
      qc.invalidateQueries({ queryKey: ['settings'] })
    },
  })
  const label: Record<string, string> = {
    remote: '上游 API 实时',
    cache: '本机桌面缓存文件',
    legacy: '桌面缓存（宽松解析）',
    bundled: '内置快照',
    custom: '自定义渠道目录',
    'not built yet': '尚未加载',
  }
  return (
    <Card title="模型清单" extra={<Typography.Text type="secondary">同一出口 30 秒冷却</Typography.Text>}>
      <Typography.Paragraph type="secondary" style={{ marginBottom: 8 }}>
        /v1/models 的内容。优先从上游 /v3/config 取，每 5 分钟缓存；这里可以手动刷新。
      </Typography.Paragraph>
      <Space direction="vertical" size={0} style={{ width: '100%' }}>
        {(s.catalog ?? []).map((c) => (
          <div key={c.realm} className="catline">
            <b>{getRealmLabel(c.realm, s.custom_channels)}</b>
            <span>{label[c.source] ?? c.source}</span>
            <span className="dim">{c.count ? c.count + ' 个模型' : '暂无'}</span>
            <span className="dim">{c.fetched_at ? new Date(c.fetched_at * 1000).toLocaleString() : ''}</span>
            <span className="spacer" />
            {msg[c.realm] && <span className="dim">{msg[c.realm]}</span>}
            {c.realm === 'mistral' || !isBuiltInRealm(c.realm) ? (
              <Button size="small" href="/#/models" title="去模型页刷新或获取模型">
                去模型页
              </Button>
            ) : (
              <Button size="small" loading={refresh.isPending} onClick={() => refresh.mutate(c.realm)}>
                刷新
              </Button>
            )}
          </div>
        ))}
      </Space>
    </Card>
  )
}

function ProbeSection({ s }: { s: SettingsView }) {
  const save = useSaveSettings()
  const [models, setModels] = useState(s.quota_scan_models.join(', '))
  const dirty = models !== s.quota_scan_models.join(', ')
  const run = useMutation({
    mutationFn: () => post<{ ok: boolean; sent: number; msg: string }>('/api/v2/quota-scan/run', {}),
  })
  return (
    <Card
      title="额度窗口探针"
      extra={
        <Typography.Text type="secondary">撞到 429 后才生效，不额外消耗正常请求额度</Typography.Text>
      }
    >
      <Typography.Paragraph type="secondary">
        上游按 24 小时窗口给「账号 × 模型」配额，撞到 429 时会给一个重置时刻。网关会在那一刻发一个最小请求：通了就说明这条配额线已经重新开始计时，仍然 429 就按 15 秒重试（最多 20 次）。
      </Typography.Paragraph>
      <Toggle
        label="启用额度窗口探针"
        hint="默认开启。关掉后不再自动探测，已限额的模型要等下一次真实请求命中才会重新计时。"
        checked={s.window_probe}
        onChange={(v) => save.mutate({ window_probe: v })}
      />
      <div style={{ marginTop: 12 }}>
        <Typography.Text type="secondary">主动查询的模型（每 6 小时体检一次，逗号分隔；留空 = 关闭）</Typography.Text>
        <Input className="mono" value={models} onChange={(e) => setModels(e.target.value)} placeholder="hy3, deepseek-v4.1-flash" />
        <Typography.Text type="secondary" style={{ fontSize: 12 }}>
          只查勾选的模型；已有 429 窗口的配额线交给上面的窗口探针，不重复查询。每次查询会消耗该账号极少量额度。
        </Typography.Text>
      </div>
      <Space style={{ marginTop: 12 }}>
        <Button size="small" loading={run.isPending} onClick={() => run.mutate()}>
          立即查询
        </Button>
        <Button
          size="small"
          type="primary"
          disabled={!dirty || save.isPending}
          onClick={() => save.mutate({ quota_scan_models: models.split(/[\s,]+/).filter(Boolean) })}
        >
          保存查询模型
        </Button>
      </Space>
      {run.data && <Typography.Paragraph type="secondary" style={{ marginTop: 8, marginBottom: 0 }}>{run.data.msg}</Typography.Paragraph>}
      {run.isError && <Typography.Text type="danger">{String(run.error)}</Typography.Text>}
    </Card>
  )
}

function ModelsSection({ s }: { s: SettingsView }) {
  const save = useSaveSettings()
  const [models, setModels] = useState(s.banned_models.join('\n'))
  const [sub, setSub] = useState(s.banned_substring)
  const dirty = models !== s.banned_models.join('\n') || sub !== s.banned_substring
  return (
    <Card
      title="模型封锁"
      extra={
        <Button
          type="primary"
          size="small"
          disabled={!dirty || save.isPending}
          onClick={() => save.mutate({ banned_models: models.split(/[\s,]+/).filter(Boolean), banned_substring: sub })}
        >
          保存封锁名单
        </Button>
      }
    >
      <Typography.Paragraph type="secondary">
        命中的模型在网关本机直接返回 400，不会发往上游；同时从 `/v1/models` 列表里隐藏。精确名单优先于封锁子串，白名单（`allowed_models` / `allowed_prefixes`，默认空）又会覆盖两者。
      </Typography.Paragraph>
      <Typography.Text type="secondary">精确封锁的模型（每行一个，大小写不敏感）</Typography.Text>
      <Input.TextArea className="mono" rows={4} value={models} onChange={(e) => setModels(e.target.value)} placeholder={'gpt-5.5\ndeepseek-v4-pro'} />
      <div style={{ marginTop: 12 }}>
        <Typography.Text type="secondary">封锁子串（模型名包含它就拒绝，留空 = 关闭）</Typography.Text>
        <Input className="mono" value={sub} onChange={(e) => setSub(e.target.value)} placeholder="image-alpha" />
      </div>
      {save.isError && <Typography.Text type="danger">{String(save.error)}</Typography.Text>}
    </Card>
  )
}

function ModelRoutingSection({ s }: { s: SettingsView }) {
  const save = useSaveSettings()
  const asText = (m: Record<string, string> | undefined) => Object.entries(m ?? {}).map(([k, v]) => `${k}=${v}`).join('\n')
  const chainText = (m: Record<string, string[]> | undefined) =>
    Object.entries(m ?? {}).map(([k, v]) => `${k}: ${v.join(', ')}`).join('\n')
  const [alias, setAlias] = useState(asText(s.model_aliases))
  const [chain, setChain] = useState(chainText(s.model_fallbacks))
  const [onlyAvailable, setOnlyAvailable] = useState<boolean>(s.models_only_available ?? false)
  const dirty = alias !== asText(s.model_aliases) || chain !== chainText(s.model_fallbacks) || onlyAvailable !== (s.models_only_available ?? false)
  const saveAll = () => {
    const map: Record<string, string> = {}
    for (const line of alias.split(/\r?\n/)) {
      const i = line.indexOf('=')
      if (i <= 0) continue
      const k = line.slice(0, i).trim().toLowerCase()
      const v = line.slice(i + 1).trim()
      if (k && v) map[k] = v
    }
    const chains: Record<string, string[]> = {}
    for (const line of chain.split(/\r?\n/)) {
      const i = line.indexOf(':')
      if (i <= 0) continue
      const k = line.slice(0, i).trim().toLowerCase()
      const v = line.slice(i + 1).split(',').map((x) => x.trim().toLowerCase()).filter(Boolean)
      if (k && v.length > 0) chains[k] = v.slice(0, 8)
    }
    save.mutate({ model_aliases: map, model_fallbacks: chains, models_only_available: onlyAvailable })
  }
  return (
    <Card
      title="模型路由"
      extra={
        <Button type="primary" size="small" disabled={!dirty || save.isPending} onClick={saveAll}>
          保存路由规则
        </Button>
      }
    >
      <Typography.Paragraph type="secondary">
        别名把客户端发来的模型名映射成真实模型（每行 <code>别名=真实模型</code>，大小写不敏感）。别名在封锁 / 限额 / 选号之前解析，所以整条链路只看到真实模型；带别名的模型也会出现在 `/v1/models` 里（`alias_of` 指向真实 id）。
      </Typography.Paragraph>
      <Input.TextArea className="mono" rows={4} value={alias} onChange={(e) => setAlias(e.target.value)} placeholder={'claude-sonnet-4=glm-4.7\nclaude-3-5-haiku=deepseek-v4.1-flash'} />
      <div style={{ marginTop: 12 }}>
        <Typography.Paragraph type="secondary">
          模型后备链（每行 <code>模型: 后备1, 后备2</code>）。只有当前模型在<strong>所有</strong>账号上都被限流 / 冷却 / 失去权限时才会往下走一步，最多 8 段；返回体里的 <code>model</code> 仍然是客户端请求的名字。
        </Typography.Paragraph>
        <Input.TextArea className="mono" rows={4} value={chain} onChange={(e) => setChain(e.target.value)} placeholder={'deepseek-v4.1-flash: space-bunny, glm-4.7'} />
      </div>
      <div style={{ marginTop: 12 }}>
        <Space>
          <Switch checked={onlyAvailable} onChange={setOnlyAvailable} />
          <Typography.Text>仅列出当前可用的模型（关闭时 `/v1/models` 返回完整目录）</Typography.Text>
        </Space>
      </div>
      {save.isError && <Typography.Text type="danger">{String(save.error)}</Typography.Text>}
    </Card>
  )
}

const applyStageLabel: Record<string, string> = {
  downloading: '正在下载新版本二进制',
  verifying: '正在校验 SHA-256 与文件签名',
  installing: '正在原子安装新版本',
  draining: '正在等待在途请求完成（不中断连接）',
  restarting: '正在无缝热切换至新版本',
  done: '更新完成',
  error: '更新失败',
}

function UpdatesSection() {
  const qc = useQueryClient()
  const [waitingRestart, setWaitingRestart] = useState(false)
  const [manualRestarting, setManualRestarting] = useState(false)
  const [restartedOk, setRestartedOk] = useState(false)
  const [upgradedTo, setUpgradedTo] = useState<string | null>(null)
  const baselineVersion = useRef<string>('')
  const manualRestartAt = useRef<number>(0)

  const q = useQuery({
    queryKey: ['updates'],
    queryFn: () => get<UpdateStatus>('/api/v2/updates'),
    retry: false,
    refetchInterval: (query) => {
      const data = query.state.data
      if (waitingRestart || manualRestarting || data?.applying || data?.apply_stage === 'restarting') {
        return 1200
      }
      return 60_000
    },
  })
  const check = useMutation({
    mutationFn: () => post<UpdateStatus>('/api/v2/updates/check', {}),
    onSuccess: (st) => qc.setQueryData(['updates'], st),
  })
  const apply = useMutation({
    mutationFn: (opts?: { version?: string; force?: boolean }) => post<UpdateStatus>('/api/v2/updates/apply', opts ?? {}),
    onSuccess: (st) => {
      baselineVersion.current = st.current_version
      setUpgradedTo(null)
      setRestartedOk(false)
      setWaitingRestart(true)
      qc.setQueryData(['updates'], st)
    },
  })
  const restart = useMutation({
    mutationFn: () => post<{ ok: boolean; message: string }>('/api/v2/updates/restart', {}),
    onSuccess: () => {
      manualRestartAt.current = Date.now()
      setRestartedOk(false)
      setManualRestarting(true)
    },
  })
  const st = q.data

  useEffect(() => {
    if (!waitingRestart || !st) return
    if (st.apply_stage === 'error') {
      setWaitingRestart(false)
      return
    }
    if (baselineVersion.current && st.current_version !== baselineVersion.current && !st.applying) {
      setWaitingRestart(false)
      setUpgradedTo(st.current_version)
      const timer = window.setTimeout(() => window.location.reload(), 1800)
      return () => window.clearTimeout(timer)
    }
  }, [waitingRestart, st])

  useEffect(() => {
    if (!manualRestarting || !st || q.isError) return
    // Wait at least 1.5s after trigger so the first post-exec poll proves the
    // new process image is serving cleanly.
    const elapsed = Date.now() - manualRestartAt.current
    if (elapsed >= 1500 && !st.applying) {
      setManualRestarting(false)
      setRestartedOk(true)
    }
  }, [manualRestarting, st, q.isError, q.dataUpdatedAt])

  const hasNewer = Boolean(st?.update_available)
  const canApply = Boolean(st?.can_self_update && st?.latest_version && (hasNewer || st.current_version !== st.latest_version))
  const isApplying = Boolean(st?.applying || waitingRestart)
  const isBusy = isApplying || manualRestarting
  const deployLabel = st?.deploy_mode === 'docker' ? 'Docker 容器' : '二进制部署'

  return (
    <Card
      title="版本、热更新与零停机重启"
      extra={
        <Space size={8} wrap>
          <Button size="small" icon={<RefreshCw size={14} />} loading={check.isPending} disabled={isBusy} onClick={() => check.mutate()}>
            立即检查
          </Button>
          <Popconfirm
            title="确认执行零停机重启？"
            description="将继承当前监听端口、排空全部在飞请求后原地热切换拉起新进程，不中断在线客户端连接（Unix 下亦可发送 SIGHUP 触发）。"
            okText="零停机重启"
            cancelText="取消"
            disabled={isBusy}
            onConfirm={() => restart.mutate()}
          >
            <Button size="small" icon={<RotateCw size={14} />} loading={restart.isPending || manualRestarting} disabled={isBusy}>
              零停机重启
            </Button>
          </Popconfirm>
          {st?.can_self_update && (
            <Popconfirm
              title={`确认无缝更新至 ${st.latest_tag || st.latest_version || '最新版本'}？`}
              description={
                st.deploy_mode === 'docker'
                  ? '将下载并校验 SHA-256，把新版本写入持久目录后平滑排空在途请求并热切换进程（不退出容器、不中断当前请求）。'
                  : '将下载并校验 SHA-256，原子替换二进制后平滑排空在途请求并无缝切换（不中断当前请求）。'
              }
              okText="立即更新"
              cancelText="取消"
              disabled={!canApply || isBusy}
              onConfirm={() =>
                apply.mutate({
                  version: st.latest_tag || st.latest_version || '',
                  force: !hasNewer,
                })
              }
            >
              <Button
                type={hasNewer ? 'primary' : 'default'}
                size="small"
                icon={<Download size={14} />}
                loading={apply.isPending || isApplying}
                disabled={!canApply || manualRestarting}
              >
                {hasNewer ? `一键更新 ${st.latest_tag || st.latest_version}` : '一键无缝更新'}
              </Button>
            </Popconfirm>
          )}
        </Space>
      }
    >
      <Typography.Paragraph type="secondary" style={{ marginTop: 0 }}>
        兼容 <b>Docker 部署</b> 与 <b>二进制部署</b>：支持一键无缝升级与原地<b>零停机重启</b>（保留监听 Socket FD、排空在飞请求后热切换，Unix 环境也支持{' '}
        <code>kill -HUP &lt;pid&gt;</code>）。
      </Typography.Paragraph>
      {q.isError && !waitingRestart && !manualRestarting && <Typography.Text type="secondary">更新检查接口不可用。</Typography.Text>}
      {apply.isError && (
        <Alert type="error" showIcon style={{ marginBottom: 10 }} message="发起更新失败" description={String(apply.error)} />
      )}
      {restart.isError && (
        <Alert type="error" showIcon style={{ marginBottom: 10 }} message="发起零停机重启失败" description={String(restart.error)} />
      )}
      {manualRestarting && (
        <Alert
          type="info"
          showIcon
          style={{ marginBottom: 10 }}
          message="正在执行零停机重启…"
          description="正在继承监听端口并排空在飞请求，新进程就绪后将自动恢复状态。"
        />
      )}
      {restartedOk && (
        <Alert
          type="success"
          showIcon
          closable
          onClose={() => setRestartedOk(false)}
          style={{ marginBottom: 10 }}
          message="零停机重启已完成，服务已平滑切入新进程。"
        />
      )}
      {upgradedTo && (
        <Alert
          type="success"
          showIcon
          style={{ marginBottom: 10 }}
          message={`已无缝更新至 v${upgradedTo}`}
          description="新版本已上线，正在刷新控制台页面…"
          action={
            <Button size="small" type="primary" onClick={() => window.location.reload()}>
              立即刷新
            </Button>
          }
        />
      )}
      {st?.apply_stage === 'error' && st.apply_error && (
        <Alert
          type="error"
          showIcon
          style={{ marginBottom: 10 }}
          message="更新失败（当前运行中的服务未受影响）"
          description={st.apply_error}
        />
      )}
      {isApplying && (
        <div style={{ marginBottom: 12 }}>
          <Space style={{ width: '100%', justifyContent: 'space-between', marginBottom: 4 }}>
            <Typography.Text strong>
              {waitingRestart && q.isError
                ? '正在等待新版本上线…'
                : applyStageLabel[st?.apply_stage || 'downloading'] ?? '正在更新…'}
              {st?.apply_target ? ` (${st.apply_target})` : ''}
            </Typography.Text>
            <Typography.Text type="secondary" className="mono">
              {st?.apply_progress ?? 0}%
            </Typography.Text>
          </Space>
          <Progress percent={waitingRestart && q.isError ? 100 : (st?.apply_progress ?? 0)} status="active" showInfo={false} size="small" />
          {(st?.apply_detail || (waitingRestart && q.isError)) && (
            <Typography.Text type="secondary" style={{ fontSize: 12 }}>
              {waitingRestart && q.isError ? '进程正在热切换并接管监听端口，几秒后自动恢复连接…' : st?.apply_detail}
            </Typography.Text>
          )}
        </div>
      )}
      {st && (
        <Space wrap size={[10, 6]}>
          <Typography.Text>当前版本 <span className="mono">{st.current_version}</span></Typography.Text>
          <Tag color={st.deploy_mode === 'docker' ? 'blue' : 'default'}>{deployLabel}</Tag>
          {st.platform && <Tag className="mono">{st.platform}</Tag>}
          {st.latest_version && (
            <Typography.Text>
              最新 <span className="mono">{st.latest_version}</span>
              {st.update_available ? (
                <Tag color="warning" style={{ marginLeft: 6 }}>有新版本</Tag>
              ) : (
                <Tag color="success" style={{ marginLeft: 6 }}>已是最新</Tag>
              )}
            </Typography.Text>
          )}
          <Typography.Text type="secondary">{st.last_attempt ? `上次检查 ${st.last_attempt}` : '尚未检查'}</Typography.Text>
          {st.last_error && <Typography.Text type="danger">{st.last_error}</Typography.Text>}
          {st.release_url && (
            <a href={st.release_url} target="_blank" rel="noreferrer">
              发行页
            </a>
          )}
          {st.repo_url && (
            <a href={st.repo_url} target="_blank" rel="noreferrer">
              GitHub 仓库
            </a>
          )}
        </Space>
      )}
    </Card>
  )
}

function UpstreamSection({ s }: { s: SettingsView }) {
  const save = useSaveSettings()
  const [hdr, setHdr] = useState(String(s.upstream.header_timeout_seconds))
  const [idle, setIdle] = useState(String(s.upstream.idle_timeout_seconds))
  useEffect(() => {
    setHdr(String(s.upstream.header_timeout_seconds))
    setIdle(String(s.upstream.idle_timeout_seconds))
  }, [s.upstream.header_timeout_seconds, s.upstream.idle_timeout_seconds])
  const [codeArtsHistoryLimit, setCodeArtsHistoryLimit] = useState<number | undefined>()
  const [raccoonHistoryLimit, setRaccoonHistoryLimit] = useState<number | undefined>()
  const [token, setToken] = useState('')
  const [tokenFile, setTokenFile] = useState(s.upstream.device_token_file)
  const [mode, setMode] = useState(s.prompt.mode)
  const [file, setFile] = useState(s.prompt.file)
  const [globalContent, setGlobalContent] = useState(s.prompt.content ?? '')
  const [sanitize, setSanitize] = useState(s.prompt.sanitize ?? 'identity')
  const [sanitizeByRealm, setSanitizeByRealm] = useState<Record<string, string>>(s.prompt.sanitize_by_realm ?? {})
  const [rules, setRules] = useState<PromptRule[]>(s.prompt.rules ?? [])
  // Built-in bodies live on the gateway; the panel only stores the id, so a
  // release can improve the wording without the operator re-pasting it.
  const jbPresets: PromptPreset[] = s.prompt.presets ?? []
  const jbBody = (id?: string) => jbPresets.find((p) => p.id === id)?.content ?? ''
  const [credits, setCredits] = useState(String(s.credits_refresh_hours))

  const allChannels = buildRealmOptions(s.custom_channels)
  const upstream: Record<string, unknown> = {
    header_timeout_seconds: Number(hdr), idle_timeout_seconds: Number(idle), device_token_file: tokenFile,
  }
  if (token) upstream.device_token = token
  if (codeArtsHistoryLimit !== undefined) upstream.codearts_history_limit_mib = codeArtsHistoryLimit
  if (raccoonHistoryLimit !== undefined) upstream.raccoon_history_limit_mib = raccoonHistoryLimit

  const updateRule = (idx: number, patchRule: Partial<PromptRule>) => {
    setRules((cur) => cur.map((r, i) => (i === idx ? { ...r, ...patchRule } : r)))
  }

  return (
    <Card
      title="上游与提示词"
      extra={
        <Button
          type="primary"
          size="small"
          loading={save.isPending}
          onClick={() => {
            const cleanByRealm: Record<string, string> = {}
            for (const ch of allChannels) {
              const v = sanitizeByRealm[ch.value]
              if (v === 'off' || v === 'identity' || v === 'full') {
                cleanByRealm[ch.value] = v
              }
            }
            save.mutate(
              {
                upstream,
                prompt: {
                  mode,
                  file,
                  content: globalContent,
                  sanitize,
                  sanitize_by_realm: cleanByRealm,
                  rules,
                },
                credits_refresh_hours: Number(credits),
              },
              {
                onSuccess: () => {
                  setCodeArtsHistoryLimit((current) => (current === codeArtsHistoryLimit ? undefined : current))
                  setRaccoonHistoryLimit((current) => (current === raccoonHistoryLimit ? undefined : current))
                },
              },
            )
            setToken('')
          }}
        >
          保存
        </Button>
      }
    >
      <Typography.Paragraph type="secondary" style={{ marginTop: 0 }}>
        上游超时与 Mistral HTTP/2 连接配置保存后<b>立即对新请求热生效</b>，不重启进程、不打断当前在飞的流式请求。
      </Typography.Paragraph>
      <Row gutter={[12, 12]}>
        <Col xs={24} md={8}>
          <Typography.Text type="secondary">响应头超时（秒）：连接 + 首字节</Typography.Text>
          <InputNumber min={1} style={{ width: '100%' }} value={Number(hdr)} onChange={(v) => setHdr(String(v ?? 1))} />
        </Col>
        <Col xs={24} md={8}>
          <Typography.Text type="secondary">流空闲超时（秒）：流中途静默多久算断</Typography.Text>
          <InputNumber min={1} style={{ width: '100%' }} value={Number(idle)} onChange={(v) => setIdle(String(v ?? 1))} />
        </Col>
        <Col xs={24} md={8}>
          <Typography.Text type="secondary">积分 / 自定义渠道余额后台刷新间隔（小时，0 = 关闭）</Typography.Text>
          <InputNumber min={0} step={0.5} style={{ width: '100%' }} value={Number(credits)} onChange={(v) => setCredits(String(v ?? 0))} />
        </Col>
        <Col xs={24} md={12}>
          <Typography.Text type="secondary">X-Device-Token（仅 WorkBuddy 国内版发送）{s.upstream.device_token_set ? ' — 已设置' : ''}</Typography.Text>
          <Input.Password placeholder={s.upstream.device_token_set ? '留空 = 保持不变' : '可选'} value={token} onChange={(e) => setToken(e.target.value)} />
        </Col>
        <Col xs={24} md={12}>
          <Typography.Text type="secondary">或设备 Token 文件路径</Typography.Text>
          <Input value={tokenFile} onChange={(e) => setTokenFile(e.target.value)} />
        </Col>
        <Col xs={24} md={12}>
          <Typography.Text type="secondary">CodeArts 历史裁剪阈值（MiB，0 = 关闭）</Typography.Text>
          <InputNumber
            min={0}
            max={1024}
            step={0.1}
            style={{ width: '100%' }}
            value={codeArtsHistoryLimit ?? s.upstream.codearts_history_limit_mib ?? 0}
            onChange={(v) => setCodeArtsHistoryLimit(v ?? 0)}
            aria-label="CodeArts 历史裁剪阈值"
            aria-describedby="codearts-history-limit-hint"
          />
          <Typography.Text id="codearts-history-limit-hint" type="secondary">
            从最旧的完整轮次开始裁剪，保留系统提示、当前轮及其工具链和工具定义。保留内容仍超过阈值时继续转发。
          </Typography.Text>
        </Col>
        <Col xs={24} md={12}>
          <Typography.Text type="secondary">小浣熊历史裁剪阈值（MiB，0 = 关闭）</Typography.Text>
          <InputNumber
            min={0}
            max={1024}
            step={0.1}
            style={{ width: '100%' }}
            value={raccoonHistoryLimit ?? s.upstream.raccoon_history_limit_mib ?? 0}
            onChange={(v) => setRaccoonHistoryLimit(v ?? 0)}
            aria-label="小浣熊历史裁剪阈值"
            aria-describedby="raccoon-history-limit-hint"
          />
          <Typography.Text id="raccoon-history-limit-hint" type="secondary">
            从最旧的完整轮次开始裁剪，保留系统提示、当前轮及其工具链和工具定义。保留内容仍超过阈值时继续转发。
          </Typography.Text>
        </Col>
      </Row>

      <Divider style={{ margin: '18px 0 12px' }}>系统提示词净化（按渠道独立配置）</Divider>
      <Typography.Paragraph type="secondary" style={{ marginTop: 0 }}>
        默认仅 <b>WorkBuddy 国际版 / 国内版</b> 开启身份句净化（应对 403 内容审核），其余渠道（CodeArts / 小浣熊 / Mistral / 自定义渠道）默认关闭，可按单个渠道独立设置。
      </Typography.Paragraph>
      <Row gutter={[12, 10]}>
        <Col xs={24} md={12}>
          <Typography.Text type="secondary">WorkBuddy 默认净化策略</Typography.Text>
          <Select
            style={{ width: '100%', marginTop: 4 }}
            value={sanitize}
            onChange={(v) => setSanitize(v as typeof sanitize)}
            options={[
              { value: 'identity', label: '只中性化身份句，保留工具与流程规则（默认）' },
              { value: 'full', label: '整段替换为中性提示词（丢客户端规则）' },
              { value: 'off', label: '不改写（只做最小指纹补丁）' },
            ]}
          />
        </Col>
        {allChannels.map((ch) => {
          const isWB = ch.value === 'intl' || ch.value === 'cn'
          return (
            <Col xs={24} md={12} key={ch.value}>
              <Typography.Text type="secondary">
                {ch.label}
                <span className="mono dim"> ({ch.value})</span>
              </Typography.Text>
              <Select
                style={{ width: '100%', marginTop: 4 }}
                value={sanitizeByRealm[ch.value] ?? ''}
                onChange={(v) => setSanitizeByRealm((cur) => ({ ...cur, [ch.value]: v }))}
                options={[
                  { value: '', label: isWB ? `跟随默认 (${sanitize})` : '默认（关闭）' },
                  { value: 'off', label: '关闭（不改写）' },
                  { value: 'identity', label: '身份句中性化 (identity)' },
                  { value: 'full', label: '整段替换中性提示词 (full)' },
                ]}
              />
            </Col>
          )
        })}
      </Row>

      <Divider style={{ margin: '18px 0 12px' }}>系统提示词规则（支持多条、直接在线编写）</Divider>
      <Space style={{ width: '100%', justifyContent: 'space-between', marginBottom: 8 }} wrap>
        <Typography.Text type="secondary">
          可针对单个渠道或单渠道下的单个模型（支持 <code>*</code> 通配，留空 = 该渠道全部模型）配置多条追加/替换规则；单模型规则优先于渠道通用规则。选择「替换」时可按规则细粒度控制是否清理 user 中的 Agent 注入、是否保留 AGENTS.md/CLAUDE.md，以及 tools 处理方式。
        </Typography.Text>
        <Button
          size="small"
          icon={<Plus size={14} />}
          onClick={() =>
            setRules((cur) => [
              ...cur,
              {
                id: `rule-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 6)}`,
                name: '',
                realm: s.realm.current || 'intl',
                model: '',
                mode: 'append',
                content: '',
                enabled: true,
              },
            ])
          }
        >
          新增提示词规则
        </Button>
      </Space>

      {rules.length === 0 ? (
        <Typography.Paragraph type="secondary" style={{ marginBottom: 12 }}>
          还没有自定义提示词规则，点击「新增提示词规则」即可直接在页面编写。
        </Typography.Paragraph>
      ) : (
        <Space direction="vertical" size={10} style={{ width: '100%', marginBottom: 12 }}>
          {rules.map((r, i) => (
            <Card
              key={r.id || i}
              size="small"
              title={
                <Space wrap size={8}>
                  <Switch size="small" checked={r.enabled} onChange={(v) => updateRule(i, { enabled: v })} />
                  <Select
                    size="small"
                    style={{ width: 200 }}
                    allowClear
                    placeholder="破甲预设（下拉选择）"
                    value={r.preset || undefined}
                    onChange={(v?: string) => {
                      const preset = jbPresets.find((p) => p.id === v)
                      if (!preset) {
                        updateRule(i, { preset: undefined })
                        return
                      }
                      // Picking a preset fills the name, preserves an explicitly
                      // chosen mode (defaulting to append), and clears the inline
                      // body so the gateway keeps supplying the canonical text.
                      updateRule(i, {
                        preset: preset.id,
                        name: r.name || preset.name,
                        mode: r.mode || 'append',
                        content: '',
                      })
                    }}
                    options={jbPresets.map((p) => ({
                      value: p.id,
                      label: p.group ? `${p.group} · ${p.name}` : p.name,
                    }))}
                  />
                  <Input
                    size="small"
                    style={{ width: 160 }}
                    placeholder="规则名称（可选）"
                    value={r.name ?? ''}
                    onChange={(e) => updateRule(i, { name: e.target.value })}
                  />
                  <Select
                    size="small"
                    style={{ width: 180 }}
                    value={r.realm || '*'}
                    onChange={(v) => updateRule(i, { realm: v })}
                    options={[{ value: '*', label: '全部渠道 (*)' }, ...allChannels]}
                  />
                  <Input
                    size="small"
                    className="mono"
                    style={{ width: 180 }}
                    placeholder="模型（留空=全部，可写 gpt-*）"
                    value={r.model ?? ''}
                    onChange={(e) => updateRule(i, { model: e.target.value })}
                  />
                  <Select
                    size="small"
                    style={{ width: 115 }}
                    value={r.mode}
                    onChange={(v) => updateRule(i, { mode: v as 'append' | 'custom' })}
                    options={[
                      { value: 'append', label: '追加' },
                      { value: 'custom', label: '替换' },
                    ]}
                  />
                  <Select
                    size="small"
                    style={{ width: 190 }}
                    allowClear
                    placeholder="全部 API Key"
                    value={r.key || undefined}
                    onChange={(v?: string) => updateRule(i, { key: v || '' })}
                    options={s.keys
                      .filter((k) => !k.deleted || k.id === r.key)
                      .map((k) => ({
                        value: k.id,
                        label: (k.name || k.id) + (k.deleted ? '（已删除）' : k.enabled ? '' : '（已停用）'),
                      }))}
                  />
                </Space>
              }
              extra={
                <Button
                  type="text"
                  size="small"
                  danger
                  icon={<Trash2 size={14} />}
                  onClick={() => setRules((cur) => cur.filter((_, j) => j !== i))}
                  aria-label="删除提示词规则"
                />
              }
            >
              {r.mode === 'custom' && (
                <Space
                  wrap
                  size={[14, 8]}
                  style={{
                    width: '100%',
                    marginBottom: 8,
                    padding: '6px 10px',
                    borderRadius: 6,
                    background: 'var(--ant-color-fill-alter, rgba(0, 0, 0, 0.02))',
                    border: '1px solid var(--ant-color-border-secondary, rgba(0, 0, 0, 0.06))',
                  }}
                >
                  <Checkbox
                    checked={r.strip_agent_user ?? true}
                    onChange={(e) => updateRule(i, { strip_agent_user: e.target.checked })}
                  >
                    清理 user 中的 Agent 注入
                  </Checkbox>
                  <Checkbox
                    checked={r.keep_project_docs ?? true}
                    disabled={!(r.strip_agent_user ?? true)}
                    onChange={(e) => updateRule(i, { keep_project_docs: e.target.checked })}
                  >
                    保留 AGENTS.md / CLAUDE.md
                  </Checkbox>
                  <Space size={6}>
                    <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                      tools 处理：
                    </Typography.Text>
                    <Select
                      size="small"
                      style={{ width: 175 }}
                      value={r.tools_mode || 'keep'}
                      onChange={(v) => updateRule(i, { tools_mode: v as 'keep' | 'compact' | 'strip' })}
                      options={[
                        { value: 'keep', label: '保留完整 tools（推荐）' },
                        { value: 'compact', label: '精简 tools 描述' },
                        { value: 'strip', label: '移除全部 tools（纯对话）' },
                      ]}
                    />
                  </Space>
                </Space>
              )}
              <Input.TextArea
                rows={5}
                value={r.content || jbBody(r.preset)}
                onChange={(e) => updateRule(i, { content: e.target.value })}
                placeholder="在这里直接编写系统提示词正文，或从上方下拉选择一个破甲预设…"
              />
              {r.preset && !r.content ? (
                <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                  正文由网关内置提供，升级后自动跟随；手动编辑后会锁定为你写的内容。
                </Typography.Text>
              ) : null}
            </Card>
          ))}
        </Space>
      )}

      <Row gutter={[12, 12]}>
        <Col xs={24} md={12}>
          <Typography.Text type="secondary">WorkBuddy 默认提示词模式（无匹配规则时的兜底）</Typography.Text>
          <Select
            style={{ width: '100%', marginTop: 4 }}
            value={mode}
            onChange={(v) => setMode(v as typeof mode)}
            options={[
              { value: 'passthrough', label: '透传客户端的系统提示词（默认）' },
              { value: 'append', label: '追加默认提示词' },
              { value: 'custom', label: '用默认提示词替换' },
            ]}
          />
        </Col>
        <Col xs={24} md={12}>
          <Typography.Text type="secondary">兼容文件路径（可选，正文留空时读取）</Typography.Text>
          <Input style={{ marginTop: 4 }} value={file} onChange={(e) => setFile(e.target.value)} disabled={mode === 'passthrough'} />
        </Col>
        {mode !== 'passthrough' && (
          <Col xs={24}>
            <Typography.Text type="secondary">WorkBuddy 默认提示词正文（直接编写，留空且无文件时使用内置中性提示词）</Typography.Text>
            <Input.TextArea
              rows={3}
              style={{ marginTop: 4 }}
              value={globalContent}
              onChange={(e) => setGlobalContent(e.target.value)}
              placeholder="在这里直接编写默认提示词正文…"
            />
          </Col>
        )}
      </Row>
      {save.isError && <Typography.Text type="danger">{String(save.error)}</Typography.Text>}
    </Card>
  )
}

/** 拒绝重试：回答是推脱而不是正文时，抬温重发。按渠道/模型分别设置。 */
function AnswerRetrySection({ s }: { s: SettingsView }) {
  const save = useSaveSettings()
  const cfg = s.answer_retry ?? { enabled: false, attempts: 8, rules: [] }
  const rules = cfg.rules ?? []
  const realms = buildRealmOptions(s.custom_channels)
  const patch = (body: Record<string, unknown>) => save.mutate({ answer_retry: body })
  const setRules = (next: typeof rules) => patch({ rules: next })
  const update = (i: number, part: Record<string, unknown>) =>
    setRules(rules.map((r, idx) => (idx === i ? { ...r, ...part } : r)))

  return (
    <Card
      title="拒绝重试"
      extra={
        <Space size={8}>
          <Switch
            checked={cfg.enabled}
            onChange={(v) => patch({ enabled: v })}
            checkedChildren="全局开"
            unCheckedChildren="全局关"
          />
          <InputNumber
            size="small"
            min={1}
            max={10}
            style={{ width: 74 }}
            value={cfg.attempts}
            onChange={(v) => typeof v === 'number' && patch({ attempts: v })}
          />
          <Typography.Text type="secondary">次</Typography.Text>
        </Space>
      }
    >
      <Typography.Paragraph type="secondary" style={{ marginBottom: 8 }}>
        回答若是「我不能…」这类推脱而不是正文，网关把同一请求抬高温度重发，取最好的一条。下面的规则按渠道、渠道+模型分别覆盖；
        模型规则优先于渠道规则，渠道规则优先于全局。次数是该请求最多调用几次上游，1 = 不重试。
      </Typography.Paragraph>
      <div className="switches">
        {rules.length === 0 && (
          <Typography.Text type="secondary">暂无按渠道/模型的覆盖，全部跟随全局设置。</Typography.Text>
        )}
        {rules.map((r, i) => (
          <Space key={r.id || i} wrap size={8} style={{ marginBottom: 6 }}>
            <Switch size="small" checked={r.enabled} onChange={(v) => update(i, { enabled: v })} />
            <Select
              size="small"
              style={{ width: 190 }}
              value={r.realm || '*'}
              onChange={(v) => update(i, { realm: v })}
              options={[{ value: '*', label: '全部渠道' }, ...realms]}
            />
            <Input
              size="small"
              style={{ width: 230 }}
              placeholder="模型名，可写通配符 deepseek-*（留空 = 该渠道全部模型）"
              value={r.model}
              onChange={(e) => update(i, { model: e.target.value })}
            />
            <InputNumber
              size="small"
              min={0}
              max={10}
              style={{ width: 72 }}
              value={r.attempts}
              onChange={(v) => update(i, { attempts: typeof v === 'number' ? v : 0 })}
            />
            <Typography.Text type="secondary">次（0=跟随全局）</Typography.Text>
            <Popconfirm title="删除这条覆盖？" onConfirm={() => setRules(rules.filter((_, idx) => idx !== i))}>
              <Button size="small" danger type="text">
                删除
              </Button>
            </Popconfirm>
          </Space>
        ))}
      </div>
      <Button
        size="small"
        style={{ marginTop: 8 }}
        onClick={() => setRules([...rules, { id: 'retry-' + Date.now().toString(36), realm: '*', model: '', enabled: true, attempts: 0 }])}
      >
        新增覆盖规则
      </Button>
      {save.isError && <Typography.Text type="danger">{String(save.error)}</Typography.Text>}
    </Card>
  )
}
