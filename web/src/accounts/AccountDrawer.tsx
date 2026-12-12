import { useEffect, useState } from 'react'
import { Flame } from 'lucide-react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Alert,
  Button,
  Descriptions,
  Divider,
  Drawer,
  Input,
  InputNumber,
  Popconfirm,
  Progress,
  Segmented,
  Select,
  Space,
  Switch,
  Tag,
  Typography,
} from 'antd'
import { del, get, patch, post, type Account, type ActionResult, type Job, type SettingsView } from '../api'
import { applyPatch } from '../events'
import { credit, getRealmLabel, isBuiltInRealm, num, span, statusLabel, tokens, until, usd } from '../format'
import { JobToast } from './BatchBar'

// Why a model window is running, as recorded by the gateway.
const REASON_LABEL: Record<string, string> = {
  soft: '上游限流',
  cap: '额度窗口',
  entitlement: '无权限',
  shared: '其他副本',
  manual: '手动',
}

const REFRESH_LABEL: Record<string, string> = {
  access_token_rejected: '上游拒绝当前 STS 凭据',
  refresh_in_progress: '正在刷新 STS 凭据',
  sts_rate_limited: 'STS 刷新限流',
  refresh_token_used: '刷新令牌已被使用',
  refresh_token_expired: '刷新令牌已过期',
  refresh_token_rejected: '刷新令牌被拒绝',
  refresh_binding_rejected: 'OAuth 绑定不匹配',
  refresh_outcome_unknown: '刷新结果未能确认，请重新登录',
  refresh_token_not_rotated: 'STS 未返回新的刷新令牌',
  invalid_refreshed_credentials: 'STS 返回的签名凭据不完整或已过期',
  missing_refresh_token: '缺少刷新令牌',
  missing_pkce_verifier: '缺少 PKCE verifier',
  invalid_dpop_key: 'DPoP 私钥缺失或无效',
}

const actionLabel: Record<string, string> = {
  prewarm: '预热 ACP',
  credits: '刷新积分',
  checkin: '签到',
  'report-activity': '活跃上报',
  'daily-chat': '每日活跃',
  'daily-chat-web': '网页活跃',
  'sync-profile': '同步昵称',
  test: '测试账号',
}

const PRODUCTS = [
  { value: 'workbuddy', label: '桌面端 (workbuddy)' },
  { value: 'vscode', label: 'VSCode 扩展' },
  { value: 'cli', label: 'CodeBuddy CLI' },
]

/** Check-in stamp: unix seconds on the Huawei channel, a formatted string on WorkBuddy. */
function checkinAt(v?: string | number): string {
  if (v == null || v === '') return ''
  if (typeof v === 'number') return new Date(v * 1000).toLocaleString()
  return v
}

