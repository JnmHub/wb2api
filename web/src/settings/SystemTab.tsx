import { useEffect, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Alert, Button, Card, Col, Input, InputNumber, Popconfirm, Progress, Row, Space, Tag, Typography } from 'antd'
import { Download, RefreshCw, RotateCw } from 'lucide-react'
import { get, post, type SettingsView, type UpdateStatus } from '../api'
import { Toggle } from '../components/Modal'
import { AgentsSection } from './AgentsSection'
import { ProxySection } from './ProxySection'
import { useSaveSettings } from './hooks'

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
      extra={<Typography.Text type="secondary">撞到 429 后才生效，不额外消耗正常请求额度</Typography.Text>}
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

export default function SystemTab({ s }: { s: SettingsView }) {
  return (
    <Space direction="vertical" size={16} style={{ width: '100%' }}>
      <UpdatesSection />
      <ProxySection s={s} />
      <AgentsSection />
      <DailyChatSection s={s} />
      <OpsSection s={s} />
      <ProbeSection s={s} />
    </Space>
  )
}
