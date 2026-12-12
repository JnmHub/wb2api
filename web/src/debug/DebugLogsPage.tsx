import { useContext, useMemo, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Alert, Badge, Button, Card, Drawer, Empty, Input, Modal, Popconfirm, Select, Space, Spin, Switch, Tag, Tooltip, Typography } from 'antd'
import { Bug, Check, ChevronDown, ChevronRight, Copy, Pause, Play, RefreshCw, Trash2, Wrench } from 'lucide-react'
import { del, get, put, type DebugAttempt, type DebugLogEntry, type DebugLogList, type DebugLogSummary } from '../api'
import { DetailSearchContext, Highlight, RecordSearch } from './RecordSearch'
import { getRealmColor, getRealmLabel } from '../format'
import './debug.css'

const COLLAPSE_CHARS = 480
const COLLAPSE_LINES = 8

function fmtBytes(n?: number): string {
  if (!n || n <= 0) return '0 B'
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`
  return `${(n / (1024 * 1024)).toFixed(2)} MB`
}

function statusTagColor(status?: number, hasErr?: boolean): string {
  if (hasErr || !status) return 'error'
  if (status >= 200 && status < 300) return 'success'
  if (status >= 400 && status < 500) return 'warning'
  return 'error'
}

function tryParseJSON(raw?: string): unknown {
  if (!raw) return null
  const s = raw.trim()
  if (!s.startsWith('{') && !s.startsWith('[')) return null
  try {
    return JSON.parse(s)
  } catch {
    return null
  }
}

function prettyJSON(raw?: string): string {
  if (!raw) return ''
  const parsed = tryParseJSON(raw)
  if (parsed === null) return raw
  try {
    return JSON.stringify(parsed, null, 2)
  } catch {
    return raw
  }
}

function extractTextContent(content: unknown): { text: string; partsCount: number; hasImages: boolean } {
  if (typeof content === 'string') {
    return { text: content, partsCount: 1, hasImages: false }
  }
  if (!Array.isArray(content)) {
    if (content == null) return { text: '', partsCount: 0, hasImages: false }
    return { text: JSON.stringify(content, null, 2), partsCount: 1, hasImages: false }
  }
  const pieces: string[] = []
  let hasImages = false
  for (const part of content) {
    if (typeof part === 'string') {
      pieces.push(part)
      continue
    }
    if (!part || typeof part !== 'object') continue
    const p = part as Record<string, unknown>
    const t = String(p.type ?? '')
    if (typeof p.text === 'string') {
      pieces.push(p.text)
    } else if (typeof p.thinking === 'string') {
      pieces.push(`[thinking]\n${p.thinking}`)
    } else if (t === 'image_url' || t === 'image' || t === 'input_image') {
      hasImages = true
      pieces.push('[图片内容已省略]')
    } else if (t === 'tool_use') {
      pieces.push(`[tool_use: ${String(p.name ?? '')}]\n${JSON.stringify(p.input ?? {}, null, 2)}`)
    } else if (t === 'tool_result') {
      const rc = extractTextContent(p.content).text
      pieces.push(`[tool_result: ${String(p.tool_use_id ?? '')}]\n${rc}`)
    } else {
      pieces.push(JSON.stringify(p, null, 2))
    }
  }
  return { text: pieces.join('\n\n'), partsCount: content.length, hasImages }
}

interface ParsedMessage {
  role: string
  content: string
  reasoning?: string
  toolCalls?: { id?: string; name: string; args: string }[]
  toolCallId?: string
  name?: string
  hasImages?: boolean
  hasSystemReminder?: boolean
}

interface ParsedTool {
  name: string
  description: string
  parameters?: unknown
}

interface ParsedPayload {
  messages: ParsedMessage[]
  tools: ParsedTool[]
  params: Record<string, unknown>
}

function detectInjectedHint(text: string): boolean {
  const lower = text.toLowerCase()
  return (
    lower.includes('<system-reminder>') ||
    lower.includes('<system_reminder>') ||
    lower.includes('agents.md') ||
    lower.includes('claude.md') ||
    lower.includes('<instructions>')
  )
}

function parseRequestPayload(raw?: string): ParsedPayload | null {
  const parsed = tryParseJSON(raw)
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return null
  const obj = parsed as Record<string, unknown>
  const messages: ParsedMessage[] = []

  // Anthropic top-level `system` or Responses `instructions`
  if (obj.system !== undefined && obj.system !== null) {
    const { text, hasImages } = extractTextContent(obj.system)
    if (text) {
      messages.push({ role: 'system', name: 'top-level system', content: text, hasImages })
    }
  }
  if (typeof obj.instructions === 'string' && obj.instructions.trim()) {
    messages.push({ role: 'system', name: 'instructions', content: obj.instructions })
  }

  // OpenAI / Anthropic `messages`
  if (Array.isArray(obj.messages)) {
    for (const item of obj.messages) {
      if (!item || typeof item !== 'object') continue
      const m = item as Record<string, unknown>
      const role = String(m.role ?? 'unknown')
      const { text, hasImages } = extractTextContent(m.content)
      const reasoning =
        typeof m.reasoning_content === 'string'
          ? m.reasoning_content
          : typeof m.reasoning === 'string'
            ? m.reasoning
            : undefined
      const toolCalls: { id?: string; name: string; args: string }[] = []
      if (Array.isArray(m.tool_calls)) {
        for (const tc of m.tool_calls) {
          if (!tc || typeof tc !== 'object') continue
          const tco = tc as Record<string, unknown>
          const fn = (tco.function ?? {}) as Record<string, unknown>
          const name = String(fn.name ?? tco.name ?? 'tool')
          const rawArgs = fn.arguments ?? tco.arguments ?? ''
          const args = typeof rawArgs === 'string' ? prettyJSON(rawArgs) : JSON.stringify(rawArgs, null, 2)
          toolCalls.push({ id: tco.id ? String(tco.id) : undefined, name, args })
        }
      }
      messages.push({
        role,
        content: text,
        reasoning,
        toolCalls: toolCalls.length ? toolCalls : undefined,
        toolCallId: m.tool_call_id ? String(m.tool_call_id) : undefined,
        name: m.name ? String(m.name) : undefined,
        hasImages,
        hasSystemReminder: role === 'user' && detectInjectedHint(text),
      })
    }
  }

  // OpenAI Responses `input`
  if (obj.input !== undefined) {
    if (typeof obj.input === 'string') {
      messages.push({ role: 'user', content: obj.input, hasSystemReminder: detectInjectedHint(obj.input) })
    } else if (Array.isArray(obj.input)) {
      for (const item of obj.input) {
        if (!item || typeof item !== 'object') continue
        const it = item as Record<string, unknown>
        if (it.type === 'function_call') {
          messages.push({
            role: 'assistant',
            content: '',
            toolCalls: [
              {
                id: it.call_id ? String(it.call_id) : undefined,
                name: String(it.name ?? 'tool'),
                args: typeof it.arguments === 'string' ? prettyJSON(it.arguments) : JSON.stringify(it.arguments ?? {}, null, 2),
              },
            ],
          })
          continue
        }
        if (it.type === 'function_call_output') {
          messages.push({
            role: 'tool',
            toolCallId: it.call_id ? String(it.call_id) : undefined,
            content: typeof it.output === 'string' ? it.output : JSON.stringify(it.output ?? '', null, 2),
          })
          continue
        }
        const role = String(it.role ?? it.type ?? 'user')
        const { text, hasImages } = extractTextContent(it.content)
        messages.push({
          role,
          content: text,
          hasImages,
          hasSystemReminder: role === 'user' && detectInjectedHint(text),
        })
      }
    }
  }

  // Tools
  const tools: ParsedTool[] = []
  if (Array.isArray(obj.tools)) {
    for (const t of obj.tools) {
      if (!t || typeof t !== 'object') continue
      const to = t as Record<string, unknown>
      const fn = (to.function && typeof to.function === 'object' ? to.function : to) as Record<string, unknown>
      tools.push({
        name: String(fn.name ?? to.name ?? to.type ?? 'unnamed'),
        description: typeof fn.description === 'string' ? fn.description : '',
        parameters: fn.parameters ?? fn.input_schema,
      })
    }
  }

  // Top-level scalar/misc params (excluding huge messages/input/tools/system/instructions)
  const params: Record<string, unknown> = {}
  for (const [k, v] of Object.entries(obj)) {
    if (k === 'messages' || k === 'input' || k === 'tools' || k === 'system' || k === 'instructions') continue
    params[k] = v
  }
  return { messages, tools, params }
}

interface ParsedUpstreamResponse {
  kind: 'sse' | 'json' | 'text'
  content: string
  reasoning: string
  toolCalls: { id?: string; name: string; args: string }[]
  finishReason?: string
  usage?: Record<string, unknown>
  framesCount?: number
  errorText?: string
}

function parseUpstreamResponse(raw?: string): ParsedUpstreamResponse {
  if (!raw || !raw.trim()) {
    return { kind: 'text', content: '', reasoning: '', toolCalls: [] }
  }
  // Plain JSON response
  const asObj = tryParseJSON(raw)
  if (asObj && typeof asObj === 'object' && !Array.isArray(asObj)) {
    const o = asObj as Record<string, unknown>
    if (o.error) {
      return {
        kind: 'json',
        content: '',
        reasoning: '',
        toolCalls: [],
        errorText: JSON.stringify(o.error, null, 2),
      }
    }
    const choices = Array.isArray(o.choices) ? o.choices : []
    const first = (choices[0] ?? {}) as Record<string, unknown>
    const msg = (first.message ?? {}) as Record<string, unknown>
    const { text } = extractTextContent(msg.content)
    const reasoning =
      typeof msg.reasoning_content === 'string'
        ? msg.reasoning_content
        : typeof msg.reasoning === 'string'
          ? msg.reasoning
          : ''
    const toolCalls: { id?: string; name: string; args: string }[] = []
    if (Array.isArray(msg.tool_calls)) {
      for (const tc of msg.tool_calls) {
        if (!tc || typeof tc !== 'object') continue
        const tco = tc as Record<string, unknown>
        const fn = (tco.function ?? {}) as Record<string, unknown>
        const rawArgs = fn.arguments ?? ''
        toolCalls.push({
          id: tco.id ? String(tco.id) : undefined,
          name: String(fn.name ?? 'tool'),
          args: typeof rawArgs === 'string' ? prettyJSON(rawArgs) : JSON.stringify(rawArgs, null, 2),
        })
      }
    }
    return {
      kind: 'json',
      content: text,
      reasoning,
      toolCalls,
      finishReason: first.finish_reason ? String(first.finish_reason) : undefined,
      usage: o.usage && typeof o.usage === 'object' ? (o.usage as Record<string, unknown>) : undefined,
    }
  }

  // SSE stream assembly
  if (raw.includes('data:')) {
    const lines = raw.split(/\r?\n/)
    let content = ''
    let reasoning = ''
    let finishReason: string | undefined
    let usage: Record<string, unknown> | undefined
    let framesCount = 0
    let errorText: string | undefined
    const tcMap = new Map<number, { id?: string; name: string; args: string }>()

    for (const line of lines) {
      const trimmed = line.trim()
      if (!trimmed.startsWith('data:')) continue
      const payload = trimmed.slice(5).trim()
      if (!payload || payload === '[DONE]') continue
      const frame = tryParseJSON(payload)
      if (!frame || typeof frame !== 'object' || Array.isArray(frame)) continue
      framesCount++
      const f = frame as Record<string, unknown>
      if (f.error) {
        errorText = JSON.stringify(f.error, null, 2)
      }
      if (f.usage && typeof f.usage === 'object') {
        usage = f.usage as Record<string, unknown>
      }
      const choices = Array.isArray(f.choices) ? f.choices : []
      const first = (choices[0] ?? {}) as Record<string, unknown>
      if (first.finish_reason) finishReason = String(first.finish_reason)
      const delta = (first.delta ?? {}) as Record<string, unknown>
      if (typeof delta.content === 'string') {
        content += delta.content
      } else if (Array.isArray(delta.content)) {
        for (const p of delta.content) {
          if (!p || typeof p !== 'object') continue
          const po = p as Record<string, unknown>
          if (po.type === 'thinking' && Array.isArray(po.thinking)) {
            for (const tp of po.thinking) {
              if (tp && typeof tp === 'object' && typeof (tp as Record<string, unknown>).text === 'string') {
                reasoning += String((tp as Record<string, unknown>).text)
              }
            }
          } else if (typeof po.text === 'string') {
            content += po.text
          }
        }
      }
      if (typeof delta.reasoning_content === 'string') reasoning += delta.reasoning_content
      if (typeof delta.reasoning === 'string') reasoning += delta.reasoning
      if (Array.isArray(delta.tool_calls)) {
        for (let i = 0; i < delta.tool_calls.length; i++) {
          const tc = delta.tool_calls[i] as Record<string, unknown>
          const idx = typeof tc.index === 'number' ? tc.index : i
          const cur = tcMap.get(idx) ?? { name: '', args: '' }
          if (tc.id) cur.id = String(tc.id)
          const fn = (tc.function ?? {}) as Record<string, unknown>
          if (typeof fn.name === 'string') cur.name += fn.name
          if (typeof fn.arguments === 'string') cur.args += fn.arguments
          tcMap.set(idx, cur)
        }
      }
    }
    const toolCalls = Array.from(tcMap.entries())
      .sort((a, b) => a[0] - b[0])
      .map(([, tc]) => ({ ...tc, args: prettyJSON(tc.args) }))
    return { kind: 'sse', content, reasoning, toolCalls, finishReason, usage, framesCount, errorText }
  }

  return { kind: 'text', content: raw, reasoning: '', toolCalls: [] }
}

function CopyMini({ text, label = '复制' }: { text: string; label?: string }) {
  const [ok, setOk] = useState(false)
  const copy = async (e: React.MouseEvent) => {
    e.stopPropagation()
    try {
      await navigator.clipboard.writeText(text)
      setOk(true)
      window.setTimeout(() => setOk(false), 1400)
    } catch {
      /* ignore */
    }
  }
  return (
    <Tooltip title={ok ? '已复制' : label}>
      <Button size="small" type="text" icon={ok ? <Check size={13} /> : <Copy size={13} />} onClick={copy} />
    </Tooltip>
  )
}

function CollapsibleText({ text, defaultOpen = false }: { text: string; defaultOpen?: boolean }) {
  const term = useContext(DetailSearchContext)
  const hit = !!term && text.toLowerCase().includes(term.toLowerCase())
  const lineCount = useMemo(() => (text ? text.split('\n').length : 0), [text])
  const needsCollapse = !defaultOpen && (text.length > COLLAPSE_CHARS || lineCount > COLLAPSE_LINES)
  const [expanded, setExpanded] = useState(!needsCollapse)

  if (!text) {
    return <Typography.Text type="secondary" style={{ fontSize: 12 }}>（空内容）</Typography.Text>
  }

  return (
    <div className={`dbg-pre-wrap ${needsCollapse && !expanded && !hit ? 'is-collapsed' : ''}`}>
      <pre className="dbg-pre">{hit ? <Highlight text={text} words={[term]} /> : text}</pre>
      {needsCollapse && !hit && (
        <div className="dbg-fade-bar">
          <Button
            size="small"
            type="link"
            icon={expanded ? <ChevronDown size={14} /> : <ChevronRight size={14} />}
            onClick={() => setExpanded((v) => !v)}
          >
            {expanded ? '收起内容' : `展开全部（共 ${lineCount} 行 · ${fmtBytes(text.length)}）`}
          </Button>
        </div>
      )}
    </div>
  )
}

function CollapsibleBox({
  title,
  variant = 'raw',
  badge,
  extra,
  defaultOpen = false,
  children,
}: {
  title: React.ReactNode
  variant?: 'system' | 'user' | 'assistant' | 'tool' | 'tools' | 'error' | 'raw'
  badge?: React.ReactNode
  extra?: React.ReactNode
  defaultOpen?: boolean
  children: React.ReactNode
}) {
  const [open, setOpen] = useState(defaultOpen)
  return (
    <div className={`dbg-block dbg-block--${variant}`}>
      <div className="dbg-block-head" style={{ cursor: 'pointer' }} onClick={() => setOpen((v) => !v)}>
        <Space size={6} wrap>
          {open ? <ChevronDown size={14} /> : <ChevronRight size={14} />}
          <span style={{ fontWeight: 600 }}>{title}</span>
          {badge}
        </Space>
        <div onClick={(e) => e.stopPropagation()}>{extra}</div>
      </div>
      {open && <div className="dbg-block-body">{children}</div>}
    </div>
  )
}

function HeadersBlock({ title, headers }: { title: string; headers?: Record<string, string> }) {
  const entries = Object.entries(headers ?? {}).sort((a, b) => a[0].localeCompare(b[0]))
  if (entries.length === 0) return null
  return (
    <CollapsibleBox title={title} variant="raw" badge={<Tag style={{ margin: 0 }}>{entries.length} 项</Tag>} defaultOpen={false}>
      <div className="dbg-kv-grid mono">
        {entries.map(([k, v]) => (
          <div key={k} style={{ display: 'contents' }}>
            <span className="dbg-kv-key">{k}</span>
            <span className="dbg-kv-val">{v}</span>
          </div>
        ))}
      </div>
    </CollapsibleBox>
  )
}

function roleMeta(role: string): { label: string; variant: 'system' | 'user' | 'assistant' | 'tool' | 'raw'; color: string } {
  const r = role.toLowerCase()
  if (r === 'system' || r === 'developer') return { label: role.toUpperCase(), variant: 'system', color: 'purple' }
  if (r === 'user') return { label: 'USER', variant: 'user', color: 'blue' }
  if (r === 'assistant') return { label: 'ASSISTANT', variant: 'assistant', color: 'green' }
  if (r === 'tool') return { label: 'TOOL RESULT', variant: 'tool', color: 'orange' }
  return { label: role.toUpperCase(), variant: 'raw', color: 'default' }
}

function StructuredPayloadView({ raw, bytes, truncated, headers, headersTitle }: { raw?: string; bytes?: number; truncated?: boolean; headers?: Record<string, string>; headersTitle: string }) {
  const parsed = useMemo(() => parseRequestPayload(raw), [raw])
  const pretty = useMemo(() => prettyJSON(raw), [raw])

  if (!parsed) {
    return (
      <Space direction="vertical" size={10} style={{ width: '100%' }}>
        <HeadersBlock title={headersTitle} headers={headers} />
        <CollapsibleBox
          title="原始请求体"
          variant="raw"
          badge={<Tag style={{ margin: 0 }}>{fmtBytes(bytes)}</Tag>}
          extra={<CopyMini text={pretty || raw || ''} />}
          defaultOpen
        >
          <CollapsibleText text={pretty || raw || ''} />
        </CollapsibleBox>
      </Space>
    )
  }

  const toolsTotalChars = parsed.tools.reduce((acc, t) => acc + t.description.length + JSON.stringify(t.parameters ?? '').length, 0)
  const scalarParams = Object.entries(parsed.params)

  return (
    <Space direction="vertical" size={10} style={{ width: '100%' }}>
      {scalarParams.length > 0 && (
        <Space wrap size={[6, 6]}>
          {scalarParams.map(([k, v]) => {
            const valStr = typeof v === 'object' ? JSON.stringify(v) : String(v)
            const shortVal = valStr.length > 60 ? valStr.slice(0, 57) + '…' : valStr
            return (
              <Tag key={k} className="mono" style={{ margin: 0 }}>
                {k}: {shortVal}
              </Tag>
            )
          })}
          <Tag color="default" style={{ margin: 0 }}>
            原始体积 {fmtBytes(bytes)}
          </Tag>
          {truncated && <Tag color="warning">已截断（超过 512 KB）</Tag>}
        </Space>
      )}

      {/* Messages by color-coded role */}
      {parsed.messages.map((m, idx) => {
        const meta = roleMeta(m.role)
        const isToolOrLongHistory = m.role === 'tool' && parsed.messages.length > 4
        return (
          <div key={idx} className={`dbg-block dbg-block--${meta.variant}`}>
            <div className="dbg-block-head">
              <Space size={6} wrap>
                <Tag color={meta.color} style={{ margin: 0, fontWeight: 600 }}>
                  #{idx + 1} {meta.label}
                </Tag>
                {m.name && <Tag className="mono" style={{ margin: 0 }}>{m.name}</Tag>}
                {m.toolCallId && <Tag className="mono" style={{ margin: 0 }}>call: {m.toolCallId}</Tag>}
                {m.hasImages && <Tag color="cyan" style={{ margin: 0 }}>含图片</Tag>}
                {m.hasSystemReminder && (
                  <Tooltip title="该 User 消息中包含 <system-reminder> / AGENTS.md / CLAUDE.md 等客户端 Agent 注入上下文">
                    <Tag color="volcano" style={{ margin: 0 }}>含 Agent 上下文注入</Tag>
                  </Tooltip>
                )}
                <Typography.Text type="secondary" style={{ fontSize: 11.5 }}>
                  {m.content.length} 字符
                </Typography.Text>
              </Space>
              <CopyMini text={m.content || JSON.stringify(m.toolCalls ?? '', null, 2)} />
            </div>
            <div className="dbg-block-body">
              {m.reasoning && (
                <div style={{ marginBottom: 8 }}>
                  <CollapsibleBox title="思考过程（Reasoning）" variant="system" badge={<Tag style={{ margin: 0 }}>{m.reasoning.length} 字符</Tag>} defaultOpen={false}>
                    <CollapsibleText text={m.reasoning} />
                  </CollapsibleBox>
                </div>
              )}
              {m.content && <CollapsibleText text={m.content} defaultOpen={!isToolOrLongHistory && m.content.length <= COLLAPSE_CHARS} />}
              {m.toolCalls && m.toolCalls.length > 0 && (
                <Space direction="vertical" size={6} style={{ width: '100%', marginTop: m.content ? 8 : 0 }}>
                  {m.toolCalls.map((tc, tIdx) => (
                    <CollapsibleBox
                      key={tIdx}
                      title={
                        <Space size={6}>
                          <Wrench size={13} />
                          <span className="mono">{tc.name}</span>
                        </Space>
                      }
                      variant="tool"
                      badge={tc.id ? <Tag className="mono" style={{ margin: 0 }}>{tc.id}</Tag> : undefined}
                      extra={<CopyMini text={tc.args} />}
                      defaultOpen={tc.args.length <= 320}
                    >
                      <CollapsibleText text={tc.args} />
                    </CollapsibleBox>
                  ))}
                </Space>
              )}
            </div>
          </div>
        )
      })}

      {/* Tools definitions block */}
      {parsed.tools.length > 0 && (
        <CollapsibleBox
          title={
            <Space size={6}>
              <Wrench size={14} />
              <span>工具定义（tools）</span>
            </Space>
          }
          variant="tools"
          badge={
            <Space size={4}>
              <Tag color="cyan" style={{ margin: 0 }}>{parsed.tools.length} 个工具</Tag>
              <Tag style={{ margin: 0 }}>约 {fmtBytes(toolsTotalChars)}</Tag>
            </Space>
          }
          extra={<CopyMini text={JSON.stringify(parsed.tools, null, 2)} label="复制全部工具 JSON" />}
          defaultOpen={false}
        >
          <Space direction="vertical" size={8} style={{ width: '100%' }}>
            {parsed.tools.map((t, i) => (
              <div key={i} className="dbg-tool-item">
                <Space style={{ width: '100%', justifyContent: 'space-between', marginBottom: 4 }} wrap>
                  <Space size={6}>
                    <Tag color="cyan" className="mono" style={{ margin: 0 }}>
                      {t.name}
                    </Tag>
                    <Typography.Text type="secondary" style={{ fontSize: 11.5 }}>
                      说明 {t.description.length} 字符
                    </Typography.Text>
                  </Space>
                  <CopyMini text={JSON.stringify(t, null, 2)} />
                </Space>
                {t.description && <CollapsibleText text={t.description} />}
                {t.parameters !== undefined && (
                  <div style={{ marginTop: 6 }}>
                    <CollapsibleBox title="参数 Schema (parameters)" variant="raw" defaultOpen={false}>
                      <CollapsibleText text={JSON.stringify(t.parameters, null, 2)} />
                    </CollapsibleBox>
                  </div>
                )}
              </div>
            ))}
          </Space>
        </CollapsibleBox>
      )}

      <HeadersBlock title={headersTitle} headers={headers} />

      <CollapsibleBox
        title="完整原始 JSON"
        variant="raw"
        badge={<Tag style={{ margin: 0 }}>{fmtBytes(bytes)}</Tag>}
        extra={<CopyMini text={pretty} label="复制完整 JSON" />}
        defaultOpen={false}
      >
        <CollapsibleText text={pretty} defaultOpen />
      </CollapsibleBox>
    </Space>
  )
}

function UpstreamResponseView({ att }: { att: DebugAttempt }) {
  const parsed = useMemo(() => parseUpstreamResponse(att.response_body), [att.response_body])
  const isOk = !att.transport_error && (att.status ?? 0) >= 200 && (att.status ?? 0) < 300

  return (
    <div className={`dbg-stage ${isOk ? 'dbg-stage--response-ok' : 'dbg-stage--response-err'}`}>
      <div className="dbg-stage-head">
        <span className="dbg-stage-title">
          <Badge status={isOk ? 'success' : 'error'} />
          <span>上游响应结果</span>
          {att.status ? <Tag color={statusTagColor(att.status, !!att.transport_error)} style={{ margin: 0 }}>HTTP {att.status}</Tag> : null}
          {parsed.kind === 'sse' && <Tag color="geekblue" style={{ margin: 0 }}>SSE · {parsed.framesCount ?? 0} 帧</Tag>}
          {parsed.finishReason && <Tag style={{ margin: 0 }}>finish: {parsed.finishReason}</Tag>}
          <Tag style={{ margin: 0 }}>{att.duration_ms} ms</Tag>
          <Tag style={{ margin: 0 }}>{fmtBytes(att.response_bytes)}</Tag>
          {att.response_truncated && <Tag color="warning">已截断（超过 512 KB）</Tag>}
        </span>
        {att.response_body && <CopyMini text={att.response_body} label="复制上游原始响应" />}
      </div>
      <div className="dbg-stage-content">
        {att.transport_error && (
          <div className="dbg-block dbg-block--error">
            <div className="dbg-block-head">
              <Tag color="error" style={{ margin: 0 }}>传输层错误</Tag>
              <CopyMini text={att.transport_error} />
            </div>
            <div className="dbg-block-body">
              <pre className="dbg-pre">{att.transport_error}</pre>
            </div>
          </div>
        )}

        {(!isOk || parsed.errorText) && att.response_body && (
          <div className="dbg-block dbg-block--error">
            <div className="dbg-block-head">
              <Tag color="error" style={{ margin: 0 }}>上游错误返回体</Tag>
              <CopyMini text={prettyJSON(att.response_body)} />
            </div>
            <div className="dbg-block-body">
              <CollapsibleText text={parsed.errorText || prettyJSON(att.response_body)} />
            </div>
          </div>
        )}

        {parsed.usage && (
          <Space wrap size={[6, 6]}>
            {Object.entries(parsed.usage).map(([k, v]) => (
              <Tag key={k} color="green" className="mono" style={{ margin: 0 }}>
                {k}: {typeof v === 'object' ? JSON.stringify(v) : String(v)}
              </Tag>
            ))}
          </Space>
        )}

        {parsed.reasoning && (
          <CollapsibleBox
            title="模型思考过程（Reasoning / Thinking）"
            variant="system"
            badge={<Tag color="purple" style={{ margin: 0 }}>{parsed.reasoning.length} 字符</Tag>}
            extra={<CopyMini text={parsed.reasoning} />}
            defaultOpen={parsed.reasoning.length <= COLLAPSE_CHARS}
          >
            <CollapsibleText text={parsed.reasoning} />
          </CollapsibleBox>
        )}

        {isOk && parsed.content && (
          <div className="dbg-block dbg-block--assistant">
            <div className="dbg-block-head">
              <Space size={6}>
                <Tag color="green" style={{ margin: 0, fontWeight: 600 }}>ASSISTANT 回复正文</Tag>
                <Typography.Text type="secondary" style={{ fontSize: 11.5 }}>
                  {parsed.content.length} 字符
                </Typography.Text>
              </Space>
              <CopyMini text={parsed.content} />
            </div>
            <div className="dbg-block-body">
              <CollapsibleText text={parsed.content} />
            </div>
          </div>
        )}

        {parsed.toolCalls.length > 0 && (
          <Space direction="vertical" size={8} style={{ width: '100%' }}>
            {parsed.toolCalls.map((tc, i) => (
              <CollapsibleBox
                key={i}
                title={
                  <Space size={6}>
                    <Wrench size={13} />
                    <span className="mono">模型调用工具: {tc.name}</span>
                  </Space>
                }
                variant="tool"
                badge={tc.id ? <Tag className="mono" style={{ margin: 0 }}>{tc.id}</Tag> : undefined}
                extra={<CopyMini text={tc.args} />}
                defaultOpen={tc.args.length <= 400}
              >
                <CollapsibleText text={tc.args} />
              </CollapsibleBox>
            ))}
          </Space>
        )}

        <HeadersBlock title="上游响应头（已脱敏）" headers={att.response_headers} />

        {att.response_body && (
          <CollapsibleBox
            title={parsed.kind === 'sse' ? '上游原始 SSE 流全文' : '上游原始响应全文'}
            variant="raw"
            badge={<Tag style={{ margin: 0 }}>{fmtBytes(att.response_bytes)}</Tag>}
            extra={<CopyMini text={att.response_body} label="复制原始响应" />}
            defaultOpen={false}
          >
            <CollapsibleText text={parsed.kind === 'json' ? prettyJSON(att.response_body) : att.response_body} defaultOpen />
          </CollapsibleBox>
        )}
      </div>
    </div>
  )
}

function EntryDetail({ id }: { id: number }) {
  const q = useQuery({
    queryKey: ['debug-log-detail', id],
    queryFn: () => get<DebugLogEntry>(`/api/v2/debug-logs/${id}`),
    staleTime: 60_000,
  })
  const [attemptIdx, setAttemptIdx] = useState(0)
  const [term, setTerm] = useState('')
  const assembled = useMemo(() => (q.data?.attempts ?? []).flatMap(att => {
    const res = parseUpstreamResponse(att.response_body)
    if (res.kind !== 'sse') return []
    const prefix = `第 ${att.index} 次上游尝试 · `
    return [{ label: prefix + '拼接后的回复', text: res.content }, { label: prefix + '拼接后的推理', text: res.reasoning }, ...res.toolCalls.map(call => ({ label: prefix + call.name, text: call.args }))]
  }), [q.data])

  if (q.isPending) {
    return (
      <div className="dbg-req-body" style={{ alignItems: 'center', padding: 24 }}>
        <Spin size="small" />
      </div>
    )
  }
  if (q.isError || !q.data) {
    return (
      <div className="dbg-req-body">
        <Alert type="error" showIcon message="加载调试详情失败" description={String(q.error ?? '记录可能已被循环缓冲覆盖')} />
      </div>
    )
  }

  const e = q.data
  const attempts = e.attempts ?? []
  const safeIdx = Math.min(attemptIdx, Math.max(0, attempts.length - 1))
  const curAttempt = attempts[safeIdx]

  return (
    <div className="dbg-req-body">
      <RecordSearch entry={e} assembled={assembled} query={term} setQuery={setTerm} />
      <DetailSearchContext.Provider value={term.trim()}>
      {!!e.matched_passages?.length && <section className="dbg-capture-hits"><Typography.Text strong>请求关键词命中片段</Typography.Text>{e.matched_passages.map((text, index) => <pre key={index}><Highlight text={text} words={e.capture_keywords ?? []} /></pre>)}</section>}
      {/* Prompt resolution diagnostic banner */}
      {!!e.removed_empty_user_count && (
        <Typography.Text type="secondary">
          已移除 {e.removed_empty_user_count} 条历史空 user 消息。原始 messages 索引（从 0 起）：{e.removed_empty_user_indices?.join(', ')}
        </Typography.Text>
      )}
      {e.prompt && (
        <div className="dbg-prompt-banner">
          <Typography.Text strong>提示词处理诊断：</Typography.Text>
          <Tag color={e.prompt.mode === 'custom' ? 'purple' : e.prompt.mode === 'append' ? 'blue' : 'default'} style={{ margin: 0 }}>
            模式: {e.prompt.mode === 'custom' ? '替换 (custom)' : e.prompt.mode === 'append' ? '追加 (append)' : '透传 (passthrough)'}
          </Tag>
          <Tag color={e.prompt.from_rule ? 'success' : 'default'} style={{ margin: 0 }}>
            {e.prompt.from_rule ? '已命中自定义提示词规则' : '未命中自定义规则（走默认兜底）'}
          </Tag>
          <Tag color={e.prompt.sanitize && e.prompt.sanitize !== 'off' ? 'warning' : 'default'} style={{ margin: 0 }}>
            净化: {e.prompt.sanitize || 'off'}
          </Tag>
          {e.prompt.text_length ? (
            <Tag style={{ margin: 0 }}>注入正文长度: {e.prompt.text_length} 字符</Tag>
          ) : null}
          {e.request_id && (
            <Typography.Text type="secondary" className="mono" style={{ marginLeft: 'auto', fontSize: 11.5 }}>
              req: {e.request_id}
            </Typography.Text>
          )}
        </div>
      )}

      {e.error && (
        <Alert type="error" showIcon message={`网关返回错误（HTTP ${e.status || 500}）`} description={e.error} />
      )}

      {attempts.length > 1 && <Space wrap>
        <Typography.Text type="secondary">上游尝试</Typography.Text>
        <Select value={safeIdx} onChange={setAttemptIdx} options={attempts.map((a, idx) => ({ value: idx, label: `#${a.index} ${a.account_nick || a.account_uid?.slice(0, 8) || 'account'} (${a.transport_error ? 'ERR' : a.status || '?'})` }))} />
      </Space>}
      <div className="dbg-stage-grid">
      <div className="dbg-stage dbg-stage--client">
        <div className="dbg-stage-head">
          <span className="dbg-stage-title">
            <Badge color="blue" />
            <span>① 客户端原始请求（Agent / 下游发给网关）</span>
            <Tag className="mono" style={{ margin: 0 }}>
              {e.method} {e.path}
            </Tag>
          </span>
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            Key: <b>{e.key_name}</b>
          </Typography.Text>
        </div>
        <div className="dbg-stage-content">
          <StructuredPayloadView
            raw={e.client_body}
            bytes={e.client_bytes}
            truncated={e.client_body_truncated}
            headers={e.client_headers}
            headersTitle="客户端请求头（已脱敏）"
          />
        </div>
      </div>

      {/* Stage 2 & 3: Upstream Attempts */}
      {attempts.length === 0 ? (
        <Alert type="info" showIcon message="该请求在发往上游前已由网关直接结束（无上游请求记录）。" />
      ) : (
        <>

          {curAttempt && (
            <>
              <div className="dbg-stage dbg-stage--upstream">
                <div className="dbg-stage-head">
                  <span className="dbg-stage-title">
                    <Badge color="purple" />
                    <span>② 网关发往上游的真实请求{attempts.length > 1 ? `（第 ${curAttempt.index} 次尝试）` : ''}</span>
                    {curAttempt.account_nick && <Tag style={{ margin: 0 }}>账号: {curAttempt.account_nick}</Tag>}
                    {curAttempt.product && <Tag style={{ margin: 0 }}>身份: {curAttempt.product}</Tag>}
                  </span>
                  {curAttempt.url && (
                    <Typography.Text type="secondary" className="mono" style={{ fontSize: 11.5 }}>
                      {curAttempt.url}
                    </Typography.Text>
                  )}
                </div>
                <div className="dbg-stage-content">
                  <StructuredPayloadView
                    raw={curAttempt.request_body}
                    bytes={curAttempt.request_bytes}
                    truncated={curAttempt.request_truncated}
                    headers={curAttempt.request_headers}
                    headersTitle="发往上游请求头（已脱敏）"
                  />
                </div>
              </div>

            </>
          )}
        </>
      )}
      </div>
      {curAttempt && <UpstreamResponseView att={curAttempt} />}
      </DetailSearchContext.Provider>
    </div>
  )
}

