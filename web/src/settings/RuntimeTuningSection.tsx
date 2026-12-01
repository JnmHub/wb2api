import { useEffect, useState } from 'react'
import { Alert, Button, Card, Col, Divider, InputNumber, Popconfirm, Row, Space, Switch, Tag, Typography } from 'antd'
import type { RuntimeConfig, SettingsView } from '../api'
import { useSaveSettings } from './SettingsPage'

const FALLBACK_RUNTIME: RuntimeConfig = {
  sched_top_k: 1,
  max_attempts: 5,
  sticky_escape_ttft_ms: 15000,
  sticky_escape_error_rate: 0.5,
  per_account_inflight: 0,
  redis_inflight: 0,
  redis_wait_ms: 0,
  shared_limit_fail_open: false,
  max_body_mb: 16,
  first_output_ms: 0,
  downstream_write_ms: 30000,
}

const RUNTIME_KEYS: (keyof RuntimeConfig)[] = [
  'sched_top_k',
  'max_attempts',
  'sticky_escape_ttft_ms',
  'sticky_escape_error_rate',
  'per_account_inflight',
  'redis_inflight',
  'redis_wait_ms',
  'shared_limit_fail_open',
  'max_body_mb',
  'first_output_ms',
  'downstream_write_ms',
]

export function RuntimeTuningSection({ s }: { s: SettingsView }) {
  const save = useSaveSettings()
  const current: RuntimeConfig = { ...FALLBACK_RUNTIME, ...(s.runtime ?? {}) }
  const defaults: RuntimeConfig = { ...FALLBACK_RUNTIME, ...(s.runtime_defaults ?? {}) }
  const redisConnected = Boolean(s.redis_connected)

  const [draft, setDraft] = useState<RuntimeConfig>(current)
  const [savedOk, setSavedOk] = useState(false)

  useEffect(() => {
    setDraft({ ...FALLBACK_RUNTIME, ...(s.runtime ?? {}) })
  }, [s.runtime])

  const dirty = RUNTIME_KEYS.some((k) => draft[k] !== current[k])
  const hasOverride = RUNTIME_KEYS.some((k) => current[k] !== defaults[k])

  const setField = <K extends keyof RuntimeConfig>(key: K, val: RuntimeConfig[K]) => {
    setSavedOk(false)
    setDraft((prev) => ({ ...prev, [key]: val }))
  }

  const onSave = () => {
    const patchBody: Record<string, unknown> = {}
    for (const k of RUNTIME_KEYS) {
      if (draft[k] !== current[k]) {
        patchBody[k] = draft[k]
      }
    }
    if (Object.keys(patchBody).length === 0) return
    save.mutate(
      { runtime: patchBody },
      {
        onSuccess: () => setSavedOk(true),
      },
    )
  }

  const onResetDefaults = () => {
    const clearBody: Record<string, null> = {}
    for (const k of RUNTIME_KEYS) {
      clearBody[k] = null
    }
    save.mutate(
      { runtime: clearBody },
      {
        onSuccess: () => setSavedOk(true),
      },
    )
  }

  return (
    <Card
      title="运行态调优参数（保存即热生效）"
      extra={
        <Space size={8}>
          <Popconfirm
            title="恢复全部运行态参数为启动默认值？"
            description="将清除面板中保存的运行态覆盖项，立即回退到启动命令行参数 / 环境变量的初始值。"
            okText="恢复默认"
            cancelText="取消"
            disabled={!hasOverride || save.isPending}
            onConfirm={onResetDefaults}
          >
            <Button size="small" disabled={!hasOverride || save.isPending}>
              恢复启动默认
            </Button>
          </Popconfirm>
          <Button type="primary" size="small" disabled={!dirty || save.isPending} loading={save.isPending} onClick={onSave}>
            保存并热生效
          </Button>
        </Space>
      }
    >
      <Typography.Paragraph type="secondary" style={{ marginTop: 0 }}>
        命令行参数与环境变量仅作为首次启动的初始默认值；在此保存后会持久化写入 <code>settings.json</code>（及 PostgreSQL{' '}
        <code>wb_settings</code>），<b>立即对新请求热生效，无需重启进程，不中断在飞流式请求</b>。
      </Typography.Paragraph>

      {savedOk && !dirty && (
        <Alert type="success" showIcon closable onClose={() => setSavedOk(false)} style={{ marginBottom: 12 }} message="运行态调优参数已保存并实时热生效。" />
      )}
      {save.isError && (
        <Alert type="error" showIcon style={{ marginBottom: 12 }} message="保存失败" description={String(save.error)} />
      )}

      <Divider style={{ margin: '8px 0 12px', fontSize: 13 }}>
        调度与均衡
      </Divider>
      <Row gutter={[14, 14]}>
        <Col xs={24} md={12} lg={6}>
          <Typography.Text strong>sched_top_k</Typography.Text>
          <InputNumber
            min={1}
            max={64}
            precision={0}
            style={{ width: '100%', marginTop: 4 }}
            value={draft.sched_top_k}
            onChange={(v) => setField('sched_top_k', Number(v ?? 1))}
            aria-label="sched_top_k"
          />
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            从负载最低的 K 个就绪账号中择优选号（1 = 严格最低；调大可避免流量集中砸单号）。启动默认：{defaults.sched_top_k}
          </Typography.Text>
        </Col>
        <Col xs={24} md={12} lg={6}>
          <Typography.Text strong>max_attempts</Typography.Text>
          <InputNumber
            min={1}
            max={50}
            precision={0}
            style={{ width: '100%', marginTop: 4 }}
            value={draft.max_attempts}
            onChange={(v) => setField('max_attempts', Number(v ?? 5))}
            aria-label="max_attempts"
          />
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            单次请求最多跨账号故障转移尝试次数。启动默认：{defaults.max_attempts}
          </Typography.Text>
        </Col>
        <Col xs={24} md={12} lg={6}>
          <Typography.Text strong>sticky_escape_ttft_ms</Typography.Text>
          <InputNumber
            min={1000}
            max={600000}
            step={1000}
            precision={0}
            addonAfter="ms"
            style={{ width: '100%', marginTop: 4 }}
            value={draft.sticky_escape_ttft_ms}
            onChange={(v) => setField('sticky_escape_ttft_ms', Number(v ?? 15000))}
            aria-label="sticky_escape_ttft_ms"
          />
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            粘性路由账号的 TTFT 均值超过此阈值时触发逃逸换号。启动默认：{defaults.sticky_escape_ttft_ms} ms
          </Typography.Text>
        </Col>
        <Col xs={24} md={12} lg={6}>
          <Typography.Text strong>sticky_escape_error_rate</Typography.Text>
          <InputNumber
            min={0.01}
            max={1}
            step={0.05}
            style={{ width: '100%', marginTop: 4 }}
            value={draft.sticky_escape_error_rate}
            onChange={(v) => setField('sticky_escape_error_rate', Number(v ?? 0.5))}
            aria-label="sticky_escape_error_rate"
          />
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            粘性路由账号的近期错误率超过此值（0.01–1.0）时逃逸换号。启动默认：{defaults.sticky_escape_error_rate}
          </Typography.Text>
        </Col>
      </Row>

      <Divider style={{ margin: '18px 0 12px', fontSize: 13 }}>
        并发与准入
      </Divider>
      <Row gutter={[14, 14]}>
        <Col xs={24} md={12} lg={6}>
          <Typography.Text strong>per_account_inflight</Typography.Text>
          <InputNumber
            min={0}
            max={10000}
            precision={0}
            style={{ width: '100%', marginTop: 4 }}
            value={draft.per_account_inflight}
            onChange={(v) => setField('per_account_inflight', Number(v ?? 0))}
            aria-label="per_account_inflight"
          />
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            本机单账号全局兜底并发上限（0 = 不限；不覆盖 Mistral 等自带默认值的渠道）。启动默认：{defaults.per_account_inflight}
          </Typography.Text>
        </Col>
        <Col xs={24} md={12} lg={6}>
          <Space size={6}>
            <Typography.Text strong>redis_inflight</Typography.Text>
            {redisConnected ? <Tag color="success">Redis 已连接</Tag> : <Tag>未连接 Redis</Tag>}
          </Space>
          <InputNumber
            min={0}
            max={10000}
            precision={0}
            style={{ width: '100%', marginTop: 4 }}
            value={draft.redis_inflight}
            onChange={(v) => setField('redis_inflight', Number(v ?? 0))}
            aria-label="redis_inflight"
          />
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            跨副本 Redis 账号并发限流（设为 0 可立即关闭 Redis 账号槽位限流）。启动默认：{defaults.redis_inflight}
          </Typography.Text>
        </Col>
        <Col xs={24} md={12} lg={6}>
          <Typography.Text strong>redis_wait_ms</Typography.Text>
          <InputNumber
            min={0}
            max={300000}
            step={500}
            precision={0}
            addonAfter="ms"
            style={{ width: '100%', marginTop: 4 }}
            value={draft.redis_wait_ms}
            onChange={(v) => setField('redis_wait_ms', Number(v ?? 0))}
            aria-label="redis_wait_ms"
          />
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            账号全部满载时的排队等待预算（0 = 不排队，直接切换或返回 429）。启动默认：{defaults.redis_wait_ms} ms
          </Typography.Text>
        </Col>
        <Col xs={24} md={12} lg={6}>
          <Typography.Text strong>shared_limit_fail_open</Typography.Text>
          <div style={{ marginTop: 8, marginBottom: 6 }}>
            <Switch
              checked={draft.shared_limit_fail_open}
              onChange={(v) => setField('shared_limit_fail_open', v)}
              checkedChildren="故障放行"
              unCheckedChildren="严格闭锁"
            />
          </div>
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            Redis 异常时降级为本机限流放行（可能超出跨副本全局上限）。启动默认：{defaults.shared_limit_fail_open ? '开启' : '关闭'}
          </Typography.Text>
        </Col>
      </Row>

      <Divider style={{ margin: '18px 0 12px', fontSize: 13 }}>
        请求体与超时
      </Divider>
      <Row gutter={[14, 14]}>
        <Col xs={24} md={8}>
          <Typography.Text strong>max_body_mb</Typography.Text>
          <InputNumber
            min={1}
            max={1024}
            precision={0}
            addonAfter="MiB"
            style={{ width: '100%', marginTop: 4 }}
            value={draft.max_body_mb}
            onChange={(v) => setField('max_body_mb', Number(v ?? 16))}
            aria-label="max_body_mb"
          />
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            单次 API 请求体最大允许体积（1–1024 MiB）。启动默认：{defaults.max_body_mb} MiB
          </Typography.Text>
        </Col>
        <Col xs={24} md={8}>
          <Typography.Text strong>first_output_ms</Typography.Text>
          <InputNumber
            min={0}
            max={600000}
            step={1000}
            precision={0}
            addonAfter="ms"
            style={{ width: '100%', marginTop: 4 }}
            value={draft.first_output_ms}
            onChange={(v) => setField('first_output_ms', Number(v ?? 0))}
            aria-label="first_output_ms"
          />
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            流式响应首有效输出超时切换阈值（0 = 关闭）。启动默认：{defaults.first_output_ms} ms
          </Typography.Text>
        </Col>
        <Col xs={24} md={8}>
          <Typography.Text strong>downstream_write_ms</Typography.Text>
          <InputNumber
            min={-1}
            max={600000}
            step={1000}
            precision={0}
            addonAfter="ms"
            style={{ width: '100%', marginTop: 4 }}
            value={draft.downstream_write_ms}
            onChange={(v) => setField('downstream_write_ms', Number(v ?? 30000))}
            aria-label="downstream_write_ms"
          />
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            向下游客户端写/刷新单次滑动超时（0 = 30000 ms，-1 = 关闭；不限制总流长）。启动默认：{defaults.downstream_write_ms} ms
          </Typography.Text>
        </Col>
      </Row>
    </Card>
  )
}
