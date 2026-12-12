import { useState } from 'react'
import { Button, Card, Col, Input, InputNumber, Row, Space, Switch, Typography } from 'antd'
import type { SettingsView } from '../api'
import { useSaveSettings } from './hooks'

const builtIns: Record<string, string> = { intl: 'WorkBuddy 国际版', cn: 'WorkBuddy 国内版', codearts: 'CodeArts', raccoon: '小浣熊', mistral: 'Mistral', 'google-ai-plan': 'Google AI Ultra', 'mistral-vibe': 'Mistral Vibe (ACP)' }

function validTokens(value: string) {
  return /^\d+k?$/i.test(value) && Number(value.replace(/k$/i, '000')) <= 2147483647
}

export function HistorySection({ s }: { s: SettingsView }) {
  const save = useSaveSettings()
  const [draft, setDraft] = useState<Record<string, string | number | boolean>>({})
  const channels = { ...builtIns, ...Object.fromEntries((s.custom_channels ?? []).map(c => [c.id, c.name || c.id])) }
  const edit = (key: string, value: string | number | boolean) => setDraft(prev => ({ ...prev, [key]: value }))
  const invalid = Object.entries(draft).some(([k, v]) => k.endsWith('_tokens') && typeof v === 'string' && !validTokens(v))
  return <Card title="输入截断与用量报告" extra={<Button type="primary" size="small" loading={save.isPending}
    disabled={invalid || !Object.keys(draft).length} onClick={() => save.mutate({ upstream: draft }, { onSuccess: () => setDraft({}) })}>保存</Button>}>
    <Typography.Paragraph type="secondary">Token 上限保留输入开头，例如 128k = 128,000 个本地估算 Token；后续消息可能被截掉。MiB 上限按请求体大小删除最旧的完整轮次，并保留当前轮。两项都设置时先截 Token，再裁 MiB；0 表示关闭该项。</Typography.Paragraph>
    <Space orientation="vertical" size="middle" style={{ width: '100%' }}>
      {Object.entries(channels).map(([id, name]) => {
        const mib = `${id}_history_limit_mib` as const
        const tokens = `${id}_history_limit_tokens` as const
        const text = String(draft[tokens] ?? s.upstream[tokens] ?? 0)
        return <Row key={id} align="middle" gutter={[12, 4]}>
          <Col xs={24} md={6}><strong>{name}</strong></Col>
          <Col xs={12} md={9}><Input aria-label={`${name} 输入 Token 上限`} suffix="Token" value={text} disabled={save.isPending}
            status={validTokens(text) ? undefined : 'error'} onChange={e => edit(tokens, e.target.value.trim())} /></Col>
          <Col xs={12} md={9}><InputNumber aria-label={`${name} 历史裁剪阈值`} suffix="MiB" style={{ width: '100%' }} min={0} max={1024} step={0.1}
            value={Number(draft[mib] ?? s.upstream[mib] ?? 0)} disabled={save.isPending} onChange={v => edit(mib, v ?? 0)} /></Col>
        </Row>
      })}
      {invalid && <Typography.Text type="danger">请输入非负整数或 k 格式（如 128k），最大 2,147,483,647。</Typography.Text>}
      <Space><Switch aria-label="向客户端加回裁掉的估算 Token" disabled={save.isPending}
        checked={Boolean(draft.history_report_removed_tokens ?? s.upstream.history_report_removed_tokens)}
        onChange={on => edit('history_report_removed_tokens', on)} /><strong>向客户端加回裁掉的估算 Token</strong></Space>
      <Typography.Text type="secondary">默认关闭：上游报告 100 个输入 Token，就返回 100。开启后，若裁掉约 166,676 个，将报告 166,776；下游按 usage 计费时可能多扣额度。</Typography.Text>
      {save.isError && <Typography.Text type="danger">{String(save.error)}</Typography.Text>}
    </Space>
  </Card>
}
