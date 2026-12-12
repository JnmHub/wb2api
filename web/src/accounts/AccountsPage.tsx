import { useEffect, useMemo, useRef, useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Badge,
  Button,
  Card,
  Col,
  Dropdown,
  Input,
  Progress,
  Row,
  Segmented,
  Select,
  Space,
  Statistic,
  Table,
  Tag,
  Typography,
} from 'antd'
import type { ColumnsType } from 'antd/es/table'
import { Download, MoreHorizontal, Plus, RefreshCw, Search, Upload, UserPlus } from 'lucide-react'
import {
  get,
  post,
  type Account,
  type AccountPage,
  type AccountSummary,
  type Realm,
  type RealmRow,
  type SchedulerSummary,
  type SettingsView,
  type Status,
} from '../api'
import {
  buildRealmOptions,
  credit,
  debounce,
  getRealmBadge,
  getRealmColor,
  getRealmLabel,
  isBuiltInRealm,
  mistralScopeLabel,
  num,
  statusLabel,
  tokens,
  until,
  usd,
} from '../format'
import { AccountDrawer } from './AccountDrawer'
import { AddAccountModal } from './AddAccountModal'
import { BatchBar, type Selection } from './BatchBar'
import { DesktopImportModal } from './DesktopImportModal'
import { ExportModal } from './ExportModal'
import { ImportModal } from './ImportModal'

/** Account-wide statuses plus the per-model window the API reports separately. */
export type StatusFilter = Status | 'model_cooling' | ''

export interface Filters {
  q: string
  realm: '' | Realm
  status: StatusFilter
  sort: string
  order: 'asc' | 'desc'
}

const defaultFilters: Filters = { q: '', realm: '', status: '', sort: 'default', order: 'asc' }

export function queryString(f: Filters, extra: Record<string, string | number> = {}): string {  const p = new URLSearchParams()
  if (f.q) p.set('q', f.q)
  if (f.realm) p.set('realm', f.realm)
  if (f.status) p.set('status', f.status)
  if (f.sort !== 'default') {
    p.set('sort', f.sort)
    p.set('order', f.order)
  }
  for (const [k, v] of Object.entries(extra)) p.set(k, String(v))
  return p.toString()
}

const PAGE_SIZE = 100

const SORTS = [
  { value: 'default', label: '默认顺序' },
  { value: 'added', label: '新增时间' },
  { value: 'weight', label: '权重' },
  { value: 'credits', label: '剩余积分' },
  { value: 'expires', label: '有效期' },
  { value: 'tokens', label: '今日 Token' },
  { value: 'requests', label: '今日请求' },
]

