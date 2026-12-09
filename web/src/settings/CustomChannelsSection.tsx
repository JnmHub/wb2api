import { useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import {
  Alert,
  Button,
  Card,
  Checkbox,
  Col,
  Input,
  InputNumber,
  Modal,
  Row,
  Select,
  Space,
  Switch,
  Table,
  Tag,
  Typography,
} from 'antd'
import type { ColumnsType } from 'antd/es/table'
import { Pencil, Plus, RefreshCw, Trash2 } from 'lucide-react'
import { del, post, put, type CustomChannel, type CustomPlatformType, type SettingsView } from '../api'

type HeaderRow = { key: string; value: string }
type ModelImageRow = { model: string; limit: number }

const PLATFORM_OPTIONS: { value: CustomPlatformType; label: string }[] = [
  { value: 'auto', label: '自动探测（Sub2API / New-API / OpenAI 账单 / 通用余额）' },
  { value: 'sub2api', label: 'Sub2API（/v1/usage）' },
  { value: 'newapi', label: 'New-API / One-API（/api/usage/token 与账单接口）' },
  { value: 'opendesign', label: 'OpenDesign（推理 Key 无余额读取权限）' },
]

const PLATFORM_LABEL: Record<string, string> = {
  auto: '自动探测',
  sub2api: 'Sub2API',
  newapi: 'New-API',
  opendesign: 'OpenDesign',
}

export function CustomChannelsSection({ s }: { s: SettingsView }) {
  const qc = useQueryClient()
  const channels = s.custom_channels ?? []
  const [editing, setEditing] = useState<CustomChannel | 'new' | null>(null)
  const [deleting, setDeleting] = useState<CustomChannel | null>(null)
  const [delWithAccounts, setDelWithAccounts] = useState(false)
  const [refreshMsg, setRefreshMsg] = useState<Record<string, { ok: boolean; text: string }>>({})

  const invalidate = () => {
    void qc.invalidateQueries({ queryKey: ['settings'] })
    void qc.invalidateQueries({ queryKey: ['accounts'] })
    void qc.invalidateQueries({ queryKey: ['accounts-summary'] })
    void qc.invalidateQueries({ queryKey: ['models'] })
  }

  const refreshModels = useMutation({
    mutationFn: (id: string) =>
      post<{ ok: boolean; count: number; used_nickname?: string; used_uid?: string }>(
        `/api/v2/custom-channels/${id}/models/refresh`,
        {},
      ),
    onSuccess: (r, id) => {
      setRefreshMsg((m) => ({
        ...m,
        [id]: {
          ok: true,
          text: `已通过随机 Key（${r.used_nickname || r.used_uid || '—'}）获取 ${r.count} 个模型`,
        },
      }))
      invalidate()
    },
    onError: (e, id) => {
      setRefreshMsg((m) => ({ ...m, [id]: { ok: false, text: String(e) } }))
    },
  })

  const remove = useMutation({
    mutationFn: ({ id, deleteAccounts }: { id: string; deleteAccounts: boolean }) =>
      del(`/api/v2/custom-channels/${id}${deleteAccounts ? '?delete_accounts=1' : ''}`),
    onSuccess: () => {
      setDeleting(null)
      setDelWithAccounts(false)
      invalidate()
    },
  })

  const columns: ColumnsType<CustomChannel> = [
    {
      title: '渠道',
      dataIndex: 'id',
      render: (_, c) => (
        <div>
          <b>{c.name}</b> <Tag color="cyan" className="mono">{c.id}</Tag>
          <Tag color={c.platform_type === 'sub2api' ? 'purple' : c.platform_type === 'newapi' ? 'geekblue' : 'default'}>
            {PLATFORM_LABEL[c.platform_type ?? 'auto'] ?? c.platform_type ?? '自动探测'}
          </Tag>
          {!c.enabled && <Tag>已停用</Tag>}
          {c.default_base_url && <div className="mono dim" style={{ fontSize: 12 }}>{c.default_base_url}</div>}
          {refreshMsg[c.id] && (
            <div style={{ fontSize: 12, color: refreshMsg[c.id].ok ? '#10b981' : '#ef4444' }}>
              {refreshMsg[c.id].text}
            </div>
          )}
        </div>
      ),
    },
    {
      title: '默认并发',
      dataIndex: 'default_inflight',
      width: 96,
      align: 'right',
      render: (v: number) => (v > 0 ? v : <Typography.Text type="secondary">不限</Typography.Text>),
    },
    {
      title: '图片上限（按模型）',
      width: 145,
      align: 'right',
      render: (_, c) => {
        const rules = Object.keys(c.model_max_images ?? {}).length
        return (
          <Space size={4} wrap>
            {rules > 0 && <Tag color="blue">{rules} 个模型</Tag>}
            {c.max_request_images > 0 ? (
              <Tag>默认 {c.max_request_images} 张</Tag>
            ) : rules === 0 ? (
              <Typography.Text type="secondary">不限</Typography.Text>
            ) : null}
          </Space>
        )
      },
    },
    {
      title: '请求头复写',
      width: 110,
      align: 'right',
      render: (_, c) => {
        const n = Object.keys(c.headers ?? {}).length
        return n > 0 ? <Tag>{n} 项</Tag> : <Typography.Text type="secondary">—</Typography.Text>
      },
    },
    {
      title: '模型数',
      width: 96,
      align: 'right',
      render: (_, c) => (c.models?.length ? `${c.models.length} 个` : <Typography.Text type="secondary">未获取</Typography.Text>),
    },
    {
      title: '操作',
      width: 210,
      render: (_, c) => (
        <Space size={4}>
          <Button
            size="small"
            icon={<RefreshCw size={13} />}
            loading={refreshModels.isPending && refreshModels.variables === c.id}
            onClick={() => refreshModels.mutate(c.id)}
          >
            获取模型
          </Button>
          <Button type="text" size="small" icon={<Pencil size={14} />} onClick={() => setEditing(c)} aria-label="编辑自定义渠道" />
          <Button
            type="text"
            size="small"
            danger
            icon={<Trash2 size={14} />}
            onClick={() => {
              setDelWithAccounts(false)
              remove.reset()
              setDeleting(c)
            }}
            aria-label="删除自定义渠道"
          />
        </Space>
      ),
    },
  ]

  return (
    <Card
      title="自定义渠道（OpenAI 兼容 URL + Key）"
      extra={
        <Button type="primary" size="small" icon={<Plus size={14} />} onClick={() => setEditing('new')}>
          新建自定义渠道
        </Button>
      }
      styles={{ body: { padding: channels.length ? 0 : 16 } }}
    >
      <Typography.Paragraph type="secondary" style={{ padding: channels.length ? '12px 16px 0' : 0, marginTop: 0 }}>
        支持接入任意 OpenAI 兼容站点（每个账号自带 URL 与 API Key，可批量导入 <code>URL----KEY</code> 文本）。每个自定义渠道默认维护一套统一可用模型，点击“获取模型”会随机挑选一个可用 Key 请求 <code>/v1/models</code>。
      </Typography.Paragraph>
      {channels.length === 0 ? (
        <Typography.Text type="secondary">还没有自定义渠道，点击右上角创建一个。</Typography.Text>
      ) : (
        <Table<CustomChannel> rowKey="id" size="small" columns={columns} dataSource={channels} pagination={false} />
      )}

      {editing && (
        <CustomChannelEditor
          initial={editing === 'new' ? null : editing}
          onClose={() => setEditing(null)}
          onSaved={() => {
            setEditing(null)
            invalidate()
          }}
        />
      )}

      <Modal
        title={deleting ? `删除自定义渠道「${deleting.name}」` : '删除自定义渠道'}
        open={!!deleting}
        onCancel={() => setDeleting(null)}
        okText="确认删除"
        okButtonProps={{ danger: true }}
        cancelText="取消"
        confirmLoading={remove.isPending}
        onOk={() => deleting && remove.mutate({ id: deleting.id, deleteAccounts: delWithAccounts })}
      >
        <Space direction="vertical" size={10} style={{ width: '100%' }}>
          <Typography.Text>
            删除后该渠道定义将从设置中移除。如果该渠道下仍有账号，需勾选同时删除账号。
          </Typography.Text>
          <Checkbox checked={delWithAccounts} onChange={(e) => setDelWithAccounts(e.target.checked)}>
            同时永久删除该渠道下的所有账号
          </Checkbox>
          {remove.isError && <Alert type="error" showIcon message={String(remove.error)} />}
        </Space>
      </Modal>
    </Card>
  )
}

function CustomChannelEditor(props: { initial: CustomChannel | null; onClose: () => void; onSaved: () => void }) {
  const c = props.initial
  const [id, setId] = useState(c?.id ?? '')
  const [name, setName] = useState(c?.name ?? '')
  const [enabled, setEnabled] = useState(c?.enabled ?? true)
  const [platformType, setPlatformType] = useState<CustomPlatformType>(c?.platform_type ?? 'auto')
  const [defaultBaseURL, setDefaultBaseURL] = useState(c?.default_base_url ?? '')
  const [defaultInflight, setDefaultInflight] = useState<number>(c?.default_inflight ?? 0)
  const [maxImages, setMaxImages] = useState<number>(c?.max_request_images ?? 0)
  const [note, setNote] = useState(c?.note ?? '')
  const [headers, setHeaders] = useState<HeaderRow[]>(
    Object.entries(c?.headers ?? {}).map(([key, value]) => ({ key, value })),
  )
  const [modelImgRows, setModelImgRows] = useState<ModelImageRow[]>(
    Object.entries(c?.model_max_images ?? {}).map(([model, limit]) => ({ model, limit })),
  )
  const [modelsText, setModelsText] = useState((c?.models ?? []).map((m) => m.id).join('\n'))
  const [editModels, setEditModels] = useState(false)

  const save = useMutation({
    mutationFn: () => {
      const hdrMap: Record<string, string> = {}
      for (const h of headers) {
        const k = h.key.trim()
        if (k) hdrMap[k] = h.value.trim()
      }
      const modelMaxImages: Record<string, number> = {}
      for (const r of modelImgRows) {
        const mk = r.model.trim()
        if (mk && r.limit !== 0) modelMaxImages[mk] = r.limit
      }
      const body: Record<string, unknown> = {
        id: id.trim().toLowerCase(),
        name: name.trim() || id.trim(),
        enabled,
        platform_type: platformType,
        default_base_url: defaultBaseURL.trim(),
        default_inflight: defaultInflight,
        max_request_images: maxImages,
        model_max_images: modelMaxImages,
        headers: hdrMap,
        note: note.trim(),
      }
      if (editModels) {
        body.models = modelsText
          .split(/[\r\n,]+/)
          .map((x) => x.trim())
          .filter(Boolean)
          .map((mid) => ({ id: mid, name: mid }))
      }
      return c
        ? put<CustomChannel>(`/api/v2/custom-channels/${c.id}`, body)
        : post<CustomChannel>('/api/v2/custom-channels', body)
    },
    onSuccess: props.onSaved,
  })

  return (
    <Modal
      title={c ? `编辑自定义渠道：${c.name}` : '新建自定义渠道'}
      open
      width={680}
      onCancel={props.onClose}
      okText="保存"
      cancelText="取消"
      confirmLoading={save.isPending}
      okButtonProps={{ disabled: !id.trim() || !name.trim() }}
      onOk={() => save.mutate()}
    >
      <Space direction="vertical" size={12} style={{ width: '100%' }}>
        <Row gutter={12}>
          <Col span={12}>
            <Typography.Text type="secondary">渠道 ID（小写字母/数字/-/_，创建后不可改）</Typography.Text>
            <Input
              className="mono"
              disabled={!!c}
              value={id}
              onChange={(e) => setId(e.target.value)}
              placeholder="例如：zako"
            />
          </Col>
          <Col span={12}>
            <Typography.Text type="secondary">显示名称</Typography.Text>
            <Input value={name} onChange={(e) => setName(e.target.value)} placeholder="例如：Zako 中转" />
          </Col>
        </Row>
        <div>
          <Typography.Text type="secondary">平台类型（用于余额查询，默认单位为美元 USD）</Typography.Text>
          <Select
            style={{ width: '100%', marginTop: 4 }}
            value={platformType}
            onChange={(v) => setPlatformType(v as CustomPlatformType)}
            options={PLATFORM_OPTIONS}
          />
        </div>
        <div>
          <Typography.Text type="secondary">默认 Base URL（可选；账号自带 URL 时优先用账号 URL，自动拼接 /v1）</Typography.Text>
          <Input
            className="mono"
            value={defaultBaseURL}
            onChange={(e) => setDefaultBaseURL(e.target.value)}
            placeholder="https://zako.abq.asia"
          />
        </div>
        <Row gutter={12}>
          <Col span={8}>
            <Typography.Text type="secondary">单账号默认并发（0 = 不限）</Typography.Text>
            <InputNumber
              min={0}
              max={10000}
              style={{ width: '100%' }}
              value={defaultInflight}
              onChange={(v) => setDefaultInflight(v ?? 0)}
            />
          </Col>
          <Col span={8}>
            <Typography.Text type="secondary">默认最大图片（0 = 不限）</Typography.Text>
            <InputNumber
              min={0}
              max={1000}
              style={{ width: '100%' }}
              value={maxImages}
              onChange={(v) => setMaxImages(v ?? 0)}
            />
          </Col>
          <Col span={8}>
            <Typography.Text type="secondary">启用状态</Typography.Text>
            <div style={{ marginTop: 4 }}>
              <Switch checked={enabled} onChange={setEnabled} />
            </div>
          </Col>
        </Row>
        <div>
          <Space style={{ width: '100%', justifyContent: 'space-between', marginBottom: 4 }}>
            <Typography.Text type="secondary">
              按模型设置最大图片数（优先于渠道默认；支持通配符如 <code>gpt-4*</code>，也可在「模型」页逐行配置；-1 = 该模型不限）
            </Typography.Text>
            <Button
              size="small"
              icon={<Plus size={13} />}
              onClick={() => setModelImgRows((rs) => [...rs, { model: '', limit: 4 }])}
            >
              添加模型图片上限
            </Button>
          </Space>
          <Space direction="vertical" size={6} style={{ width: '100%' }}>
            {modelImgRows.map((row, i) => (
              <Space.Compact key={i} block>
                <Input
                  className="mono"
                  style={{ flex: 1 }}
                  placeholder="模型 ID 或通配符，如 gpt-4o / claude-*"
                  value={row.model}
                  onChange={(e) =>
                    setModelImgRows((rs) => rs.map((x, j) => (j === i ? { ...x, model: e.target.value } : x)))
                  }
                />
                <InputNumber
                  min={-1}
                  max={1000}
                  style={{ width: 140 }}
                  placeholder="张数 (-1不限)"
                  value={row.limit}
                  onChange={(v) =>
                    setModelImgRows((rs) => rs.map((x, j) => (j === i ? { ...x, limit: v ?? 0 } : x)))
                  }
                />
                <Button
                  danger
                  icon={<Trash2 size={14} />}
                  onClick={() => setModelImgRows((rs) => rs.filter((_, j) => j !== i))}
                />
              </Space.Compact>
            ))}
          </Space>
        </div>
        <div>
          <Space style={{ width: '100%', justifyContent: 'space-between', marginBottom: 4 }}>
            <Typography.Text type="secondary">请求头复写（非空值新增/覆盖，留空值可移除默认头）</Typography.Text>
            <Button
              size="small"
              icon={<Plus size={13} />}
              onClick={() => setHeaders((hs) => [...hs, { key: '', value: '' }])}
            >
              添加请求头
            </Button>
          </Space>
          <Space direction="vertical" size={6} style={{ width: '100%' }}>
            {headers.map((h, i) => (
              <Space.Compact key={i} block>
                <Input
                  className="mono"
                  style={{ width: 220 }}
                  placeholder="Header 名称，如 User-Agent"
                  value={h.key}
                  onChange={(e) =>
                    setHeaders((hs) => hs.map((x, j) => (j === i ? { ...x, key: e.target.value } : x)))
                  }
                />
                <Input
                  className="mono"
                  style={{ flex: 1 }}
                  placeholder="值（留空 = 删除该默认头）"
                  value={h.value}
                  onChange={(e) =>
                    setHeaders((hs) => hs.map((x, j) => (j === i ? { ...x, value: e.target.value } : x)))
                  }
                />
                <Button
                  danger
                  icon={<Trash2 size={14} />}
                  onClick={() => setHeaders((hs) => hs.filter((_, j) => j !== i))}
                />
              </Space.Compact>
            ))}
          </Space>
        </div>
        <div>
          <Checkbox checked={editModels} onChange={(e) => setEditModels(e.target.checked)}>
            手动编辑渠道模型列表（通常可直接用“获取模型”从 /v1/models 自动拉取）
          </Checkbox>
          {editModels && (
            <Input.TextArea
              className="mono"
              rows={4}
              style={{ marginTop: 6 }}
              value={modelsText}
              onChange={(e) => setModelsText(e.target.value)}
              placeholder={'每行一个模型 ID\ngpt-4o\nclaude-sonnet-4'}
            />
          )}
        </div>
        <div>
          <Typography.Text type="secondary">备注（可选）</Typography.Text>
          <Input value={note} onChange={(e) => setNote(e.target.value)} />
        </div>
        {save.isError && <Alert type="error" showIcon message={String(save.error)} />}
      </Space>
    </Modal>
  )
}
