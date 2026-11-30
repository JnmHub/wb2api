import { useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Alert, Button, Card, Checkbox, Input, Modal, Select, Space, Switch, Tag, Typography } from 'antd'
import { Plus, Shuffle, Trash2, Unlink } from 'lucide-react'
import { post, put, type ProxySlot, type SettingsView } from '../api'
import { buildRealmOptions, getRealmLabel } from '../format'

type Row = Pick<ProxySlot, 'id' | 'name' | 'url' | 'enabled'> & Partial<ProxySlot>

export function ProxySection({ s }: { s: SettingsView }) {
  const qc = useQueryClient()
  const [rows, setRows] = useState<Row[]>(s.proxy_slots.map((x) => ({ ...x })))
  const [dirty, setDirty] = useState(false)
  const [selectedIds, setSelectedIds] = useState<string[]>([])
  const [assignOpen, setAssignOpen] = useState(false)
  const [clearOpen, setClearOpen] = useState(false)
  const [targetRealm, setTargetRealm] = useState<string>(s.realm.current || 'intl')
  const [feedback, setFeedback] = useState<{ ok: boolean; text: string } | null>(null)

  const counts = s.proxy_slot_counts ?? {}
  const channelOpts = buildRealmOptions(s.custom_channels)
  const effectiveTargetRealm = channelOpts.some((o) => o.value === targetRealm)
    ? targetRealm
    : (channelOpts[0]?.value ?? 'intl')
  const savedIds = rows.map((r) => r.id).filter(Boolean)

  const save = useMutation({
    mutationFn: () => put<{ slots: ProxySlot[] }>('/api/v2/proxy-slots', { slots: rows.filter((r) => r.url.trim()) }),
    onSuccess: (r) => {
      setRows(r.slots.map((x) => ({ ...x })))
      setDirty(false)
      setSelectedIds((cur) => cur.filter((id) => r.slots.some((sl) => sl.id === id)))
      void qc.invalidateQueries({ queryKey: ['settings'] })
    },
  })

  const assign = useMutation({
    mutationFn: () =>
      post<{ ok: boolean; realm: string; total: number; updated: number; failed: number; distribution: Record<string, number> }>(
        '/api/v2/proxy-slots/assign',
        { slot_ids: selectedIds, realm: effectiveTargetRealm },
      ),
    onSuccess: (r) => {
      const detail = Object.entries(r.distribution)
        .map(([k, v]) => `${k}: ${v}`)
        .join('，')
      setFeedback({
        ok: true,
        text: `已将「${getRealmLabel(r.realm, s.custom_channels)}」的 ${r.updated}/${r.total} 个账号随机平均分配到 ${selectedIds.length} 个代理（${detail}）`,
      })
      setAssignOpen(false)
      void qc.invalidateQueries({ queryKey: ['settings'] })
      void qc.invalidateQueries({ queryKey: ['accounts'] })
      void qc.invalidateQueries({ queryKey: ['accounts-summary'] })
    },
  })

  const clearChannel = useMutation({
    mutationFn: () =>
      post<{ ok: boolean; realm: string; total: number; cleared: number; failed: number }>(
        '/api/v2/proxy-slots/clear',
        { realm: effectiveTargetRealm },
      ),
    onSuccess: (r) => {
      setFeedback({
        ok: true,
        text: `已清空「${getRealmLabel(r.realm, s.custom_channels)}」渠道 ${r.cleared} 个账号的代理设置（共 ${r.total} 个账号，已同时清除代理槽与直填代理）`,
      })
      setClearOpen(false)
      void qc.invalidateQueries({ queryKey: ['settings'] })
      void qc.invalidateQueries({ queryKey: ['accounts'] })
      void qc.invalidateQueries({ queryKey: ['accounts-summary'] })
    },
  })

  const edit = (i: number, patch: Partial<Row>) => {
    setRows((rs) => rs.map((r, j) => (j === i ? { ...r, ...patch } : r)))
    setDirty(true)
  }

  const toggleSelect = (id: string, checked: boolean) => {
    if (!id) return
    setSelectedIds((cur) => (checked ? [...new Set([...cur, id])] : cur.filter((x) => x !== id)))
  }

  const allSelected = savedIds.length > 0 && savedIds.every((id) => selectedIds.includes(id))

  return (
    <Card
      title="代理槽"
      extra={
        <Space wrap>
          {dirty && <Tag color="warning">未保存</Tag>}
          {savedIds.length > 0 && (
            <Button
              size="small"
              icon={<Shuffle size={14} />}
              disabled={selectedIds.length === 0 || dirty}
              title={dirty ? '请先保存代理槽修改' : selectedIds.length === 0 ? '请先勾选至少一个代理槽' : undefined}
              onClick={() => {
                setFeedback(null)
                assign.reset()
                setAssignOpen(true)
              }}
            >
              分配代理{selectedIds.length > 0 ? ` (${selectedIds.length})` : ''}
            </Button>
          )}
          <Button
            size="small"
            icon={<Unlink size={14} />}
            onClick={() => {
              setFeedback(null)
              clearChannel.reset()
              setClearOpen(true)
            }}
          >
            按渠道取消代理
          </Button>
          <Button
            size="small"
            icon={<Plus size={14} />}
            onClick={() => {
              setRows((rs) => [...rs, { id: '', name: '', url: '', enabled: true }])
              setDirty(true)
            }}
          >
            添加
          </Button>
          <Button size="small" type="primary" disabled={!dirty} loading={save.isPending} onClick={() => save.mutate()}>
            保存代理槽
          </Button>
        </Space>
      }
    >
      <Typography.Paragraph type="secondary">
        给账号绑定出口代理（http / https / socks5）。勾选 1 个或多个已保存的代理槽后，可点击「分配代理」为指定渠道的全部账号随机且平均分配代理；也可一键按渠道批量取消代理恢复直连。
      </Typography.Paragraph>
      {feedback && (
        <Alert
          type={feedback.ok ? 'success' : 'error'}
          showIcon
          closable
          onClose={() => setFeedback(null)}
          message={feedback.text}
          style={{ marginBottom: 12 }}
        />
      )}
      {rows.length === 0 ? (
        <Typography.Text type="secondary">还没有代理槽，所有账号直连。</Typography.Text>
      ) : (
        <Space direction="vertical" size={8} style={{ width: '100%' }}>
          {savedIds.length > 0 && (
            <Space>
              <Checkbox
                checked={allSelected}
                indeterminate={selectedIds.length > 0 && !allSelected}
                onChange={(e) => setSelectedIds(e.target.checked ? savedIds : [])}
              >
                全选已保存代理（已选 {selectedIds.length} / {savedIds.length}）
              </Checkbox>
              <Button
                size="small"
                type="link"
                onClick={() => setSelectedIds(rows.filter((r) => r.id && r.enabled).map((r) => r.id))}
              >
                仅选已启用
              </Button>
            </Space>
          )}
          {rows.map((r, i) => (
            <div key={r.id || 'new' + i} style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
              <Checkbox
                disabled={!r.id}
                checked={!!r.id && selectedIds.includes(r.id)}
                onChange={(e) => toggleSelect(r.id, e.target.checked)}
                aria-label={`选择代理 ${r.id || '新'}`}
              />
              <Space.Compact style={{ flex: 1 }}>
                <span className="mono dim" style={{ width: 64, textAlign: 'center', lineHeight: '32px' }}>
                  {r.id || '新'}
                </span>
                <Input style={{ width: 160 }} placeholder="名称" value={r.name} onChange={(e) => edit(i, { name: e.target.value })} />
                <Input
                  className="mono"
                  style={{ flex: 1 }}
                  placeholder="http://host:port 或 socks5://host:port"
                  value={r.url}
                  onChange={(e) => edit(i, { url: e.target.value })}
                />
                <span style={{ padding: '0 8px', lineHeight: '32px' }}>
                  <Switch size="small" checked={r.enabled} onChange={(v) => edit(i, { enabled: v })} aria-label="启用" />
                </span>
                <Button
                  danger
                  icon={<Trash2 size={14} />}
                  aria-label="删除代理槽"
                  onClick={() => {
                    setRows((rs) => rs.filter((_, j) => j !== i))
                    if (r.id) setSelectedIds((cur) => cur.filter((x) => x !== r.id))
                    setDirty(true)
                  }}
                />
              </Space.Compact>
              {r.id && (
                <Tag style={{ minWidth: 68, textAlign: 'center', margin: 0 }}>
                  {counts[r.id] ?? 0} 账号
                </Tag>
              )}
            </div>
          ))}
        </Space>
      )}
      {save.isError && <Typography.Text type="danger">{String(save.error)}</Typography.Text>}

      <Modal
        title="随机平均分配代理"
        open={assignOpen}
        onCancel={() => setAssignOpen(false)}
        okText="确认分配"
        cancelText="取消"
        confirmLoading={assign.isPending}
        onOk={() => assign.mutate()}
      >
        <Space direction="vertical" size={12} style={{ width: '100%' }}>
          <Typography.Text>
            已选择 <b>{selectedIds.length}</b> 个代理槽：
            <span className="mono"> {selectedIds.join(', ')}</span>
          </Typography.Text>
          <div>
            <Typography.Text type="secondary">选择目标渠道（将该渠道下所有账号随机且平均分配到上述代理）</Typography.Text>
            <Select
              style={{ width: '100%', marginTop: 4 }}
              value={effectiveTargetRealm}
              onChange={setTargetRealm}
              options={channelOpts}
            />
          </div>
          {assign.isError && <Alert type="error" showIcon message={String(assign.error)} />}
        </Space>
      </Modal>

      <Modal
        title="按渠道批量取消代理"
        open={clearOpen}
        onCancel={() => setClearOpen(false)}
        okText="确认清空代理"
        okButtonProps={{ danger: true }}
        cancelText="取消"
        confirmLoading={clearChannel.isPending}
        onOk={() => clearChannel.mutate()}
      >
        <Space direction="vertical" size={12} style={{ width: '100%' }}>
          <Typography.Text>
            清空指定渠道下所有账号的<b>代理槽绑定</b>与<b>直填代理 URL</b>，恢复全部直连。
          </Typography.Text>
          <div>
            <Typography.Text type="secondary">选择目标渠道</Typography.Text>
            <Select
              style={{ width: '100%', marginTop: 4 }}
              value={effectiveTargetRealm}
              onChange={setTargetRealm}
              options={channelOpts}
            />
          </div>
          {clearChannel.isError && <Alert type="error" showIcon message={String(clearChannel.error)} />}
        </Space>
      </Modal>
    </Card>
  )
}