export function AccountsPage() {
  const qc = useQueryClient()
  const [filters, setFilters] = useState<Filters>(defaultFilters)
  const [qInput, setQInput] = useState('')
  const setQ = useDebouncedSetter((v: string) => setFilters((f) => ({ ...f, q: v })), 250)
  const [selection, setSelection] = useState<Selection>({ uids: new Set(), allMatching: false })
  const [open, setOpen] = useState<string | null>(null)
  const [dialog, setDialog] = useState<'add' | 'import' | 'export' | 'desktop' | null>(null)
  const [page, setPage] = useState(1)

  useEffect(() => {
    setPage(1)
    setSelection({ uids: new Set(), allMatching: false })
  }, [filters])

  const summary = useQuery({
    queryKey: ['accounts-summary'],
    queryFn: () => get<AccountSummary>('/api/v2/accounts/summary'),
    refetchInterval: 30_000,
  })
  const settings = useQuery({
    queryKey: ['settings'],
    queryFn: () => get<SettingsView>('/api/v2/settings'),
    retry: false,
  })
  const customChannels = settings.data?.custom_channels
  const allRealmOptions = useMemo(() => buildRealmOptions(customChannels), [customChannels])
  const scheduler = useQuery({
    queryKey: ['scheduler-summary'],
    queryFn: () => get<SchedulerSummary>('/api/v2/scheduler/summary'),
    refetchInterval: 10_000,
  })
  const list = useQuery({
    queryKey: ['accounts', filters, page],
    queryFn: () => get<AccountPage>(`/api/v2/accounts?${queryString(filters, { offset: (page - 1) * PAGE_SIZE, limit: PAGE_SIZE })}`),
    placeholderData: (prev) => prev,
    staleTime: 15_000,
  })

  const sum = summary.data
  const ss = scheduler.data
  const count = (s: Status) => sum?.by_status[s] ?? 0
  const items = list.data?.items ?? []
  const total = list.data?.total ?? 0
  const selected = selection.uids
  const rows = useMemo(() => items.map((a) => ({ ...a, key: a.uid })), [items])

  const statusOptions: { value: StatusFilter; label: string }[] = [
    { value: '', label: `全部 ${sum?.total ?? 0}` },
    { value: 'ready', label: `可用 ${count('ready')}` },
    { value: 'cooling', label: `冷却 ${sum?.cooling_total ?? count('cooling')}` },
    { value: 'model_cooling', label: `模型冷却 ${sum?.model_cooling ?? 0}` },
    { value: 'restricted', label: `风控 ${count('restricted')}` },
    { value: 'no_credit', label: `无积分 ${count('no_credit')}` },
    { value: 'need_login', label: `需登录 ${count('need_login')}` },
    { value: 'disabled', label: `停用 ${count('disabled')}` },
  ]

  const columns: ColumnsType<Account> = [
    {
      title: '账号',
      dataIndex: 'uid',
      width: 260,
      render: (_, a) => (
        <div className="acct-cell">
          <span className="acct-avatar">{getRealmBadge(a.realm)}</span>
          <div>
            <div className="acct-name">
              <a onClick={() => setOpen(a.uid)}>{a.nickname || a.short_id}</a>
              {a.realm === 'mistral-vibe' && a.effective_max_inflight ? (
                <Tag color={a.inflight ? 'processing' : undefined}>并发 {a.inflight}/{a.effective_max_inflight}</Tag>
              ) : a.inflight > 0 && <Tag color="processing">进行中 {a.inflight}</Tag>}
            </div>
            <div className="acct-sub mono">{a.short_id}</div>
          </div>
        </div>
      ),
    },
    {
      title: '区域',
      dataIndex: 'realm',
      width: 110,
      render: (r: Account['realm']) => <Tag color={getRealmColor(r)}>{getRealmLabel(r, customChannels)}</Tag>,
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 180,
      render: (_: unknown, a: Account) => (
        <Space size={4} wrap>
          <Badge
            status={a.status === 'ready' ? 'success' : a.status === 'cooling' || a.status === 'expiring' || a.status === 'no_credit' ? 'warning' : a.status === 'restricted' || a.status === 'need_login' ? 'error' : 'default'}
            text={statusLabel[a.status] ?? a.status}
          />
          {(a.model_cooldowns?.length ?? 0) > 0 && <Tag color="warning">模型冷却 {a.model_cooldowns!.length}</Tag>}
          {a.budget_exhausted && (
            <Tag color="error">{mistralScopeLabel[a.budget_exhausted] ?? a.budget_exhausted} 已用尽</Tag>
          )}
        </Space>
      ),
    },
    {
      title: '身份',
      dataIndex: 'product',
      width: 96,
      // The outbound identity (desktop/vscode/cli) only exists for WorkBuddy;
      // a Huawei or raccoon account has no such knob.
      render: (_: unknown, r: Account) =>
        r.realm === 'codearts' || r.realm === 'raccoon'
          ? '—'
          : r.realm === 'google-ai-plan'
            ? 'OAuth'
            : r.realm === 'mistral' || !isBuiltInRealm(r.realm)
              ? 'API Key'
              : r.realm === 'mistral-vibe' ? 'Vibe ACP' : r.product,
    },
    { title: '权重', dataIndex: 'weight', width: 70, align: 'right' },
    {
      title: '今日 Token',
      dataIndex: ['today', 'tokens'],
      width: 110,
      align: 'right',
      render: (_: unknown, a: Account) => <span className="mono">{tokens(a.today.tokens)}</span>,
    },
    {
      // Credits for WorkBuddy/CodeArts, dual monthly USD allowances for mistral.
      title: '积分 / 额度',
      width: 204,
      align: 'right',
      render: (_: unknown, a: Account) => {
        if (a.realm === 'mistral-vibe') {
          const c = a.credits
          if (c?.remain == null || !c.total) return <Typography.Text type="secondary">尚未获取</Typography.Text>
          const pct = Math.min(100, Math.max(0, 100 * c.remain / c.total))
          const reset = c.reset ? ` · ${new Date(c.reset).toLocaleString()} 重置` : ''
          return (
            <div title={`${c.platform || 'Vibe'} · ${c.plan || '月额度'}${c.payg ? ' · 已开通按量付费' : ''}${reset}`}>
              <span className="mono">{c.other_budget && `${c.platform} `}{c.remain.toFixed(2)} / {c.total.toFixed(2)} {c.unit}</span>
              <Progress percent={pct} size="small" showInfo={false} strokeColor={pct <= 20 ? '#f59e0b' : '#1677ff'} />
              {c.other_budget && <div className="mono" title={c.studio_status}>{c.other_budget.platform} {c.other_budget.remain.toFixed(2)} / {c.other_budget.total.toFixed(2)} {c.other_budget.unit}</div>}
            </div>
          )
        }
        // Every mistral key holds both Vibe ($300) and Direct API ($30) wallets.
        if (a.realm === 'mistral') {
          const m = a.mistral
          if (!m) return <Typography.Text type="secondary">—</Typography.Text>
          const vibe = m.vibe ?? {
            face_usd: m.vibe_official?.initial_budget ?? 300,
            spent_usd: m.vibe_official?.used_usd ?? (m.scope === 'vibe' ? m.spent_usd : 0),
            left_usd: m.vibe_official?.remaining_usd ?? (m.scope === 'vibe' ? m.left_usd : 300),
            used_pct: m.vibe_official?.usage_percentage ?? (m.scope === 'vibe' ? m.used_pct : 0),
            exhausted: (m.vibe_official?.remaining_usd ?? (m.scope === 'vibe' ? m.left_usd : 300)) <= 0,
          }
          const api = m.api ?? {
            face_usd: m.api_official?.initial_budget ?? 30,
            spent_usd: m.api_official?.used_usd ?? (m.scope === 'studio' ? m.spent_usd : 0),
            left_usd: m.api_official?.remaining_usd ?? (m.scope === 'studio' ? m.left_usd : 30),
            used_pct: m.api_official?.usage_percentage ?? (m.scope === 'studio' ? m.used_pct : 0),
            exhausted: (m.api_official?.remaining_usd ?? (m.scope === 'studio' ? m.left_usd : 30)) <= 0,
          }
          const bars = [
            { key: 'vibe', label: 'Vibe', active: m.scope !== 'studio', w: vibe, color: '#1677ff' },
            { key: 'studio', label: '直连', active: m.scope === 'studio', w: api, color: '#10b981' },
          ]
          return (
            <div style={{ display: 'flex', flexDirection: 'column', gap: 4, textAlign: 'left' }}>
              {bars.map(({ key, label, active, w, color }) => {
                const remainPct = w.face_usd > 0 ? Math.max(0, Math.min(100, Math.round((w.left_usd / w.face_usd) * 100))) : 0
                const empty = !!w.exhausted || (!w.payg_enabled && w.left_usd <= 0)
                const stroke = empty ? '#ef4444' : remainPct <= 20 ? '#f59e0b' : color
                return (
                  <div
                    key={key}
                    title={`${label}${active ? '（当前生效）' : ''} · 剩 ${usd(w.left_usd)} / ${usd(w.face_usd, 0)} · 已用 ${usd(w.spent_usd)} (${w.used_pct.toFixed(1)}%)`}
                  >
                    <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', fontSize: 11, lineHeight: '14px' }}>
                      <span style={{ fontWeight: active ? 600 : 400, color: active ? 'var(--ant-color-text)' : 'var(--ant-color-text-secondary)' }}>
                        {active && <span style={{ display: 'inline-block', width: 5, height: 5, borderRadius: '50%', background: stroke, marginRight: 4, verticalAlign: 'middle' }} />}
                        {label}
                      </span>
                      <span className="mono">
                        <span className={empty ? 'acct-warn' : undefined}>{usd(w.left_usd)}</span>
                        <span className="dim"> / {usd(w.face_usd, 0)}</span>
                      </span>
                    </div>
                    <Progress
                      percent={remainPct}
                      size={['100%', 4]}
                      showInfo={false}
                      strokeColor={stroke}
                      style={{ marginBottom: 0, lineHeight: '6px' }}
                    />
                  </div>
                )
              })}
            </div>
          )
        }
        // A custom channel reports USD balance (sub2api / newapi / auto-detected).
        if (!isBuiltInRealm(a.realm) || a.credits?.unit === 'USD') {
          if (a.credits?.unlimited) {
            return (
              <Tag color="green" title={a.credits.platform ? `平台 ${a.credits.platform}` : undefined}>
                无限额度
              </Tag>
            )
          }
          if (a.credits?.remain != null) {
            const titleParts = [
              a.credits.platform ? `平台 ${a.credits.platform}` : '',
              a.credits.used != null ? `已用 ${usd(a.credits.used)}` : '',
              a.credits.total != null && a.credits.total > 0 ? `总额 ${usd(a.credits.total)}` : '',
            ].filter(Boolean)
            return (
              <span className="mono" title={titleParts.join(' · ') || undefined}>
                <span className={a.credits.remain <= 0 ? 'acct-warn' : undefined}>{usd(a.credits.remain)}</span>
                {a.credits.total != null && a.credits.total > 0 && (
                  <span className="dim" style={{ fontSize: 11 }}>
                    {' '}
                    / {usd(a.credits.total, a.credits.total >= 10 && Number.isInteger(a.credits.total) ? 0 : 2)}
                  </span>
                )}
              </span>
            )
          }
          return <Typography.Text type="secondary">—</Typography.Text>
        }
        // A WorkBuddy account reports a balance; the Huawei channel has no
        // balance endpoint, so its check-in credit is what is shown.
        if (a.credits?.remain != null) return <span className="mono">{credit(a.credits.remain)}</span>
        const c = a.checkin
        if (c?.credits) {
          return (
            <span className="mono" title={c.message || ''}>
              +{credit(c.credits)}
            </span>
          )
        }
        return <Typography.Text type="secondary">—</Typography.Text>
      },
    },
    {
      title: '有效期',
      dataIndex: 'expires_at',
      width: 100,
      render: (v: number) => <span className={v && v * 1000 < Date.now() + 86400000 ? 'acct-warn' : 'mono dim'}>{until(v)}</span>,
    },
    {
      title: '',
      key: 'ops',
      width: 56,
      render: (_, a) => (
        <Dropdown
          trigger={['click']}
          menu={{
            items: [
              { key: 'open', label: '详情 / 操作' },
              { key: 'enable', label: '启用', disabled: a.enabled },
              { key: 'disable', label: '停用', disabled: !a.enabled },
            ],
            onClick: ({ key, domEvent }) => {
              domEvent.stopPropagation()
              if (key === 'open') setOpen(a.uid)
              else void batch([a.uid], key)
            },
          }}
        >
          <Button type="text" size="small" icon={<MoreHorizontal size={16} />} aria-label="更多操作" />
        </Dropdown>
      ),
    },
  ]

  async function batch(uids: string[], action: string) {
    await qc.cancelQueries({ queryKey: ['accounts'] })
    await post('/api/v2/accounts/batch', { action, uids })
    await qc.invalidateQueries({ queryKey: ['accounts'] })
    await qc.invalidateQueries({ queryKey: ['accounts-summary'] })
  }

  return (
    <div className="page">
      <div className="page-head">
        <div>
          <Typography.Title level={3} style={{ margin: 0 }}>
            账号
          </Typography.Title>
          <Typography.Text type="secondary">
            {num(sum?.total ?? total)} 个账号 · 今日 {tokens(sum?.today?.tokens)} tokens · {num(sum?.today?.requests)} 次请求
          </Typography.Text>
        </div>
        <Space wrap>
          <Button icon={<RefreshCw size={14} />} onClick={() => qc.invalidateQueries({ queryKey: ['accounts'] })}>
            刷新
          </Button>
          <Button icon={<Upload size={14} />} onClick={() => setDialog('import')}>
            导入
          </Button>
          <Button icon={<Download size={14} />} onClick={() => setDialog('export')}>
            导出
          </Button>
          <Button icon={<UserPlus size={14} />} onClick={() => setDialog('desktop')}>
            桌面导入
          </Button>
          <Button type="primary" icon={<Plus size={14} />} onClick={() => setDialog('add')}>
            添加账号
          </Button>
        </Space>
      </div>

      <Row gutter={12} className="stat-row">
        <StatTile label="全部账号" value={num(sum?.total)} dot="var(--ant-color-text-tertiary)" />
        <StatTile label="可用" value={num(count('ready'))} dot="#10b981" />
        <StatTile label="无积分" value={num(count('no_credit'))} dot="#ef4444" />
        <StatTile label="冷却中" value={num(count('cooling'))} dot="#f59e0b" />
        <StatTile label="模型冷却" value={num(sum?.model_cooling)} dot="#f59e0b" />
        <StatTile label="风控限制" value={num(count('restricted'))} dot="#ef4444" />
        <StatTile label="需重新登录" value={num(count('need_login'))} dot="#ef4444" />
      </Row>

      <Row gutter={12} className="stat-row">
        <StatTile
          label="在途 / 容量"
          value={ss ? `${num(ss.inflight)} / ${ss.capacity > 0 ? num(ss.capacity) : '不限'}` : '—'}
          dot="#0ea5e9"
        />
        <StatTile label="平均首包" value={ss ? `${ss.ttft_ms.toFixed(0)} ms` : '—'} dot="#8b5cf6" />
        <StatTile label="平均错误率" value={ss ? `${ss.error_rate.toFixed(1)}%` : '—'} dot="#ef4444" />
        <StatTile label="调度 Top-K" value={ss ? (ss.top_k > 0 ? String(ss.top_k) : '关闭') : '—'} dot="#14b8a6" />
        <StatTile label="反馈样本账号" value={ss ? num(ss.tracked) : '—'} dot="#f59e0b" />
      </Row>

      <RealmBoard
        rows={sum?.realms}
        total={sum?.total ?? 0}
        ready={sum?.by_status?.ready ?? 0}
        keys={sum?.keys ?? 0}
        todayCredit={sum?.credits?.today_used ?? 0}
        current={filters.realm}
        onPick={(r) => setFilters((f) => ({ ...f, realm: f.realm === r ? '' : r }))}
      />

      <Card className="toolbar-card" styles={{ body: { padding: 12 } }}>
        <Space wrap size={10} style={{ width: '100%' }}>
          <Input
            allowClear
            prefix={<Search size={14} />}
            style={{ width: 280 }}
            placeholder="搜索 UID / 昵称 / 备注 / 代理槽"
            value={qInput}
            onChange={(e) => {
              setQInput(e.target.value)
              setQ(e.target.value)
            }}
          />
          <Select
            value={filters.realm}
            style={{ width: 160 }}
            onChange={(v) => setFilters((f) => ({ ...f, realm: v }))}
            options={[{ value: '', label: '全部渠道' }, ...allRealmOptions]}
          />
          <Select
            value={filters.sort}
            style={{ width: 132 }}
            onChange={(v) => setFilters((f) => ({ ...f, sort: v, order: v === 'tokens' || v === 'requests' ? 'desc' : 'asc' }))}
            options={SORTS}
          />
          <span className="spacer" />
          <Segmented
            value={filters.status}
            onChange={(v) => setFilters((f) => ({ ...f, status: v as StatusFilter }))}
            options={statusOptions}
          />
        </Space>
      </Card>

      <Card styles={{ body: { padding: 0 } }}>
        <Table<Account>
          rowKey="uid"
          size="middle"
          loading={list.isFetching}
          columns={columns}
          dataSource={rows}
          scroll={{ x: 1080 }}
          rowSelection={{
            selectedRowKeys: items.filter((a) => selected.has(a.uid)).map((a) => a.uid),
            onChange: (keys) => setSelection({ uids: new Set(keys as string[]), allMatching: false }),
          }}
          onRow={(a) => ({ onDoubleClick: () => setOpen(a.uid) })}
          pagination={{
            current: page,
            pageSize: PAGE_SIZE,
            total,
            showSizeChanger: false,
            showTotal: (n) => `共 ${num(n)} 个账号`,
            onChange: setPage,
          }}
          locale={{
            emptyText: filters.status ? (
              <div style={{ padding: 16 }}>
                当前筛选「{statusLabel[filters.status] ?? filters.status}」没有账号。
                <Button type="link" onClick={() => setFilters((f) => ({ ...f, status: '' }))}>
                  查看全部 {num(sum?.total ?? 0)} 个
                </Button>
              </div>
            ) : (
              '没有符合条件的账号'
            ),
          }}
        />
      </Card>

      {open && <AccountDrawer uid={open} onClose={() => setOpen(null)} />}
      {dialog === 'add' && <AddAccountModal onClose={() => setDialog(null)} />}
      {dialog === 'import' && <ImportModal onClose={() => setDialog(null)} />}
      {dialog === 'export' && <ExportModal uids={selection.allMatching ? [] : [...selection.uids]} onClose={() => setDialog(null)} />}
      {dialog === 'desktop' && <DesktopImportModal onClose={() => setDialog(null)} />}

      {(selected.size > 0 || selection.allMatching) && (() => {
        const presentRealms = (sum?.realms ?? []).map((r) => String(r.realm))
        let selectedRealms: string[]
        if (selection.allMatching) {
          selectedRealms = filters.realm ? [String(filters.realm)] : presentRealms
        } else {
          const realmSet = new Set<string>()
          const byUid = new Map(items.map((a) => [a.uid, String(a.realm)]))
          let hasUnloaded = false
          for (const uid of selection.uids) {
            const r = byUid.get(uid)
            if (r) realmSet.add(r)
            else hasUnloaded = true
          }
          if (hasUnloaded) {
            for (const r of filters.realm ? [String(filters.realm)] : presentRealms) {
              realmSet.add(r)
            }
          }
          selectedRealms = [...realmSet]
        }
        return (
          <BatchBar
            selection={selection}
            selectedRealms={selectedRealms}
            total={total}
            filters={filters}
            onClear={() => setSelection({ uids: new Set(), allMatching: false })}
            onSelectAllMatching={() => setSelection({ uids: new Set(), allMatching: true })}
            onExport={() => setDialog('export')}
          />
        )
      })()}
    </div>
  )
}

