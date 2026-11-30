import { useEffect, useState } from 'react'
import { Button, Card, InputNumber, Space, Table, Tag, Typography } from 'antd'
import type { ColumnsType } from 'antd/es/table'
import type { SettingsView } from '../api'
import { buildRealmOptions } from '../format'
import { useSaveSettings } from './SettingsPage'

interface Row {
  key: string
  label: string
  defaultVal: number
  effective: number
  overrideVal: number | null
}

export function ConcurrencySection({ s }: { s: SettingsView }) {
  const save = useSaveSettings()
  const ci = s.channel_inflight
  const overrides = ci?.overrides ?? {}
  const defaults = ci?.defaults ?? {}
  const effective = ci?.effective ?? {}

  const scopeList = [
    { value: 'global', label: '全局默认（兜底）' },
    ...buildRealmOptions(s.custom_channels),
  ]

  const [draft, setDraft] = useState<Record<string, number | null>>({})

  useEffect(() => {
    const init: Record<string, number | null> = {}
    for (const sc of scopeList) {
      init[sc.value] = Object.prototype.hasOwnProperty.call(overrides, sc.value) ? overrides[sc.value] : null
    }
    setDraft(init)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [s.channel_inflight, s.custom_channels])

  const dirty = scopeList.some((sc) => {
    const cur = Object.prototype.hasOwnProperty.call(overrides, sc.value) ? overrides[sc.value] : null
    return (draft[sc.value] ?? null) !== cur
  })

  const rows: Row[] = scopeList.map((sc) => ({
    key: sc.value,
    label: sc.label,
    defaultVal: defaults[sc.value] ?? 0,
    effective: effective[sc.value] ?? 0,
    overrideVal: draft[sc.value] ?? null,
  }))

  const columns: ColumnsType<Row> = [
    {
      title: '渠道',
      dataIndex: 'label',
      render: (_, r) => (
        <span>
          <b>{r.label}</b>{' '}
          <span className="mono dim" style={{ fontSize: 12 }}>
            {r.key}
          </span>
        </span>
      ),
    },
    {
      title: '内置 / 渠道默认',
      dataIndex: 'defaultVal',
      width: 140,
      align: 'right',
      render: (v: number) => (v > 0 ? v : <Typography.Text type="secondary">不限</Typography.Text>),
    },
    {
      title: '当前生效',
      dataIndex: 'effective',
      width: 110,
      align: 'right',
      render: (v: number) => (v > 0 ? <Tag color="processing">{v}</Tag> : <Tag>不限</Tag>),
    },
    {
      title: '自定义并发上限（留空 = 默认，0 = 不限）',
      width: 260,
      render: (_, r) => (
        <Space>
          <InputNumber
            min={0}
            max={10000}
            style={{ width: 140 }}
            value={r.overrideVal}
            placeholder={r.defaultVal > 0 ? `默认 ${r.defaultVal}` : '继承 / 不限'}
            onChange={(v) => setDraft((d) => ({ ...d, [r.key]: v ?? null }))}
            aria-label={`${r.label} 并发上限`}
          />
          {r.overrideVal !== null && (
            <Button size="small" type="link" onClick={() => setDraft((d) => ({ ...d, [r.key]: null }))}>
              恢复默认
            </Button>
          )}
        </Space>
      ),
    },
  ]

  const onSave = () => {
    const patch: Record<string, number | null> = {}
    for (const sc of scopeList) {
      const cur = Object.prototype.hasOwnProperty.call(overrides, sc.value) ? overrides[sc.value] : null
      const next = draft[sc.value] ?? null
      if (next !== cur) {
        patch[sc.value] = next
      }
    }
    save.mutate({ channel_inflight: patch })
  }

  return (
    <Card
      title="单账号并发限制"
      extra={
        <Button type="primary" size="small" disabled={!dirty} loading={save.isPending} onClick={onSave}>
          保存并发设置
        </Button>
      }
      styles={{ body: { padding: 0 } }}
    >
      <Typography.Paragraph type="secondary" style={{ padding: '12px 16px 0', margin: 0 }}>
        控制每个账号同时处理的最大请求数（Mistral 内置默认 100）。优先级：<b>单账号自定义并发 &gt; 渠道并发设置 &gt; 全局默认</b>，修改后立即热生效，无需重启。单账号可在“账号详情”或批量操作里单独覆盖。
      </Typography.Paragraph>
      <Table<Row> rowKey="key" size="small" columns={columns} dataSource={rows} pagination={false} style={{ marginTop: 8 }} />
      {save.isError && <Typography.Text type="danger" style={{ padding: 12, display: 'block' }}>{String(save.error)}</Typography.Text>}
    </Card>
  )
}
