import { useMemo, useState } from 'react'
import { useQuery, useMutation, useQueryClient } from '@tanstack/react-query'
import { Alert, Button, Card, Input, InputNumber, Modal, Select, Space, Table, Tag, Typography } from 'antd'
import type { ColumnsType } from 'antd/es/table'
import { Pencil, RefreshCw, Search } from 'lucide-react'
import { get, patch, post, type CatalogModel, type ModelCatalogue, type ModelCoolingRow, type Realm, type SettingsView } from '../api'
import { PricingPolicyModal, type PricingPolicyTarget } from '../components/PricingPolicyModal'
import { buildRealmOptions, getRealmLabel, isBuiltInRealm, num, tokens, usd } from '../format'

const REASON_LABEL: Record<string, string> = {
  soft: '上游限流',
  cap: '额度窗口',
  entitlement: '无权限',
  shared: '其他副本',
  manual: '手动',
  unknown: '未知',
}

/** Per-model cooldown board: which model is short, on how many accounts, until when and why. */
function ModelCoolingBoard({ realm }: { realm: string }) {
  const q = useQuery({
    queryKey: ['model-cooling'],
    queryFn: () => get<{ models: ModelCoolingRow[]; enabled: Record<string, number> }>('/api/v2/models/cooldowns'),
    refetchInterval: 5_000,
    retry: false,
  })
  const rows = (q.data?.models ?? []).filter((r) => r.realm === realm)
  if (rows.length === 0) return null
  return (
    <Card title="模型冷却" size="small" extra={<Typography.Text type="secondary">{rows.length} 个模型受影响</Typography.Text>}>
      <Table<ModelCoolingRow>
        rowKey={(r) => `${r.realm}/${r.model}`}
        size="small"
        pagination={false}
        dataSource={rows}
        columns={[
          { title: '模型', dataIndex: 'model', render: (v: string) => <b className="mono">{v}</b> },
          { title: '冷却账号', dataIndex: 'cooling', width: 100, align: 'right' },
          { title: '仍可用', dataIndex: 'available', width: 90, align: 'right' },
          {
            title: '最早解除',
            dataIndex: 'earliest_expiry',
            width: 170,
            render: (v: number) => (v ? new Date(v * 1000).toLocaleTimeString() : '—'),
          },
          {
            title: '原因',
            dataIndex: 'reasons',
            render: (r: Record<string, number>) => (
              <Space wrap size={4}>
                {Object.entries(r ?? {}).map(([k, n]) => (
                  <Tag key={k} color={k === 'entitlement' ? 'red' : k === 'cap' ? 'gold' : 'default'}>
                    {REASON_LABEL[k] ?? k} ×{n}
                  </Tag>
                ))}
              </Space>
            ),
          },
        ]}
      />
    </Card>
  )
}

const SOURCE_LABEL: Record<string, string> = {
  remote: '上游 /v3/config',
  cache: '本机桌面缓存',
  legacy: '宽松解析缓存',
  bundled: '内置快照',
  'not built yet': '尚未加载',
  codearts: '华为 CodeArts 账号目录',
  raccoon: '小浣熊账号目录',
  mistral: 'Mistral 渠道目录（内置预设 + Key 自报）',
  custom: '自定义渠道统一目录（/v1/models）',
}