/**
 * The proportion of a channel's balance that is actually spendable right now.
 *
 * Only candidates with a real denominator are drawn: the sum of remaining
 * credits over the sum of (available + what the ready accounts may not touch
 * yet). When that denominator equals the numerator the channel is fully
 * usable, which is still worth showing, but when nothing is known there is no
 * bar at all rather than a meaningless 100%.
 */
function ChannelGauge({ row }: { row: RealmRow }) {
  const usable = row.available
  const total = row.remain
  if (total <= 0) return null
  const pct = Math.max(0, Math.min(100, Math.round((usable / total) * 100)))
  return (
    <Progress
      percent={pct}
      size="small"
      showInfo={false}
      style={{ marginTop: 6, marginBottom: 0 }}
      strokeColor={pct >= 100 ? undefined : pct > 0 ? '#f59e0b' : '#ef4444'}
      format={() => ''}
    />
  )
}

/**
 * One card per channel that actually holds an account.
 *
 * Every channel measures something different: WorkBuddy reports credits with
 * expiring packages, CodeArts only earns points from its daily check-in and has
 * no balance endpoint at all, raccoon reports points plus wallets, and mistral
 * spends a monthly USD allowance per key. Rendering them with one hard-coded
 * "积分" card per WorkBuddy exit is what made this row look incomplete, so each
 * card now prints the unit the channel really reports, and a channel with no
 * balance source shows "—" instead of a zero that reads as spent.
 *
 * Clicking a card filters the table to that channel; the mistral card keeps its
 * two-budget split inside, because a single USD number would hide the fact that
 * Vibe and direct key allowances refill separately.
 */
