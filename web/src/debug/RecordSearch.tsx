import { createContext, useMemo, useState } from 'react'
import { Button, Input, Space, Typography } from 'antd'
import { ChevronLeft, ChevronRight, Search } from 'lucide-react'
import type { DebugLogEntry } from '../api'

function literalPattern(words: string[]) {
  return new RegExp(words.map(word => word.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')).join('|'), 'giu')
}

export function Highlight({ text, words }: { text: string; words: string[] }) {
  if (!words.length) return <>{text}</>
  const pieces: React.ReactNode[] = []
  let start = 0
  for (const match of text.matchAll(literalPattern(words))) {
    // Large raw payloads may contain hundreds of thousands of single-letter
    // hits. The search navigator covers them all without that many DOM nodes.
    if (pieces.length >= 400) break
    pieces.push(text.slice(start, match.index), <mark key={match.index}>{match[0]}</mark>)
    start = match.index + match[0].length
  }
  return <>{pieces}{text.slice(start)}</>
}

interface Section { label: string; text: string }

export const DetailSearchContext = createContext('')

function searchableSections(entry: DebugLogEntry): Section[] {
  const sections: Section[] = []
  const add = (label: string, value: unknown) => {
    if (value == null) return
    let text = typeof value === 'string' ? value : JSON.stringify(value, null, 2)
    if (!text) return
    // Decode JSON escapes so a search for the displayed Chinese text also
    // finds a request sent with \u escapes. SSE lines can be decoded separately.
    const decode = (line: string) => {
      try { return JSON.stringify(JSON.parse(line), null, 2) } catch { return line }
    }
    if (typeof value === 'string' && /^\s*[{[]/.test(text)) text = decode(text)
    else if (text.includes('data:')) text = text.split('\n').map(line => line.startsWith('data:') ? decode(line.slice(5).trim()) : line).join('\n')
    sections.push({ label, text })
  }
  const { attempts, client_body, client_headers, matched_passages, ...meta } = entry
  add('客户端请求', client_body)
  add('客户端请求头', client_headers)
  for (const att of attempts ?? []) {
    const { request_body, request_headers, response_body, response_headers, ...info } = att
    const label = `第 ${att.index} 次上游尝试 · `
    add(label + '请求', request_body)
    add(label + '请求头', request_headers)
    add(label + '响应', response_body)
    add(label + '响应头', response_headers)
    add(label + '调用信息', info)
  }
  add('捕捉命中片段', matched_passages)
  add('记录信息', meta)
  return sections
}

export function RecordSearch({ entry, assembled, query, setQuery }: { entry: DebugLogEntry; assembled: Section[]; query: string; setQuery: (text: string) => void }) {
  const [selected, setSelected] = useState(0)
  const term = query.trim()
  const sections = useMemo(() => [...searchableSections(entry), ...assembled], [entry, assembled])
  const groups = useMemo(() => {
    if (!term) return []
    return sections.map(section => ({ ...section, offsets: Array.from(section.text.matchAll(literalPattern([term])), m => m.index) })).filter(group => group.offsets.length)
  }, [sections, term])
  const count = groups.reduce((n, group) => n + group.offsets.length, 0)
  let local = Math.min(selected, Math.max(count - 1, 0))
  const current = groups.find(group => {
    if (local < group.offsets.length) return true
    local -= group.offsets.length
    return false
  })
  const offset = current?.offsets[local] ?? 0
  const move = (step: number) => { if (count) setSelected((selected + step + count) % count) }

  return <section className="dbg-record-search" aria-label="记录内搜索">
    <Space wrap>
      <Input allowClear prefix={<Search size={15}/>} aria-label="在本条记录中搜索" placeholder="在本条记录中搜索" value={query} onChange={e => { setQuery(e.target.value); setSelected(0) }} onPressEnter={e => move(e.shiftKey ? -1 : 1)} />
      {term && <><Typography.Text type="secondary" aria-live="polite">{count ? `${selected + 1} / ${count} 处` : '没有匹配内容'}</Typography.Text><Button aria-label="上一处" disabled={count < 2} onClick={() => move(-1)} icon={<ChevronLeft size={15}/>} /><Button aria-label="下一处" disabled={count < 2} onClick={() => move(1)} icon={<ChevronRight size={15}/>} /></>}
    </Space>
    {current && <div className="dbg-search-hit"><Typography.Text type="secondary">{current.label}</Typography.Text><pre>{current.text.slice(Math.max(0, offset - 140, current.text.lastIndexOf('\n', offset - 1) + 1), offset)}<mark>{current.text.slice(offset, offset + term.length)}</mark>{current.text.slice(offset + term.length, offset + term.length + 180).split('\n')[0]}</pre></div>}
  </section>
}