export function DebugLogsPage() {
  const qc = useQueryClient()
  const [keyID, setKeyID] = useState('')
  const [realm, setRealm] = useState('')
  const [search, setSearch] = useState('')
  const [paused, setPaused] = useState(false)
  const [active, setActive] = useState<DebugLogSummary | null>(null)
  const [draft, setDraft] = useState<string | null>(null)
  const saveKeywords = useMutation({
    mutationFn: (keywords: string) => put<{ capture_keywords: string[] }>('/api/v2/debug-logs/keywords', { keywords }),
    onSuccess: (saved) => {
      qc.setQueriesData<DebugLogList>({ queryKey: ['debug-logs'] }, old => old && ({ ...old, ...saved }))
      void qc.invalidateQueries({ queryKey: ['debug-logs'] })
      setDraft(null)
    },
  })

  const params = useMemo(() => {
    const p = new URLSearchParams()
    if (keyID) p.set('key_id', keyID)
    if (realm) p.set('realm', realm)
    if (search.trim()) p.set('q', search.trim())
    p.set('limit', '100')
    return p.toString()
  }, [keyID, realm, search])

  const q = useQuery({
    queryKey: ['debug-logs', params],
    queryFn: () => get<DebugLogList>(`/api/v2/debug-logs?${params}`),
    refetchInterval: paused ? false : 2500,
  })

  const clearMut = useMutation({
    mutationFn: () => del('/api/v2/debug-logs'),
    onSuccess: () => {
      setActive(null)
      void qc.invalidateQueries({ queryKey: ['debug-logs'] })
    },
  })

  const data = q.data
  const entries: DebugLogSummary[] = data?.entries ?? []
  const debugKeys = data?.debug_keys ?? []

  const keywords = data?.capture_keywords ?? []

  return (
    <div className="page">
      <div className="page-head">
        <div>
          <Typography.Title level={3} style={{ margin: 0, display: 'flex', alignItems: 'center', gap: 8 }}>
            <Bug size={22} />
            <span>Key 调试日志</span>
          </Typography.Title>
          <Typography.Text type="secondary">
            仅记录已开启「调试模式」的 API Key 的完整入站请求、提示词规则诊断、出站真实请求与上游响应（内存循环保留最近 {data?.max_entries ?? 100} 条）。
          </Typography.Text>
        </div>
        <Space wrap>
          <Space size={6}>
            <Switch size="small" checked={!paused} onChange={(on) => setPaused(!on)} />
            <Typography.Text type="secondary">自动刷新</Typography.Text>
          </Space>
          <Button icon={paused ? <Play size={14} /> : <Pause size={14} />} onClick={() => setPaused((p) => !p)}>
            {paused ? '恢复' : '暂停'}
          </Button>
          <Button icon={<RefreshCw size={14} />} loading={q.isFetching} onClick={() => void q.refetch()}>
            刷新
          </Button>
          <Popconfirm title="清空全部调试日志？" okText="清空" cancelText="取消" onConfirm={() => clearMut.mutate()}>
            <Button danger icon={<Trash2 size={14} />} loading={clearMut.isPending} disabled={entries.length === 0}>
              清空
            </Button>
          </Popconfirm>
        </Space>
      </div>

      {/* Active debug keys banner */}
      {debugKeys.length === 0 ? (
        <Alert
          type="info"
          showIcon
          style={{ marginBottom: 12 }}
          message="当前没有开启调试模式的 API Key"
          description="请前往「设置 → API Key」列表中，将需要排查的单个 Key 右侧的「调试」开关打开，新发出的请求就会实时记录到这里（未开启的 Key 零性能开销）。"
          action={
            <Button size="small" type="primary" onClick={() => { location.hash = '#/settings' }}>
              去设置开启
            </Button>
          }
        />
      ) : (
        <Card styles={{ body: { padding: '10px 14px' } }} style={{ marginBottom: 12 }}>
          <Space wrap size={[8, 6]}>
            <Typography.Text type="secondary">已开启调试的 Key：</Typography.Text>
            {debugKeys.map((k) => (
              <Tag
                key={k.id}
                color={keyID === k.id ? 'purple' : 'geekblue'}
                style={{ cursor: 'pointer', margin: 0 }}
                onClick={() => setKeyID((cur) => (cur === k.id ? '' : k.id))}
              >
                <Bug size={11} style={{ marginRight: 4, verticalAlign: '-1px' }} />
                {k.name}
                {k.realm ? ` (${k.realm})` : ''}
              </Tag>
            ))}
            {keyID && (
              <Button size="small" type="link" onClick={() => setKeyID('')}>
                显示全部
              </Button>
            )}
          </Space>
        </Card>
      )}

      {/* Filter toolbar */}
      <Card styles={{ body: { padding: 12 } }} style={{ marginBottom: 12 }}>
        <Space wrap><Typography.Text strong>新请求捕捉</Typography.Text>{keywords.length ? keywords.map(k => <Tag color="gold" key={k}>{k}</Tag>) : <Typography.Text type="secondary">记录调试 Key 的全部请求</Typography.Text>}
          <Button size="small" disabled={!data} onClick={() => {saveKeywords.reset(); setDraft(keywords.join('\n'))}}>配置捕捉关键词</Button>
        </Space>
      </Card>
      <Modal title="配置捕捉关键词" open={draft !== null} okText="保存规则" cancelText="取消" confirmLoading={saveKeywords.isPending} onCancel={() => setDraft(null)} onOk={() => saveKeywords.mutate(draft ?? '')}>
        <p>每行一个词，忽略大小写。客户端原始请求正文命中任一词才记录；留空恢复全部捕捉。仅影响已开启调试的 Key 的新请求。</p>
        <Input.TextArea aria-label="请求捕捉关键词" placeholder={'例如：\n阅卷老师\nconfidence'} rows={5} value={draft ?? ''} onChange={e => setDraft(e.target.value)} />
        {saveKeywords.isError && <Alert type="error" message={String(saveKeywords.error)} />}
      </Modal>
      <Card styles={{ body: { padding: 12 } }} style={{ marginBottom: 12 }}>
        <Space wrap size={10}>
          <Select
            style={{ width: 180 }}
            value={keyID}
            onChange={setKeyID}
            options={[
              { value: '', label: '全部调试 Key' },
              ...debugKeys.map((k) => ({ value: k.id, label: k.name })),
            ]}
          />
          <Select
            style={{ width: 150 }}
            value={realm}
            onChange={setRealm}
            options={[
              { value: '', label: '全部渠道' },
              { value: 'intl', label: 'WorkBuddy 国际版' },
              { value: 'cn', label: 'WorkBuddy 国内版' },
              { value: 'codearts', label: '华为 CodeArts' },
              { value: 'raccoon', label: '小浣熊' },
              { value: 'mistral', label: 'Mistral' },
              { value: 'google-ai-plan', label: 'Google AI Ultra' },
              { value: 'mistral-vibe', label: 'Mistral Vibe (ACP)' },
            ]}
          />
          <Input.Search
            allowClear
            style={{ width: 300 }}
            placeholder="搜索模型、提示词正文、报错或响应内容"
            value={search}
            onChange={(e) => setSearch(e.target.value)}
          />
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            共 {data?.total ?? 0} 条记录
          </Typography.Text>
        </Space>
      </Card>

      {q.isPending ? (
        <Card>
          <div style={{ padding: 32, textAlign: 'center' }}>
            <Spin />
          </div>
        </Card>
      ) : entries.length === 0 ? (
        <Card>
          <Empty description={keywords.length ? '暂无符合条件的记录。请使用已开启调试的 Key 发送包含捕捉关键词的请求。' : '暂无符合当前筛选条件的调试请求记录。'} />
        </Card>
      ) : (
        <div className="dbg-list">
          {entries.map((item) => {
            const isOpen = active?.id === item.id
            return (
              <div key={item.id} className={`dbg-req-card ${isOpen ? 'is-open' : ''}`}>
                <button type="button" className="dbg-req-head" aria-label={`查看调试记录 #${item.id}`} onClick={() => setActive(item)}>
                  <Space wrap size={8}>
                    {isOpen ? <ChevronDown size={15} /> : <ChevronRight size={15} />}
                    <Typography.Text className="mono" type="secondary" style={{ fontSize: 12 }}>
                      #{item.id} · {item.time}
                    </Typography.Text>
                    <Tag color={statusTagColor(item.status, !!item.error)} style={{ margin: 0, fontWeight: 600 }}>
                      {item.status || 'ERR'}
                    </Tag>
                    <Tag color="purple" style={{ margin: 0 }}>{item.key_name}</Tag>
                    {item.realm && (
                      <Tag color={getRealmColor(item.realm)} style={{ margin: 0 }}>
                        {getRealmLabel(item.realm)}
                      </Tag>
                    )}
                    <Typography.Text strong className="mono">
                      {item.client_model && item.client_model !== item.model ? `${item.client_model} → ${item.model}` : item.model || '(未指定模型)'}
                    </Typography.Text>
                    <Tag style={{ margin: 0 }}>{item.endpoint}</Tag>
                    <Tag color={item.stream ? 'cyan' : 'default'} style={{ margin: 0 }}>
                      {item.stream ? '流式' : '非流式'}
                    </Tag>
                    {item.prompt_mode && (
                      <Tag color={item.prompt_from_rule ? 'geekblue' : 'default'} style={{ margin: 0 }}>
                        提示词: {item.prompt_mode}
                        {item.prompt_from_rule ? ' (规则)' : ''}
                      </Tag>
                    )}
                  </Space>
                  <Space size={8}>
                    {item.account_nick && (
                      <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                        账号 {item.account_nick}
                      </Typography.Text>
                    )}
                    {item.attempts_count > 1 && <Tag color="warning" style={{ margin: 0 }}>{item.attempts_count} 次尝试</Tag>}
                    <Typography.Text type="secondary" className="mono" style={{ fontSize: 12 }}>
                      ↑{fmtBytes(item.client_bytes)} / ↓{fmtBytes(item.response_bytes)} · {item.elapsed_ms} ms
                    </Typography.Text>
                  </Space>
                </button>
              </div>
            )
          })}
        </div>
      )}
      <Drawer open={active !== null} size="100%" title={active ? `调试记录 #${active.id} · ${active.model || active.endpoint}` : '调试记录'} onClose={() => setActive(null)} styles={{ body: { padding: 0 } }}>
        {active && <EntryDetail key={active.id} id={active.id} />}
      </Drawer>
    </div>
  )
}