function RealmBoard({
  rows,
  total,
  ready,
  keys,
  todayCredit,
  current,
  onPick,
}: {
  rows?: RealmRow[]
  total: number
  ready: number
  keys: number
  todayCredit: number
  current: '' | Realm
  onPick: (r: Realm) => void
}) {
  const list = rows ?? []
  const fmt = (r: RealmRow, v: number) => r.realm === 'mistral-vibe' ? v.toFixed(2) : r.unit === 'USD 额度' ? usd(v) : credit(v)
  return (
    <Row gutter={[12, 12]} className="credit-row">
      <Col xs={24} lg={8} xl={6}>
        <Card size="small" className="credit-card" styles={{ body: { padding: 14 } }}>
          <div className="credit-head">
            <Typography.Text type="secondary">全部渠道</Typography.Text>
            <Tag>{keys} 个 Key</Tag>
          </div>
          <div className="credit-big">{num(total)}</div>
          <div className="credit-sub">
            可用账号 <b>{ready}</b>/{total}
          </div>
          <div className="credit-meta">
            {list.length} 个渠道 · 今日消耗 {credit(todayCredit)} · 耗尽{' '}
            {list.reduce((n, r) => n + r.zero, 0)} 个
          </div>
        </Card>
      </Col>
      {list.map((r) => {
        const active = current === r.realm
        const isMistral = r.realm === 'mistral'
        const isVibe = r.realm === 'mistral-vibe'
        return (
          <Col xs={24} sm={12} lg={8} xl={isMistral ? 12 : 6} key={r.realm}>
            <Card
              size="small"
              className={'credit-card' + (active ? ' current' : '')}
              styles={{ body: { padding: 14 } }}
              onClick={() => onPick(r.realm as Realm)}
              style={{ cursor: 'pointer', height: '100%' }}
            >
              <div className="credit-head">
                <Space size={6}>
                  {/* The avatar letter is what the table uses for this channel
                      too, so the card and its rows read as one thing. */}
                  <span className="acct-avatar" style={{ width: 22, height: 22, fontSize: 11, lineHeight: '22px' }}>
                    {getRealmBadge(r.realm)}
                  </span>
                  <Tag color={getRealmColor(r.realm)} style={{ marginInlineEnd: 0 }}>
                    {r.label}
                  </Tag>
                  {active && <Tag color="processing">当前视图</Tag>}
                </Space>
                {/* A key count of zero means "this channel inherits whatever
                    key the client uses", not "no key can reach it". */}
                <Tag>{r.keys > 0 ? `${r.keys} 个 Key` : '跟随任意 Key'}</Tag>
              </div>
              <div className="credit-big">
                {r.balance_known ? (
                  <span className={r.zero > 0 && r.remain <= 0 ? 'acct-warn' : undefined}>{fmt(r, r.remain)}</span>
                ) : (
                  <Typography.Text type="secondary">—</Typography.Text>
                )}
                {r.balance_known && <span className="dim" style={{ fontSize: 13, marginLeft: 6 }}>{r.unit}</span>}
              </div>
              {/* A bar per channel, so the row answers "how much is left" at a
                  glance instead of asking the operator to compare two numbers.
                  Its denominator differs by channel: WorkBuddy knows the
                  granted total only when the packages still carry it, CodeArts
                  has none, and mistral measures against its USD allowance. */}
              {r.balance_known && !isMistral && (isVibe && r.monthly_limit ? (
                <Progress size="small" showInfo={false} percent={Math.min(100, 100 * r.remain / r.monthly_limit)} />
              ) : <ChannelGauge row={r} />)}
              <div className="credit-sub">
                可用账号 <b>{r.ready}</b>/{r.total}
                {r.balance_known && !isVibe && r.unit !== 'USD 额度' && (
                  <>
                    {' · '}
                    {r.available > 0 ? (
                      <>
                        可用 <b>{fmt(r, r.available)}</b>
                      </>
                    ) : (
                      // Nothing ready means the balance cannot be spent right
                      // now (login expired, cooling). Printing "可用 0" next to
                      // a nonzero balance reads as contradictory, so say which
                      // it is instead.
                      <span className="acct-warn">暂无可动用（账号不可用）</span>
                    )}
                  </>
                )}
                {r.zero > 0 && (
                  <>
                    {' · '}
                    <span className="acct-warn">{r.zero} 个{isVibe ? '月额度已用完' : '已耗尽'}</span>
                  </>
                )}
              </div>
              <div className="credit-meta">
                {isVibe ? (
                  r.balance_known && r.monthly_limit ? `月总额 ${fmt(r, r.monthly_limit)} · 已获取 ${r.budget_count}/${r.total} 个账号`
                    : r.unit === '多币种' ? '币种不同，请在账号列表查看各自额度' : '尚未获取月额度，可在账号详情中刷新'
                ) : r.balance_known ? (
                  <>
                    今日消耗 {fmt(r, r.today_used)}
                    {r.expiring_7d > 0 && <> · 7 天到期 {fmt(r, r.expiring_7d)}</>}
                    {r.today_used === 0 && r.expiring_7d === 0 && r.unit === '积分' && <> · 无临期</>}
                  </>
                ) : !isBuiltInRealm(r.realm) ? (
                  <>尚未查询余额（可在账号操作或批量操作中刷新，单位 USD）</>
                ) : (
                  <>该渠道无余额接口，只累计签到所得（今日 {credit(r.today_used)}）</>
                )}
              </div>
              {isMistral && r.mistral && (() => {
                const byScope = new Map(r.mistral.scopes.map((s) => [s.scope, s]))
                const dualScopes = (['vibe', 'studio'] as const).map(
                  (scope) =>
                    byScope.get(scope) ?? {
                      scope,
                      label: mistralScopeLabel[scope],
                      keys: 0,
                      ready: 0,
                      exhausted: 0,
                      face_usd: 0,
                      spent_usd: 0,
                      left_usd: 0,
                    },
                )
                const statusText = r.mistral.all_exhausted
                  ? <span className="acct-warn">两份额度都已用尽</span>
                  : r.mistral.preferred
                    ? <>优先 {mistralScopeLabel[r.mistral.preferred] ?? r.mistral.preferred}</>
                    : null
                const idleNote = ''
                return (
                <div style={{ marginTop: 8 }}>
                  {dualScopes.map((s) => {
                    const empty = s.keys === 0
                    const exhausted = !empty && s.left_usd <= 0
                    const remainPct = s.face_usd > 0 ? Math.max(0, Math.min(100, Math.round((s.left_usd / s.face_usd) * 100))) : 0
                    const usedPct = s.face_usd > 0 ? Math.min(100, (s.spent_usd / s.face_usd) * 100) : 0
                    const stroke = exhausted ? '#ef4444' : remainPct <= 20 ? '#f59e0b' : s.scope === 'vibe' ? '#1677ff' : '#10b981'
                    return (
                      <div
                        key={s.scope}
                        style={{ marginBottom: 4 }}
                        title={empty ? undefined : `剩余 ${usd(s.left_usd)} / 总额 ${usd(s.face_usd, 0)} · 已用 ${usd(s.spent_usd)} (${usedPct.toFixed(1)}%)`}
                      >
                        <div style={{ display: 'flex', justifyContent: 'space-between', fontSize: 12 }}>
                          <span>
                            {mistralScopeLabel[s.scope] ?? s.label}
                            <span className="dim"> {s.ready}/{s.keys}</span>
                          </span>
                          <span className="mono">
                            {empty ? (
                              <span className="dim">暂无 Key</span>
                            ) : (
                              <>
                                <b className={exhausted ? 'acct-warn' : undefined}>{usd(s.left_usd)}</b>
                                <span className="dim"> / {usd(s.face_usd, 0)}</span>
                              </>
                            )}
                          </span>
                        </div>
                        <Progress
                          percent={empty ? 0 : remainPct}
                          size="small"
                          strokeColor={stroke}
                          showInfo={false}
                        />
                      </div>
                    )
                  })}
                  <div className="credit-meta">
                    {statusText}
                    {statusText ? ' · ' : null}
                    {new Date(r.mistral.refresh_at * 1000).toLocaleDateString()} 刷新
                    {idleNote ? ' · ' + idleNote : ''}
                  </div>
                </div>
                )
              })()}
            </Card>
          </Col>
        )
      })}
    </Row>
  )
}

function StatTile({ label, value, dot }: { label: string; value: string; dot: string }) {
  return (
    <Col xs={12} sm={8} md={4} flex="1 1 160px">
      <Card styles={{ body: { padding: '12px 16px' } }} className="stat-tile">
        <Statistic
          title={
            <span className="stat-title">
              <i style={{ background: dot }} /> {label}
            </span>
          }
          value={value}
          valueStyle={{ fontSize: 24, fontWeight: 600 }}
        />
      </Card>
    </Col>
  )
}

function useDebouncedSetter<T>(fn: (v: T) => void, wait: number) {
  const ref = useRef(fn)
  ref.current = fn
  return useMemo(() => debounce((v: T) => ref.current(v), wait), [wait])
}
