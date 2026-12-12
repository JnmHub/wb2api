// Number / time formatting shared by the pages.

export function num(n: number | undefined | null): string {
  if (n == null || Number.isNaN(n)) return '—'
  return Math.round(n).toLocaleString('en-US')
}

/** 1.2K / 3.4M / 5.6B style token counts. */
export function tokens(n: number | undefined | null): string {
  if (n == null || Number.isNaN(n)) return '—'
  const a = Math.abs(n)
  if (a >= 1e9) return (n / 1e9).toFixed(a >= 1e10 ? 1 : 2) + 'B'
  if (a >= 1e6) return (n / 1e6).toFixed(a >= 1e7 ? 1 : 2) + 'M'
  if (a >= 1e4) return (n / 1e3).toFixed(1) + 'K'
  return String(Math.round(n))
}

export function pct(n: number | undefined | null, digits = 1): string {
  if (n == null || Number.isNaN(n)) return '—'
  return n.toFixed(digits) + '%'
}

export function ms(n: number | undefined | null): string {
  if (n == null || Number.isNaN(n) || n === 0) return '—'
  return n >= 1000 ? (n / 1000).toFixed(2) + ' s' : Math.round(n) + ' ms'
}

/**
 * Formats a credit amount. Older account files (and some channels) store the
 * amount as a display string such as "300 积分"; coerce it instead of throwing
 * on toFixed, which would take the whole drawer down.
 */
export function credit(n: number | string | undefined | null): string {
  const v = typeof n === 'string' ? Number.parseFloat(n.replace(/[^\d.+-]/g, '')) : n
  if (v == null || Number.isNaN(v)) return typeof n === 'string' && n ? n : '—'
  return v >= 100 ? v.toFixed(0) : v.toFixed(2)
}

/** "3h 12m" / "5d" until a unix-seconds deadline, or "expired". */
export function until(sec: number | undefined, now = Date.now() / 1000): string {
  if (!sec) return '—'
  const d = sec - now
  if (d <= 0) return '已过期'
  return span(d)
}

/** Seconds as a short human span: 45s, 12m, 3h 5m, 2d 4h. */
export function span(sec: number): string {
  const s = Math.max(0, Math.round(sec))
  if (s < 60) return s + 's'
  const m = Math.floor(s / 60)
  if (m < 60) return m + 'm'
  const h = Math.floor(m / 60)
  if (h < 24) return h + 'h' + (m % 60 ? ' ' + (m % 60) + 'm' : '')
  const d = Math.floor(h / 24)
  return d + 'd' + (h % 24 ? ' ' + (h % 24) + 'h' : '')
}

export const statusLabel: Record<string, string> = {
  ready: '可用',
  expiring: '续期中',
  cooling: '冷却中',
  restricted: '风控限制',
  need_login: '需重新登录',
  disabled: '已停用',
  no_credit: '无积分',
  model_cooling: '模型冷却',
}

export const realmLabel: Record<string, string> = {
  intl: 'WorkBuddy 国际版',
  cn: 'WorkBuddy 国内版',
  codearts: '华为 CodeArts',
  raccoon: '小浣熊',
  mistral: 'Mistral',
  'google-ai-plan': 'Google AI Ultra',
  'mistral-vibe': 'Mistral Vibe (ACP)',
}

/** The short badge an account row shows in its avatar slot. */
export const realmBadge: Record<string, string> = { intl: 'GL', cn: 'CN', codearts: 'HW', raccoon: 'RC', mistral: 'MS', 'google-ai-plan': 'GA', 'mistral-vibe': 'MV' }

/** Ant Design tag colour per channel, so one channel reads the same everywhere. */
export const realmColor: Record<string, string> = {
  intl: 'geekblue',
  cn: 'volcano',
  codearts: 'gold',
  raccoon: 'purple',
  mistral: 'orange',
  'google-ai-plan': 'blue',
  'mistral-vibe': 'orange',
}

/** Every built-in channel the panel can bind a key or an exit to, in menu order. */
export const realmOptions = [
  { value: 'intl', label: 'WorkBuddy 国际版 (Global)' },
  { value: 'cn', label: 'WorkBuddy 国内版 (China)' },
  { value: 'codearts', label: '华为 CodeArts' },
  { value: 'raccoon', label: '小浣熊' },
  { value: 'mistral', label: 'Mistral' },
  { value: 'google-ai-plan', label: 'Google AI Ultra' },
  { value: 'mistral-vibe', label: 'Mistral Vibe (ACP)' },
]

export const BUILTIN_REALMS = new Set(['intl', 'cn', 'codearts', 'raccoon', 'mistral', 'google-ai-plan', 'mistral-vibe'])

export function isBuiltInRealm(r: string): boolean {
  return BUILTIN_REALMS.has(r)
}

export function buildRealmOptions(customChannels?: { id: string; name?: string }[]): { value: string; label: string }[] {
  const custom = (customChannels ?? []).map((c) => ({
    value: c.id,
    label: c.name ? `${c.name} (${c.id})` : c.id,
  }))
  return [...realmOptions, ...custom]
}

export function getRealmLabel(r: string, customChannels?: { id: string; name?: string }[]): string {
  if (realmLabel[r]) return realmLabel[r]
  const found = (customChannels ?? []).find((c) => c.id === r)
  return found?.name || r
}

export function getRealmBadge(r: string): string {
  if (realmBadge[r]) return realmBadge[r]
  return r.slice(0, 2).toUpperCase() || 'CC'
}

export function getRealmColor(r: string): string {
  return realmColor[r] ?? 'cyan'
}

/** Which budget a Mistral key spends from, in the operator's words. */
export const mistralScopeLabel: Record<string, string> = { vibe: 'Vibe $300', studio: '直连 $30' }

/** USD amount with cents, for the monthly allowances. */
export function usd(v: number | null | undefined, digits = 2): string {
  if (v == null || Number.isNaN(v)) return '—'
  return '$' + v.toFixed(digits)
}

export function debounce<A extends unknown[]>(fn: (...a: A) => void, wait: number) {
  let t: ReturnType<typeof setTimeout> | undefined
  const d = (...a: A) => {
    clearTimeout(t)
    t = setTimeout(() => fn(...a), wait)
  }
  d.cancel = () => clearTimeout(t)
  return d
}
