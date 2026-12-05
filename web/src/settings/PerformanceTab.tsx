import { useEffect, useState } from 'react'
import { Button, Card, Col, Input, InputNumber, Row, Space, Typography } from 'antd'
import type { SettingsView } from '../api'
import { ConcurrencySection } from './ConcurrencySection'
import { RuntimeTuningSection } from './RuntimeTuningSection'
import { HistorySection } from './HistorySection'
import { useSaveSettings } from './hooks'

const limitInfo: Record<string, { label: string; hint: string; unit: string }> = {
  reserve_credits: { label: '保留积分线', hint: '余额不高于此值的账号停止接单，避免被扣到零触发上游提醒短信。0 = 关闭。', unit: '积分' },
  daily_token_limit: { label: '每日 Token 上限', hint: '每个账号当天累计 token 达到后停到次日零点。0 = 不限。', unit: 'tokens' },
  daily_credit_limit: { label: '每日积分上限', hint: '每个账号当天花费达到后只停付费模型，免费模型照常。0 = 不限。', unit: '积分' },
  model_daily_token_limit: { label: '单模型每日 Token 上限', hint: '只停用到顶的那一个模型，账号的其它模型照常。0 = 不限。', unit: 'tokens' },
  expiring_window_days: { label: '临期积分优先窗口', hint: '最早到期的积分包落在此天数内的账号优先接单（偏好，不是限制）。0 = 关闭。', unit: '天' },
}

function LimitRow(props: { name: string; info: { label: string; hint: string; unit: string }; entry: SettingsView['limits'][string]; onSave: (b: Record<string, unknown>) => void }) {
  const { entry } = props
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

function UpstreamTimeoutsSection({ s }: { s: SettingsView }) {
  const save = useSaveSettings()
  const [hdr, setHdr] = useState(String(s.upstream.header_timeout_seconds))
  const [idle, setIdle] = useState(String(s.upstream.idle_timeout_seconds))
  useEffect(() => {
    setHdr(String(s.upstream.header_timeout_seconds))
    setIdle(String(s.upstream.idle_timeout_seconds))
  }, [s.upstream.header_timeout_seconds, s.upstream.idle_timeout_seconds])
  const [token, setToken] = useState('')
  const [tokenFile, setTokenFile] = useState(s.upstream.device_token_file)
  const [credits, setCredits] = useState(String(s.credits_refresh_hours))

  const upstream: Record<string, unknown> = {
    header_timeout_seconds: Number(hdr),
    idle_timeout_seconds: Number(idle),
    device_token_file: tokenFile,
  }
  if (token) upstream.device_token = token

  return (
    <Card
      title="上游超时与设备 Token"
      extra={
        <Button
          type="primary"
          size="small"
          loading={save.isPending}
          onClick={() => {
            save.mutate(
              {
                upstream,
                credits_refresh_hours: Number(credits),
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
        上游超时配置保存后<b>立即对新请求热生效</b>，不重启进程、不打断当前在飞的流式请求。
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
      </Row>
      {save.isError && <Typography.Text type="danger" style={{ display: 'block', marginTop: 8 }}>{String(save.error)}</Typography.Text>}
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

export default function PerformanceTab({ s }: { s: SettingsView }) {
  const save = useSaveSettings()
  return (
    <Space direction="vertical" size={16} style={{ width: '100%' }}>
      <ConcurrencySection s={s} />
      <RuntimeTuningSection s={s} />
      <UpstreamTimeoutsSection s={s} />
      <HistorySection s={s} />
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
      <TpsSection s={s} />
    </Space>
  )
}
