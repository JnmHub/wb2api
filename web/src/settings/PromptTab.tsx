import { useEffect, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Button, Card, Checkbox, Col, Input, InputNumber, Row, Select, Space, Switch, Tag, Tooltip, Typography } from 'antd'
import { Plus, Trash2 } from 'lucide-react'
import { get, type PromptPreset, type PromptRule, type SettingsView } from '../api'
import { buildRealmOptions } from '../format'
import { useSaveSettings } from './hooks'

export default function PromptTab({ s }: { s: SettingsView }) {
  const save = useSaveSettings()
  const [mode, setMode] = useState(s.prompt.mode)
  const [file, setFile] = useState(s.prompt.file)
  const [globalContent, setGlobalContent] = useState(s.prompt.content ?? '')
  const [sanitize, setSanitize] = useState(s.prompt.sanitize ?? 'identity')
  const [sanitizeByRealm, setSanitizeByRealm] = useState<Record<string, string>>(s.prompt.sanitize_by_realm ?? {})
  const [rules, setRules] = useState<PromptRule[]>(s.prompt.rules ?? [])

  // Lazy-load full built-in preset bodies only when this tab is opened, cached 5 min.
  const presetsQ = useQuery({
    queryKey: ['prompt-presets'],
    queryFn: () => get<{ presets: PromptPreset[] }>('/api/v2/settings/prompt-presets'),
    staleTime: 5 * 60_000,
    retry: false,
  })

  useEffect(() => {
    setMode(s.prompt.mode)
    setFile(s.prompt.file)
    setGlobalContent(s.prompt.content ?? '')
    setSanitize(s.prompt.sanitize ?? 'identity')
    setSanitizeByRealm(s.prompt.sanitize_by_realm ?? {})
    setRules(s.prompt.rules ?? [])
  }, [s.prompt])

  const jbPresets: PromptPreset[] = presetsQ.data?.presets ?? s.prompt.presets ?? []
  const jbBody = (id?: string) => jbPresets.find((p) => p.id === id)?.content ?? ''
  const allChannels = buildRealmOptions(s.custom_channels)

  const updateRule = (idx: number, patchRule: Partial<PromptRule>) => {
    setRules((cur) => cur.map((r, i) => (i === idx ? { ...r, ...patchRule } : r)))
  }

  const handleSave = () => {
    const cleanByRealm: Record<string, string> = {}
    for (const ch of allChannels) {
      const v = sanitizeByRealm[ch.value]
      if (v === 'off' || v === 'identity' || v === 'full') {
        cleanByRealm[ch.value] = v
      }
    }
    save.mutate({
      prompt: {
        mode,
        file,
        content: globalContent,
        sanitize,
        sanitize_by_realm: cleanByRealm,
        rules,
      },
    })
  }

  return (
    <Space direction="vertical" size={16} style={{ width: '100%' }}>
      {/* 1. 系统提示词规则置顶：每条规则内置「拒绝重试」与「替换清理项」，与 API Key + 渠道 + 模型联动 */}
      <Card
        title="系统提示词规则（支持多条、直接在线编写）"
        extra={
          <Space size={8}>
            <Button
              size="small"
              icon={<Plus size={14} />}
              onClick={() =>
                setRules((cur) => [
                  ...cur,
                  {
                    id: `rule-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 6)}`,
                    name: '',
                    realm: s.realm.current || 'intl',
                    model: '',
                    mode: 'append',
                    content: '',
                    enabled: true,
                    refusal_retry: false,
                    refusal_retry_attempts: 8,
                  },
                ])
              }
            >
              新增规则
            </Button>
            <Button type="primary" size="small" loading={save.isPending} onClick={handleSave}>
              保存
            </Button>
          </Space>
        }
      >
        <Typography.Paragraph type="secondary" style={{ marginTop: 0, marginBottom: 12 }}>
          每条规则独立按 <b>API Key → 渠道 → 模型（支持 <code>*</code> 通配）</b> 联动生效；规则内可直接开启 <b>拒绝重试</b>（仅命中该规则的请求生效，不影响其他 Key/模型零延迟直通）。
        </Typography.Paragraph>

        {rules.length === 0 ? (
          <Typography.Paragraph type="secondary" style={{ marginBottom: 0 }}>
            还没有自定义提示词规则，点击右上角「新增规则」即可直接在页面编写或选择内置预设。
          </Typography.Paragraph>
        ) : (
          <Space direction="vertical" size={12} style={{ width: '100%' }}>
            {rules.map((r, i) => (
              <Card
                key={r.id || i}
                size="small"
                title={
                  <Space wrap size={8}>
                    <Switch size="small" checked={r.enabled} onChange={(v) => updateRule(i, { enabled: v })} />
                    <Select
                      size="small"
                      style={{ width: 175 }}
                      allowClear
                      placeholder="破甲预设（下拉选择）"
                      value={r.preset || undefined}
                      onChange={(v?: string) => {
                        const preset = jbPresets.find((p) => p.id === v)
                        if (!preset) {
                          updateRule(i, { preset: undefined })
                          return
                        }
                        updateRule(i, {
                          preset: preset.id,
                          name: r.name || preset.name,
                          mode: r.mode || 'append',
                          content: '',
                        })
                      }}
                      options={jbPresets.map((p) => ({
                        value: p.id,
                        label: p.group ? `${p.group} · ${p.name}` : p.name,
                      }))}
                    />
                    <Input
                      size="small"
                      style={{ width: 140 }}
                      placeholder="规则名称（可选）"
                      value={r.name ?? ''}
                      onChange={(e) => updateRule(i, { name: e.target.value })}
                    />
                    <Select
                      size="small"
                      style={{ width: 165 }}
                      value={r.realm || '*'}
                      onChange={(v) => updateRule(i, { realm: v })}
                      options={[{ value: '*', label: '全部渠道 (*)' }, ...allChannels]}
                    />
                    <Input
                      size="small"
                      className="mono"
                      style={{ width: 170 }}
                      placeholder="模型（留空=全部，可写 gpt-*）"
                      value={r.model ?? ''}
                      onChange={(e) => updateRule(i, { model: e.target.value })}
                    />
                    <Select
                      size="small"
                      style={{ width: 96 }}
                      value={r.mode}
                      onChange={(v) => updateRule(i, { mode: v as 'append' | 'custom' })}
                      options={[
                        { value: 'append', label: '追加' },
                        { value: 'custom', label: '替换' },
                      ]}
                    />
                    <Select
                      size="small"
                      style={{ width: 175 }}
                      allowClear
                      placeholder="全部 API Key"
                      value={r.key || undefined}
                      onChange={(v?: string) => updateRule(i, { key: v || '' })}
                      options={s.keys
                        .filter((k) => !k.deleted || k.id === r.key)
                        .map((k) => ({
                          value: k.id,
                          label: (k.name || k.id) + (k.deleted ? '（已删除）' : k.enabled ? '' : '（已停用）'),
                        }))}
                    />
                  </Space>
                }
                extra={
                  <Button
                    type="text"
                    size="small"
                    danger
                    icon={<Trash2 size={14} />}
                    onClick={() => setRules((cur) => cur.filter((_, j) => j !== i))}
                    aria-label="删除提示词规则"
                  />
                }
              >
                {/* 规则策略条：拒绝重试（全部模式可用） + 替换模式细粒度清理 */}
                <Space
                  wrap
                  size={[14, 8]}
                  style={{
                    width: '100%',
                    marginBottom: 8,
                    padding: '6px 10px',
                    borderRadius: 6,
                    background: 'var(--ant-color-fill-alter, rgba(0, 0, 0, 0.02))',
                    border: '1px solid var(--ant-color-border-secondary, rgba(0, 0, 0, 0.06))',
                  }}
                >
                  <Space size={6}>
                    <Tooltip title="命中本规则（Key + 渠道 + 模型）且模型返回短拒答时，抬高温度自动重发取最佳回答；工具调用与 HTTP 错误绝不误重试。">
                      <Checkbox
                        checked={!!r.refusal_retry}
                        onChange={(e) =>
                          updateRule(i, {
                            refusal_retry: e.target.checked,
                            refusal_retry_attempts: r.refusal_retry_attempts || 8,
                          })
                        }
                      >
                        拒绝重试
                      </Checkbox>
                    </Tooltip>
                    {r.refusal_retry && (
                      <>
                        <InputNumber
                          size="small"
                          min={1}
                          max={10}
                          style={{ width: 64 }}
                          value={r.refusal_retry_attempts || 8}
                          onChange={(v) =>
                            updateRule(i, { refusal_retry_attempts: typeof v === 'number' ? v : 8 })
                          }
                          aria-label="拒绝重试最多尝试次数"
                        />
                        <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                          次
                        </Typography.Text>
                      </>
                    )}
                  </Space>

                  {r.mode === 'custom' && (
                    <>
                      <Tag color="blue" style={{ margin: 0 }}>
                        替换清理
                      </Tag>
                      <Checkbox
                        checked={r.strip_agent_user ?? true}
                        onChange={(e) => updateRule(i, { strip_agent_user: e.target.checked })}
                      >
                        清理 user 中的 Agent 注入
                      </Checkbox>
                      <Checkbox
                        checked={r.keep_project_docs ?? true}
                        disabled={!(r.strip_agent_user ?? true)}
                        onChange={(e) => updateRule(i, { keep_project_docs: e.target.checked })}
                      >
                        保留 AGENTS.md / CLAUDE.md
                      </Checkbox>
                      <Space size={6}>
                        <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                          tools 处理：
                        </Typography.Text>
                        <Select
                          size="small"
                          style={{ width: 175 }}
                          value={r.tools_mode || 'keep'}
                          onChange={(v) => updateRule(i, { tools_mode: v as 'keep' | 'compact' | 'strip' })}
                          options={[
                            { value: 'keep', label: '保留完整 tools（推荐）' },
                            { value: 'compact', label: '精简 tools 描述' },
                            { value: 'strip', label: '移除全部 tools（纯对话）' },
                          ]}
                        />
                      </Space>
                    </>
                  )}
                </Space>

                <Input.TextArea
                  rows={5}
                  value={r.content || jbBody(r.preset)}
                  onChange={(e) => updateRule(i, { content: e.target.value })}
                  placeholder="在这里直接编写系统提示词正文，或从上方下拉选择一个破甲预设…"
                />
                {r.preset && !r.content ? (
                  <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                    正文由网关内置提供，升级后自动跟随；手动编辑后会锁定为你写的内容。
                  </Typography.Text>
                ) : null}
              </Card>
            ))}
          </Space>
        )}
        {save.isError && <Typography.Text type="danger" style={{ display: 'block', marginTop: 8 }}>{String(save.error)}</Typography.Text>}
      </Card>

      {/* 2. 系统提示词净化（按渠道独立配置） */}
      <Card
        title="系统提示词净化（按渠道独立配置）"
        extra={
          <Button type="primary" size="small" loading={save.isPending} onClick={handleSave}>
            保存
          </Button>
        }
      >
        <Typography.Paragraph type="secondary" style={{ marginTop: 0 }}>
          默认仅 <b>WorkBuddy 国际版 / 国内版</b> 开启身份句净化（应对 403 内容审核），其余渠道（CodeArts / 小浣熊 / Mistral / 自定义渠道）默认关闭，可按单个渠道独立设置。
        </Typography.Paragraph>
        <Row gutter={[12, 10]}>
          <Col xs={24} md={12}>
            <Typography.Text type="secondary">WorkBuddy 默认净化策略</Typography.Text>
            <Select
              style={{ width: '100%', marginTop: 4 }}
              value={sanitize}
              onChange={(v) => setSanitize(v as typeof sanitize)}
              options={[
                { value: 'identity', label: '只中性化身份句，保留工具与流程规则（默认）' },
                { value: 'full', label: '整段替换为中性提示词（丢客户端规则）' },
                { value: 'off', label: '不改写（只做最小指纹补丁）' },
              ]}
            />
          </Col>
          {allChannels.map((ch) => {
            const isWB = ch.value === 'intl' || ch.value === 'cn'
            return (
              <Col xs={24} md={12} key={ch.value}>
                <Typography.Text type="secondary">
                  {ch.label}
                  <span className="mono dim"> ({ch.value})</span>
                </Typography.Text>
                <Select
                  style={{ width: '100%', marginTop: 4 }}
                  value={sanitizeByRealm[ch.value] ?? ''}
                  onChange={(v) => setSanitizeByRealm((cur) => ({ ...cur, [ch.value]: v }))}
                  options={[
                    { value: '', label: isWB ? `跟随默认 (${sanitize})` : '默认（关闭）' },
                    { value: 'off', label: '关闭（不改写）' },
                    { value: 'identity', label: '身份句中性化 (identity)' },
                    { value: 'full', label: '整段替换中性提示词 (full)' },
                  ]}
                />
              </Col>
            )
          })}
        </Row>
      </Card>

      {/* 3. WorkBuddy 默认兜底提示词 */}
      <Card
        title="WorkBuddy 默认提示词（无匹配规则时的兜底）"
        extra={
          <Button type="primary" size="small" loading={save.isPending} onClick={handleSave}>
            保存
          </Button>
        }
      >
        <Row gutter={[12, 12]}>
          <Col xs={24} md={12}>
            <Typography.Text type="secondary">兜底模式</Typography.Text>
            <Select
              style={{ width: '100%', marginTop: 4 }}
              value={mode}
              onChange={(v) => setMode(v as typeof mode)}
              options={[
                { value: 'passthrough', label: '透传客户端的系统提示词（默认）' },
                { value: 'append', label: '追加默认提示词' },
                { value: 'custom', label: '用默认提示词替换' },
              ]}
            />
          </Col>
          <Col xs={24} md={12}>
            <Typography.Text type="secondary">兼容文件路径（可选，正文留空时读取）</Typography.Text>
            <Input style={{ marginTop: 4 }} value={file} onChange={(e) => setFile(e.target.value)} disabled={mode === 'passthrough'} />
          </Col>
          {mode !== 'passthrough' && (
            <Col xs={24}>
              <Typography.Text type="secondary">WorkBuddy 默认提示词正文（直接编写，留空且无文件时使用内置中性提示词）</Typography.Text>
              <Input.TextArea
                rows={3}
                style={{ marginTop: 4 }}
                value={globalContent}
                onChange={(e) => setGlobalContent(e.target.value)}
                placeholder="在这里直接编写默认提示词正文…"
              />
            </Col>
          )}
        </Row>
      </Card>
    </Space>
  )
}