export function AccountDrawer({ uid, onClose }: { uid: string; onClose: () => void }) {
  const qc = useQueryClient()
  const q = useQuery({
    queryKey: ['account', uid], queryFn: () => get<Account>(`/api/v2/accounts/${uid}`),
    refetchInterval: ({ state }) => state.data?.realm === 'mistral-vibe' ? 30_000 : false,
  })
  const settingsQ = useQuery({ queryKey: ['settings'], queryFn: () => get<SettingsView>('/api/v2/settings'), retry: false })
  const customChannels = settingsQ.data?.custom_channels
  const a = q.data
  const [form, setForm] = useState({ enabled: true, tasks: true, weight: 1, maxInflight: 0, note: '', models: '', proxySlot: '', product: 'workbuddy', baseUrl: '' })
  const [dirty, setDirty] = useState(false)
  const [job, setJob] = useState<string | null>(null)
  const [busy, setBusy] = useState('')
  const [result, setResult] = useState<{ name: string; ok: boolean; text: string } | null>(null)
  const [testModel, setTestModel] = useState('')
  // mistral / custom: rotating an opaque API key is the only repair besides deleting the
  // account, so the drawer carries the input instead of forcing a re-import.
  const [newKey, setNewKey] = useState('')
  const [savingKey, setSavingKey] = useState(false)
  const [keyFeedback, setKeyFeedback] = useState<{ ok: boolean; text: string } | null>(null)
  const isCustom = !!a && !isBuiltInRealm(a.realm)
  const creditLabel = isCustom ? '刷新余额' : a?.realm === 'mistral' || a?.realm === 'mistral-vibe' ? '刷新额度' : '刷新积分'
  const canEditProduct = a?.realm === 'intl' || a?.realm === 'cn'

  useEffect(() => {
    if (a && !dirty) {
      setForm({
        enabled: a.enabled,
        tasks: a.tasks_enabled,
        weight: a.weight,
        maxInflight: a.max_inflight ?? 0,
        note: a.note,
        models: (a.disabled_models ?? []).join(', '),
        proxySlot: a.proxy_slot,
        product: a.product,
        baseUrl: a.base_url ?? '',
      })
    }
  }, [a, dirty])

  const save = useMutation({
    mutationFn: () =>
      patch<Account>(`/api/v2/accounts/${uid}`, {
        enabled: form.enabled,
        tasks_enabled: form.tasks,
        weight: Number(form.weight),
        max_inflight: Number(form.maxInflight),
        note: form.note,
        disabled_models: form.models.split(/[,\s]+/).filter(Boolean),
        proxy_slot: form.proxySlot,
        ...(canEditProduct && form.product !== a?.product ? { product: form.product } : {}),
        ...(isCustom && form.baseUrl.trim() !== (a?.base_url ?? '') ? { base_url: form.baseUrl.trim() } : {}),
      }),
    onSuccess: (acc) => {
      setDirty(false)
      qc.setQueryData(['account', uid], acc)
      applyPatch(qc, { accounts: [acc] })
    },
  })
  const act = async (action: string, confirm = false) => {
    const j = await post<Job>('/api/v2/accounts/batch', { action, uids: [uid], confirm })
    qc.setQueryData(['job', j.id], j)
    setJob(j.id)
  }
  const runAction = async (name: string) => {
    setBusy(name)
    setResult(null)
    try {
      const body = name === 'test' && testModel.trim() ? { model: testModel.trim() } : {}
      const r = await post<ActionResult>(`/api/v2/accounts/${uid}/actions/${name}`, body)
      const ok = r.ok !== false && !r.error
      let text = ok ? r.reply || r.msg || '成功' : r.error || r.msg || '失败'
      // Name the model the probe sent. "HTTP 404" alone leaves the operator
      // guessing which field the gateway used when the input was left empty.
      if (name === 'test' && r.model) text += ` · 模型 ${r.model}`
      if (r.elapsed_ms) text += ` · ${r.elapsed_ms} ms`
      if (r.status) text += ` · HTTP ${r.status}`
      if (r.restricted) text += ' · 已被上游风控'
      if (r.network) text += ' · 网络不通'
      setResult({ name, ok, text })
      if (ok) {
        qc.invalidateQueries({ queryKey: ['account', uid] })
        qc.invalidateQueries({ queryKey: ['accounts'] })
        qc.invalidateQueries({ queryKey: ['accounts-summary'] })
      }
    } catch (e) {
      setResult({ name, ok: false, text: (e as Error).message })
    } finally {
      setBusy('')
    }
  }
  const remove = useMutation({
    mutationFn: () => del(`/api/v2/accounts/${uid}`),
    onSuccess: () => {
      applyPatch(qc, { removed: [uid] })
      onClose()
    },
  })
  // Which monthly allowance a mistral key spends: written through the batch
  // action so the pool picks it up on the next request, without a restart.
  const setScope = async (scope: string) => {
    await post('/api/v2/accounts/batch', { action: 'set_mistral_scope', uids: [uid], params: { scope } })
    await qc.invalidateQueries({ queryKey: ['account', uid] })
    await qc.invalidateQueries({ queryKey: ['accounts'] })
    await qc.invalidateQueries({ queryKey: ['accounts-summary'] })
  }
  const set = <K extends keyof typeof form>(k: K, v: (typeof form)[K]) => {
    setForm((f) => ({ ...f, [k]: v }))
    setDirty(true)
  }

  const statusColor = a?.status === 'ready' ? 'success' : a?.status === 'cooling' || a?.status === 'expiring' ? 'warning' : 'error'

  return (
    <>
      <Drawer
        open
        width={440}
        onClose={onClose}
        destroyOnHidden={false}
        title={
          <div style={{ minWidth: 0 }}>
            <b>{a?.nickname ?? '账号详情'}</b>
            <div className="mono dim" style={{ fontSize: 11 }}>
              {uid}
            </div>
          </div>
        }
        extra={a && <Tag color={statusColor}>{statusLabel[a.status] ?? a.status}</Tag>}
        footer={
          <Space style={{ width: '100%', justifyContent: 'flex-end' }}>
            {save.isError && <Typography.Text type="danger">{String(save.error)}</Typography.Text>}
            <Button onClick={onClose}>关闭</Button>
            <Button type="primary" disabled={!dirty} loading={save.isPending} onClick={() => save.mutate()}>
              保存
            </Button>
          </Space>
        }
      >
        {q.isError && <Alert type="error" showIcon message={String(q.error)} />}
        {a && (
          <Space direction="vertical" size={12} style={{ width: '100%' }}>
            <Space>
              <Switch size="small" checked={form.enabled} onChange={(v) => set('enabled', v)} />
              <Typography.Text>参与调度</Typography.Text>
            </Space>
            {!isCustom && (
              <Space>
                <Switch size="small" checked={form.tasks} onChange={(v) => set('tasks', v)} />
                <Typography.Text>{a.realm === 'mistral-vibe' ? '自动预热 ACP 与定时刷新额度' : '参与定时任务（签到 / 活跃上报 / 每日对话 / 保活）'}</Typography.Text>
              </Space>
            )}
            <div>
              <Typography.Text type="secondary">权重（1–100）</Typography.Text>
              <InputNumber min={1} max={100} style={{ width: '100%' }} value={form.weight} onChange={(v) => set('weight', v ?? 1)} />
            </div>
            <div>
              <Typography.Text type="secondary">
                单账号并发上限（0 = 继承渠道默认
                {a.effective_max_inflight != null ? `，当前生效 ${a.effective_max_inflight || '不限'}` : ''}）
              </Typography.Text>
              <InputNumber
                min={0}
                max={10000}
                style={{ width: '100%' }}
                value={form.maxInflight}
                onChange={(v) => set('maxInflight', v ?? 0)}
              />
            </div>
            {isCustom && (
              <>
                <div>
                  <Typography.Text type="secondary">Base URL</Typography.Text>
                  <Input className="mono" value={form.baseUrl} onChange={(e) => set('baseUrl', e.target.value)} placeholder="https://zako.abq.asia" />
                </div>
                <div>
                  <Typography.Text type="secondary">更换 API Key</Typography.Text>
                  <Space.Compact style={{ width: '100%', marginTop: 4 }}>
                    <Input.Password
                      className="mono"
                      placeholder="粘贴新 API Key"
                      value={newKey}
                      onChange={(e) => setNewKey(e.target.value)}
                      autoComplete="off"
                    />
                    <Button
                      size="small"
                      disabled={!newKey.trim()}
                      loading={savingKey}
                      onClick={async () => {
                        setSavingKey(true)
                        setKeyFeedback(null)
                        try {
                          await patch(`/api/v2/accounts/${uid}`, { api_key: newKey.trim() })
                          setNewKey('')
                          setKeyFeedback({ ok: true, text: 'API Key 已更新并清除冷却' })
                          await qc.invalidateQueries({ queryKey: ['account', uid] })
                          await qc.invalidateQueries({ queryKey: ['accounts'] })
                        } catch (e) {
                          setKeyFeedback({ ok: false, text: String(e) })
                        } finally {
                          setSavingKey(false)
                        }
                      }}
                    >
                      换 Key
                    </Button>
                  </Space.Compact>
                  {keyFeedback && (
                    <Typography.Text type={keyFeedback.ok ? 'success' : 'danger'} style={{ fontSize: 12, display: 'block', marginTop: 4 }}>
                      {keyFeedback.text}
                    </Typography.Text>
                  )}
                </div>
              </>
            )}
            <div>
              <Typography.Text type="secondary">备注</Typography.Text>
              <Input maxLength={200} value={form.note} onChange={(e) => set('note', e.target.value)} />
            </div>
            <div>
              <Typography.Text type="secondary">禁用的模型（逗号分隔，精确匹配）</Typography.Text>
              <Input value={form.models} onChange={(e) => set('models', e.target.value)} placeholder="gpt-5.5, grok-4.7" />
            </div>
            <div>
              <Typography.Text type="secondary">代理槽</Typography.Text>
              <Input value={form.proxySlot} onChange={(e) => set('proxySlot', e.target.value)} />
            </div>
            {canEditProduct && (
              <div>
                <Typography.Text type="secondary">出站身份</Typography.Text>
                <Select style={{ width: '100%' }} value={form.product} onChange={(v) => set('product', v)} options={PRODUCTS} />
              </div>
            )}

            {a.realm === 'mistral' && a.mistral && (() => {
              const m = a.mistral
              return (
              <div>
                {/* The heading carries the contract in its own words (a USD
                    allowance, not credits) so the block is unmistakable next to
                    the credit info every other channel shows. */}
                <Space size={6} wrap style={{ marginBottom: 2 }}>
                  <Typography.Text type="secondary">Mistral 额度（USD，每月 1 日刷新）</Typography.Text>
                  {m.official ? <Tag color="green">官方实时</Tag> : <Tag>本地估算</Tag>}
                  {m.plan && <Tag color="blue">{m.plan}</Tag>}
                  {m.payg_enabled && <Tag color="purple">PAYG</Tag>}
                  {/* Both allowances are live: the outbound body carries the
                      metadata block the official client sends, so the upstream
                      bills the Vibe side (measured 2026-11-30: gateway chat moved
                      vibe_budget and left api_budget at 0). */}
                  <Tag color="cyan" title="出站请求带 vibe-acp 同款 metadata，上游按 Vibe 额度计费">
                    双额度可用
                  </Tag>
                </Space>
                <div style={{ marginTop: 6 }}>
                  <Space size={6} wrap>
                    <Segmented
                      value={m.scope}
                      onChange={(v) => setScope(String(v))}
                      options={[
                        { value: 'vibe', label: 'Vibe $300' },
                        { value: 'studio', label: '直连 $30' },
                      ]}
                    />
                    {m.exhausted ? (
                      <Tag color="error">已用尽 · {new Date(m.refresh_at * 1000).toLocaleDateString()} 刷新</Tag>
                    ) : (
                      <Tag color="processing">剩余 {usd(m.left_usd)}</Tag>
                    )}
                    {/* The reason is set on the record, not sent to the log:
                        show it as the upstream phrased it, and name the
                        placeholder when the verdict carried no message. */}
                    {m.rejected && (
                      <Tag color="error">
                        {m.rejected === 'Key 被上游拒绝' ? '上游拒绝该 Key（未给出原因）' : `上游拒绝：${m.rejected}`}
                      </Tag>
                    )}
                  </Space>
                </div>
                <Progress
                  percent={Math.min(100, Math.round(m.used_pct))}
                  size="small"
                  status={m.exhausted ? 'exception' : 'normal'}
                  format={() => `${usd(m.spent_usd)} / ${usd(m.face_usd, m.face_usd >= 10 && Number.isInteger(m.face_usd) ? 0 : 2)}`}
                />
                {m.official && (m.vibe_official || m.api_official) && (
                  <Typography.Paragraph type="secondary" style={{ fontSize: 12, margin: '4px 0' }}>
                    {[
                      m.vibe_official
                        ? `官方 Vibe：剩 ${usd(m.vibe_official.remaining_usd)} / ${usd(m.vibe_official.initial_budget, 0)}（已用 ${m.vibe_official.usage_percentage}%）`
                        : '',
                      m.api_official
                        ? `官方直连：剩 ${usd(m.api_official.remaining_usd)} / ${usd(m.api_official.initial_budget, 0)}（已用 ${m.api_official.usage_percentage}%）`
                        : '',
                    ]
                      .filter(Boolean)
                      .join(' · ')}
                  </Typography.Paragraph>
                )}
                <Typography.Paragraph type="secondary" style={{ fontSize: 12, margin: 0 }}>
                  Vibe 额度用尽后网关优先改用直连额度继续服务，两份都为空才冷却到月初。切换后这里随之更新。
                </Typography.Paragraph>
                <Space.Compact style={{ width: '100%', marginTop: 8 }}>
                  <Input.Password
                    className="mono"
                    placeholder="换一把 Key（mstrl_…，留空不动）"
                    value={newKey}
                    onChange={(e) => setNewKey(e.target.value)}
                    autoComplete="off"
                  />
                  <Button
                    size="small"
                    disabled={!newKey.trim()}
                    loading={savingKey}
                    onClick={async () => {
                      setSavingKey(true)
                      try {
                        await patch(`/api/v2/accounts/${uid}`, { mistral_key: newKey.trim(), mistral_scope: m.scope })
                        setNewKey('')
                        await qc.invalidateQueries({ queryKey: ['account', uid] })
                        await qc.invalidateQueries({ queryKey: ['accounts'] })
                      } finally {
                        setSavingKey(false)
                      }
                    }}
                  >
                    换 Key
                  </Button>
                </Space.Compact>
              </div>
              )
            })()}

            <Divider style={{ margin: '4px 0' }} />
            <Descriptions
              size="small"
              column={1}
              items={[
                { key: 'realm', label: '区域', children: getRealmLabel(a.realm, customChannels) },
                { key: 'expires', label: 'Token 有效期', children: until(a.expires_at) },
                { key: 'today', label: '今日', children: `${num(a.today.requests)} 次 · ${tokens(a.today.tokens)} tokens` },
                ...(a.realm === 'mistral-vibe' ? [{
                  key: 'vibe-budget', label: '月额度',
                  children: a.credits?.remain != null && a.credits.total != null && a.credits.total > 0 ? (
                    <Space orientation="vertical" size={2} style={{ width: '100%' }}>
                      <span>{a.credits.platform} · {a.credits.plan || '月度套餐'}{a.credits.payg && ' · 已开通按量付费'}</span>
                      <span className="mono">剩余 {a.credits.remain.toFixed(2)} / {a.credits.total.toFixed(2)} {a.credits.unit}</span>
                      <Progress size="small" showInfo={false} percent={Math.min(100, 100 * a.credits.remain / a.credits.total)} />
                      {a.credits.reset && <span>{new Date(a.credits.reset).toLocaleString()} 重置</span>}
                      {a.credits.other_budget && <>
                        <span>{a.credits.other_budget.platform}{a.credits.other_budget.payg && ' · 已开通按量付费'}</span>
                        <span className="mono">剩余 {a.credits.other_budget.remain.toFixed(2)} / {a.credits.other_budget.total.toFixed(2)} {a.credits.other_budget.unit}</span>
                        <Progress size="small" showInfo={false} percent={Math.min(100, 100 * a.credits.other_budget.remain / a.credits.other_budget.total)} />
                        {a.credits.other_budget.reset && <span>{new Date(a.credits.other_budget.reset).toLocaleString()} 重置</span>}
                      </>}
                      {a.credits.studio_status && <span>Studio 直连：{a.credits.studio_status}{a.credits.studio_uid && ` · ${a.credits.studio_uid}`}</span>}
                      {a.credits.updated_at && <Typography.Text type="secondary">更新于 {new Date(a.credits.updated_at * 1000).toLocaleString()}</Typography.Text>}
                    </Space>
                  ) : '尚未获取',
                }] : []),
                ...(a.realm !== 'mistral-vibe' && a.credits && (a.credits.remain != null || a.credits.total != null || a.credits.unlimited)
                  ? [
                      {
                        key: 'credits',
                        label: isCustom || a.credits.unit === 'USD' ? '余额（USD）' : '积分',
                        children: isCustom || a.credits.unit === 'USD' ? (
                          <span>
                            {a.credits.unlimited ? (
                              <Tag color="green">无限额度</Tag>
                            ) : a.credits.total != null && a.credits.total > 0 ? (
                              <span className="mono">{`${usd(a.credits.remain ?? 0)} / ${usd(a.credits.total)}`}</span>
                            ) : (
                              <span className="mono">{usd(a.credits.remain ?? 0)}</span>
                            )}
                            {a.credits.platform ? <Tag style={{ marginLeft: 6 }}>{a.credits.platform}</Tag> : null}
                            {a.credits.plan ? ` · ${a.credits.plan}` : ''}
                          </span>
                        ) : (
                          <span>
                            {a.credits.total != null
                              ? `${credit(a.credits.remain)} / ${credit(a.credits.total)}`
                              : `${credit(a.credits.remain)}${a.credits.unit ? ` ${a.credits.unit}` : ''}`}
                            {a.credits.plan ? ` · ${a.credits.plan}` : ''}
                            {a.credits.reset ? ` · ${a.credits.reset} 重置` : ''}
                            {a.credits.wallets && a.credits.wallets.length > 0
                              ? ` · ${a.credits.wallets
                                  .filter((w) => w.balance)
                                  .map((w) => `${w.displayName ?? w.type} ${w.balance}`)
                                  .join(' / ')}`
                              : ''}
                          </span>
                        ),
                      },
                    ]
                  : []),
                ...(a.checkin
                  ? [
                      {
                        key: 'checkin',
                        label: a.realm === 'codearts' || a.realm === 'raccoon' ? '签到 / 积分' : '签到',
                        children: (
                          <span title={checkinAt(a.checkin.at)}>
                            {a.checkin.ok === false ? '⏳ ' : '✓ '}
                            {a.checkin.message || (a.checkin.ok === false ? '未成功' : '已签到')}
                            {a.checkin.credits ? `（+${credit(a.checkin.credits)}）` : ''}
                            {a.checkin.at ? ` · ${checkinAt(a.checkin.at)}` : ''}
                          </span>
                        ),
                      },
                    ]
                  : []),
                { key: 'inflight', label: '进行中', children: String(a.inflight) },
                ...(a.cooldown_for ? [{ key: 'cool', label: '冷却', children: `剩余 ${span(a.cooldown_for)}` }] : []),
                ...(a.unavailable_reason ? [{ key: 'reason', label: '当前不可用', children: <Typography.Text type="warning">{a.unavailable_reason}</Typography.Text> }] : []),
                ...(a.restricted_for ? [{ key: 'restricted', label: '风控限制', children: `剩余 ${span(a.restricted_for)}` }] : []),
                ...(a.refresh ? [{
                  key: 'refresh',
                  label: '凭据刷新',
                  children: [
                    REFRESH_LABEL[a.refresh.last_error] || a.refresh.last_error,
                    a.refresh.failures > 0 ? `连续失败 ${a.refresh.failures} 次` : '',
                    a.refresh.next_try ? `下次可重试 ${checkinAt(a.refresh.next_try)}` : '',
                  ].filter(Boolean).join(' · '),
                }] : []),
                { key: 'machine', label: '机器码', children: <span className="mono">{a.machine_id}</span> },
                { key: 'session', label: '会话 ID', children: <span className="mono">{a.session_id}</span> },
                { key: 'source', label: '来源', children: `${a.source}${a.enterprise_id ? ` · 企业 ${a.enterprise_id}` : ''}` },
              ]}
            />

            {a.model_cooldowns && a.model_cooldowns.length > 0 && (
              <div>
                <Typography.Text type="secondary">受限模型</Typography.Text>
                <div style={{ marginTop: 4 }}>
                  <Space wrap size={4}>
                    {a.model_cooldowns.map((m) => (
                      <Tag key={m.model} color="warning" title={m.reason ? REASON_LABEL[m.reason] ?? m.reason : undefined}>
                        {m.model} · {span(m.expires_at - Date.now() / 1000)}
                        {m.reason ? ` · ${REASON_LABEL[m.reason] ?? m.reason}` : ''}
                      </Tag>
                    ))}
                  </Space>
                </div>
              </div>
            )}

            <Divider style={{ margin: '4px 0' }}>账号操作</Divider>
            <Space wrap size={[6, 6]}>
              {a.realm === 'mistral-vibe' && (
                <Button size="small" title="提前启动无工具的空会话，不发送模型请求" icon={<Flame size={14} />} loading={busy === 'prewarm'} disabled={!!busy || !a.enabled} onClick={() => runAction('prewarm')}>
                  预热 ACP
                </Button>
              )}
              {a.realm !== 'google-ai-plan' && (
                <Button size="small" loading={busy === 'credits'} disabled={!!busy} onClick={() => runAction('credits')}>
                  {creditLabel}
                </Button>
              )}
              {(a.realm === 'cn' || a.realm === 'codearts' || a.realm === 'raccoon') && (
                <Button size="small" loading={busy === 'checkin'} disabled={!!busy} onClick={() => runAction('checkin')}>
                  签到
                </Button>
              )}
              {a.realm === 'cn' && (
                <Button size="small" loading={busy === 'report-activity'} disabled={!!busy} onClick={() => runAction('report-activity')}>
                  活跃上报
                </Button>
              )}
              {a.realm === 'intl' && (
                <Button size="small" loading={busy === 'daily-chat'} disabled={!!busy} onClick={() => runAction('daily-chat')}>
                  每日活跃
                </Button>
              )}
              {a.realm === 'intl' && (
                <Button size="small" loading={busy === 'daily-chat-web'} disabled={!!busy} onClick={() => runAction('daily-chat-web')}>
                  网页活跃
                </Button>
              )}
              {a.realm !== 'codearts' && a.realm !== 'mistral' && a.realm !== 'mistral-vibe' && a.realm !== 'google-ai-plan' && !isCustom && (
                <Button size="small" loading={busy === 'sync-profile'} disabled={!!busy} onClick={() => runAction('sync-profile')}>
                  同步昵称
                </Button>
              )}
              {a.realm === 'mistral' && (
                <Button size="small" loading={busy === 'discover-models'} disabled={!!busy} onClick={() => runAction('discover-models')}>
                  刷新模型目录
                </Button>
              )}
              {a.realm !== 'mistral' && a.realm !== 'mistral-vibe' && !isCustom && (
                <Button size="small" disabled={!!busy} onClick={() => act('refresh_token')}>
                  刷新 Token
                </Button>
              )}
              <Button size="small" disabled={!!busy} onClick={() => act('clear_cooldown')}>
                清除冷却
              </Button>
              <Popconfirm title="永久删除这个账号？" okText="删除" cancelText="取消" onConfirm={() => remove.mutate()}>
                <Button size="small" danger>
                  删除账号
                </Button>
              </Popconfirm>
            </Space>
            <Space.Compact style={{ width: '100%' }}>
              <Input placeholder="测试用模型（留空 = 自动选择）" value={testModel} onChange={(e) => setTestModel(e.target.value)} />
              <Button size="small" loading={busy === 'test'} disabled={!!busy} onClick={() => runAction('test')}>
                测试账号
              </Button>
            </Space.Compact>
            {result && (
              <Alert
                type={result.ok ? 'success' : 'error'}
                showIcon
                title={result.name === 'credits' ? creditLabel : actionLabel[result.name] ?? result.name}
                description={result.text}
              />
            )}
          </Space>
        )}
      </Drawer>
      {job && <JobToast id={job} onClose={() => setJob(null)} />}
    </>
  )
}