/** The model catalogue the gateway advertises on /v1/models. */
export function ModelsPage() {
  const qc = useQueryClient()
  const settings = useQuery({ queryKey: ['settings'], queryFn: () => get<SettingsView>('/api/v2/settings'), retry: false })
  const customChannels = settings.data?.custom_channels
  const allOptions = useMemo(() => buildRealmOptions(customChannels), [customChannels])
  const [realm, setRealm] = useState<Realm>('intl')
  const [q, setQ] = useState('')
  const [discoverMsg, setDiscoverMsg] = useState('')
  const [pricingTarget, setPricingTarget] = useState<PricingPolicyTarget | null>(null)
  const [imgLimitTarget, setImgLimitTarget] = useState<{ model: string; override?: number; channelDefault: number } | null>(null)
  const [imgLimitDraft, setImgLimitDraft] = useState<number>(0)
  const isCustom = !isBuiltInRealm(realm)

  const saveImgLimit = useMutation({
    mutationFn: (v: { model: string; max_request_images: number }) =>
      patch(`/api/v2/custom-channels/${realm}/models/image-limit`, v),
    onSuccess: () => {
      setImgLimitTarget(null)
      void qc.invalidateQueries({ queryKey: ['models', realm] })
      void qc.invalidateQueries({ queryKey: ['settings'] })
    },
  })

  const discover = useMutation({
    mutationFn: async () => {
      if (isCustom) {
        const r = await post<{ ok: boolean; count: number; used_nickname?: string; used_uid?: string }>(
          `/api/v2/custom-channels/${realm}/models/refresh`,
          {},
        )
        return `已随机选用 Key（${r.used_nickname || r.used_uid || '—'}）获取 ${r.count} 个模型`
      }
      if (realm === 'raccoon') {
        const r = await post<{ ok: boolean; accounts: { uid: string; models: string[]; error?: string }[] }>(
          '/api/v2/raccoon/models/refresh',
          {},
        )
        const models = (r.accounts ?? []).reduce((n, a) => n + (a.models?.length ?? 0), 0)
        const failed = (r.accounts ?? []).filter((a) => a.error).length
        return `已发现 ${r.accounts?.length ?? 0} 个账号 / ${models} 个模型` + (failed ? `（${failed} 个失败）` : '')
      }
      if (realm === 'mistral') {
        const r = await post<{ ok: boolean; accounts: { uid: string; ok: boolean; models: string[]; error?: string }[] }>(
          '/api/v2/mistral/models/refresh',
          {},
        )
        const models = (r.accounts ?? []).reduce((n, a) => n + (a.models?.length ?? 0), 0)
        const failed = (r.accounts ?? []).filter((a) => a.error).length
        return `已发现 ${r.accounts?.length ?? 0} 个账号 / ${models} 个模型` + (failed ? `（${failed} 个失败）` : '')
      }
      const r = await post<{ ok: boolean; count: number; accounts: { uid: string; ok: boolean; models: string[] }[] }>(
        '/api/v2/codearts/models/refresh',
        {},
      )
      const models = (r.accounts ?? []).reduce((n, a) => n + (a.models?.length ?? 0), 0)
      return `已发现 ${r.accounts?.length ?? 0} 个账号 / ${models} 个模型`
    },
    onSuccess: (msg) => {
      setDiscoverMsg(msg)
      void query.refetch()
    },
    onError: (e) => setDiscoverMsg(String(e)),
  })

  const query = useQuery({
    queryKey: ['models', realm],
    queryFn: () => get<ModelCatalogue>(`/api/v2/models?realm=${realm}`),
    retry: false,
  })

  const rows = useMemo(() => {
    const list = query.data?.models ?? []
    const needle = q.trim().toLowerCase()
    return needle ? list.filter((m) => (m.id + ' ' + (m.name ?? '') + ' ' + (m.description ?? '')).toLowerCase().includes(needle)) : list
  }, [query.data, q])

  const columns: ColumnsType<CatalogModel> = [
    {
      title: '模型',
      dataIndex: 'id',
      render: (_, m) => (
        <div>
          <b className="mono">{m.id}</b>
          {m.name && m.name !== m.id && <div className="dim">{m.name}</div>}
          {m.description && (
            <Typography.Text type="secondary" style={{ fontSize: 12 }} ellipsis={{ tooltip: m.description }}>
              {m.description}
            </Typography.Text>
          )}
        </div>
      ),
    },
    {
      title: '能力',
      width: 200,
      render: (_, m) => (
        <Space wrap size={4}>
          {m.supports_vision && <Tag color="purple">视觉</Tag>}
          {m.supports_tool_calls && <Tag color="blue">工具</Tag>}
          {m.supports_reasoning && <Tag color="cyan">推理</Tag>}
          {!m.supports_vision && !m.supports_tool_calls && !m.supports_reasoning && <Tag>纯文本</Tag>}
        </Space>
      ),
    },
    {
      title: '上下文',
      dataIndex: 'context_length',
      width: 100,
      align: 'right',
      render: (v?: number, m?: CatalogModel) =>
        v ? (
          <span title={m?.context_windows?.length ? `窗口：${m.context_windows.map((x) => tokens(x)).join(' / ')}` : undefined}>{tokens(v)}</span>
        ) : (
          '—'
        ),
    },
    {
      title: '最大输出',
      dataIndex: 'max_output_tokens',
      width: 100,
      align: 'right',
      render: (v?: number) => (v ? tokens(v) : '—'),
    },
    {
      title: '思考档位',
      dataIndex: 'reasoning_efforts',
      width: 170,
      render: (v: CatalogModel['reasoning_efforts'], m: CatalogModel) => {
        const list = Array.isArray(v) ? v : v ? Object.keys(v) : []
        if (list.length) {
          return (
            <Space wrap size={4}>
              {list.map((x) => (
                <Tag key={x}>{x}</Tag>
              ))}
            </Space>
          )
        }
        if (m.reasoning_mode === 'unsupported') {
          return (
            <Typography.Text type="secondary" title="上游模型不支持思考档位参数，网关会自动拦截移除">
              不支持
            </Typography.Text>
          )
        }
        if (isCustom || realm === 'codearts' || m.reasoning_mode === 'passthrough') {
          return (
            <Typography.Text type="secondary" title="未限定档位，默认透传客户端传入的思考参数">
              透传
            </Typography.Text>
          )
        }
        return <Typography.Text type="secondary">固定</Typography.Text>
      },
    },
    ...(isCustom
      ? [
          {
            title: '最大图片数',
            width: 170,
            render: (_: unknown, m: CatalogModel) => {
              const eff = m.max_request_images ?? 0
              const hasOverride = m.model_max_images != null && m.model_max_images !== 0
              return (
                <Space size={4} wrap>
                  {eff > 0 ? <Tag color={hasOverride ? 'blue' : 'default'}>{eff} 张</Tag> : <Typography.Text type="secondary">不限</Typography.Text>}
                  {hasOverride && m.model_max_images === -1 && <Tag color="blue">模型不限</Tag>}
                  <Button
                    type="text"
                    size="small"
                    icon={<Pencil size={12} />}
                    onClick={() => {
                      saveImgLimit.reset()
                      setImgLimitDraft(m.model_max_images ?? 0)
                      setImgLimitTarget({
                        model: m.id,
                        override: m.model_max_images,
                        channelDefault: m.channel_default_max_images ?? 0,
                      })
                    }}
                    aria-label={`设置 ${m.id} 最大图片数`}
                  >
                    设置
                  </Button>
                </Space>
              )
            },
          },
        ]
      : []),
    {
      title: '价格 / 百万 token',
      width: 240,
      render: (_, m) => {
        const p = m.price_usd_per_mtok
        return (
          <Space size={6} wrap>
            {p ? (
              <span className="mono" style={{ fontSize: 12 }}>
                入 {usd(p.in)} · 出 {usd(p.out)}
                {p.cached != null && <span className="dim"> · 缓 {usd(p.cached)}</span>}
              </span>
            ) : m.price_source === 'ignore' ? (
              <Tag>忽略计价</Tag>
            ) : (
              <Typography.Text type="secondary">未定价</Typography.Text>
            )}
            {m.price_source === 'policy' && <Tag color="blue" style={{ margin: 0 }}>自定义</Tag>}
            <Button
              type="text"
              size="small"
              icon={<Pencil size={13} />}
              onClick={() => setPricingTarget({ model: m.id, current: m.price_usd_per_mtok, policy: m.price_policy })}
              aria-label={`修改 ${m.id} 定价`}
            >
              定价
            </Button>
          </Space>
        )
      },
    },
  ]

  const channel =
    realm === 'codearts' || realm === 'raccoon' || realm === 'mistral' || isCustom
      ? getRealmLabel(realm, customChannels)
      : ''
  const emptyText =
    channel && query.data && query.data.models.length === 0 ? (
      <div style={{ padding: '16px 8px' }}>
        <div>
          {query.data.accounts === 0
            ? `${channel} 渠道还没有账号。`
            : `${channel} 渠道还没有获取可展示的模型。`}
        </div>
        <div className="dim" style={{ marginTop: 4 }}>
          {query.data.accounts === 0
            ? `在「账号 → 导入 / 添加账号」里接入 ${channel} 账号后，点击「获取模型」即可拉取。`
            : '点击右上角「获取模型 / 重新发现」即可从上游拉取可用模型列表。'}
        </div>
      </div>
    ) : (
      '没有符合条件的模型'
    )

  return (
    <div className="page">
      <div className="page-head">
        <div>
          <Typography.Title level={3} style={{ margin: 0 }}>
            模型
          </Typography.Title>
          <Typography.Text type="secondary">
            {query.data ? `${num(query.data.models.length)} 个模型 · ${SOURCE_LABEL[query.data.source] ?? query.data.source}` : '网关对外宣告的模型目录'}
            {query.data?.accounts != null ? ` · ${num(query.data.accounts)} 个账号` : ''}
            {query.data?.fetched_at ? ` · 抓取于 ${new Date(query.data.fetched_at * 1000).toLocaleString()}` : ''}
          </Typography.Text>
        </div>
        <Space wrap>
          <Select
            style={{ minWidth: 200 }}
            value={realm}
            onChange={(v) => {
              setRealm(v as Realm)
              setDiscoverMsg('')
            }}
            options={allOptions}
          />
          <Input allowClear prefix={<Search size={14} />} placeholder="搜索模型 / 名称 / 描述" value={q} onChange={(e) => setQ(e.target.value)} style={{ width: 240 }} />
          {(realm === 'codearts' || realm === 'raccoon' || realm === 'mistral' || isCustom) && (
            <Button icon={<RefreshCw size={14} />} loading={discover.isPending} onClick={() => discover.mutate()}>
              {isCustom ? '随机 Key 获取模型' : '重新发现'}
            </Button>
          )}
          <Button icon={<RefreshCw size={14} />} loading={query.isFetching} onClick={() => query.refetch()}>
            刷新
          </Button>
          {discoverMsg && <Typography.Text type="secondary">{discoverMsg}</Typography.Text>}
        </Space>
      </div>

      {query.isError && <Card>{String(query.error)}</Card>}
      <ModelCoolingBoard realm={realm} />

      <Card styles={{ body: { padding: 0 } }}>
        <Table<CatalogModel>
          rowKey="id"
          size="middle"
          loading={query.isPending}
          columns={columns}
          dataSource={rows}
          pagination={false}
          locale={{ emptyText }}
        />
      </Card>

      {pricingTarget && <PricingPolicyModal target={pricingTarget} onClose={() => setPricingTarget(null)} />}
      <Modal
        title={imgLimitTarget ? `设置模型最大图片数：${imgLimitTarget.model}` : '设置模型最大图片数'}
        open={!!imgLimitTarget}
        onCancel={() => setImgLimitTarget(null)}
        okText="保存"
        cancelText="取消"
        confirmLoading={saveImgLimit.isPending}
        onOk={() =>
          imgLimitTarget && saveImgLimit.mutate({ model: imgLimitTarget.model, max_request_images: imgLimitDraft })
        }
      >
        <Space direction="vertical" size={10} style={{ width: '100%' }}>
          <Typography.Text type="secondary">
            针对渠道 <b className="mono">{realm}</b> 下的单个模型设置单次请求最大图片数量（超出时自动裁剪最旧图片）。
            <br />
            <code>0</code> = 继承渠道默认（当前默认：{imgLimitTarget?.channelDefault ? `${imgLimitTarget.channelDefault} 张` : '不限'}），<code>-1</code> = 该模型明确不限，<code>1–1000</code> = 最多保留 N 张。
          </Typography.Text>
          <InputNumber
            min={-1}
            max={1000}
            style={{ width: '100%' }}
            value={imgLimitDraft}
            onChange={(v) => setImgLimitDraft(v ?? 0)}
            aria-label="模型最大图片数"
          />
          {saveImgLimit.isError && <Alert type="error" showIcon message={String(saveImgLimit.error)} />}
        </Space>
      </Modal>
    </div>
  )
}
