import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { AccountsPage } from './accounts/AccountsPage'
import { buildBatchMenuItems } from './accounts/BatchBar'
import { ModelsPage } from './models/ModelsPage'
import { SettingsPage } from './settings/SettingsPage'

function json(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })
}

function renderPage(ui: React.ReactElement) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(<QueryClientProvider client={qc}>{ui}</QueryClientProvider>)
}

afterEach(() => {
  vi.restoreAllMocks()
})

const baseSettings = {
  realm: { current: 'intl', options: ['intl', 'cn', 'codearts', 'raccoon', 'mistral', 'zako'] },
  custom_channels: [
    {
      id: 'zako',
      name: 'Zako Relay',
      enabled: true,
      platform_type: 'sub2api',
      default_base_url: 'https://zako.abq.asia',
      default_inflight: 16,
      max_request_images: 8,
      headers: { 'X-App': 'wb2api' },
      models: [{ id: 'zako-pro', name: 'Zako Pro' }],
      models_fetched_at: 1700000000,
    },
  ],
  channel_inflight: {
    overrides: {},
    effective: { global: 0, intl: 0, cn: 0, codearts: 3, raccoon: 2, mistral: 100, zako: 16 },
    defaults: { global: 0, intl: 0, cn: 0, codearts: 3, raccoon: 2, mistral: 100, zako: 16 },
  },
  keys: [],
  auth_required: false,
  limits: {
    reserve_credits: { global: 0, intl: null, cn: null },
  },
  switches: {},
  auto_switch_products: ['workbuddy'],
  upstream: {
    header_timeout_seconds: 120,
    idle_timeout_seconds: 300,
    codearts_history_limit_mib: 0,
    raccoon_history_limit_mib: 0,
    device_token_set: false,
    device_token_file: '',
  },
  prompt: {
    mode: 'passthrough',
    file: '',
    content: '',
    sanitize: 'identity',
    sanitize_by_realm: { zako: 'identity' },
    rules: [
      { id: 'r1', name: 'Zako Rule', realm: 'zako', model: 'zako-pro', mode: 'append', content: 'Always be concise.', enabled: true },
    ],
  },
  credits_refresh_hours: 12,
  window_probe: true,
  quota_scan_models: [],
  banned_models: [],
  banned_substring: '',
  daily_chat_web_attempts: 3,
  daily_chat_web_timeout: 120,
  ops_concurrency: 4,
  ops_interval_ms: 0,
  output_tps_limit: 0,
  model_aliases: {},
  models_only_available: false,
  proxy_slots: [
    { id: 'slot-1', name: 'HK-1', url: 'http://1.1.1.1:8080', enabled: true, ip: '', country: '', country_code: '', ip_type: '', isp: '', asn: '', probed_at: 0 },
    { id: 'slot-2', name: 'JP-1', url: 'http://2.2.2.2:8080', enabled: true, ip: '', country: '', country_code: '', ip_type: '', isp: '', asn: '', probed_at: 0 },
  ],
  proxy_slot_counts: { 'slot-1': 5, 'slot-2': 5 },
  catalog: [],
}

describe('New SettingsPage features', () => {
  it('lazy-loads tabs on demand and renders custom channels, concurrency table, per-channel sanitize, inline prompt rules with refusal retry, and proxy assign controls', async () => {
    window.sessionStorage.clear()
    const fetchedUrls: string[] = []
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      fetchedUrls.push(url)
      if (url.includes('/api/v2/settings')) return json(baseSettings)
      if (url.includes('/api/v2/agents')) return json({ clients: [], loopback: true, base_url: 'http://127.0.0.1:8080' })
      if (url.includes('/api/v2/updates')) return json({ current_version: 'dev', enabled: false })
      return json({}, 404)
    }) as unknown as typeof fetch

    renderPage(<SettingsPage />)
    // Default tab: 出口与开关 — loads custom channels immediately, does NOT eagerly fetch /updates or /agents.
    expect(await screen.findByText('自定义渠道（OpenAI 兼容 URL + Key）')).toBeInTheDocument()
    expect(screen.getByText('Zako Relay')).toBeInTheDocument()
    expect(screen.getByText('Sub2API')).toBeInTheDocument()
    expect(fetchedUrls.some((u) => u.includes('/api/v2/updates'))).toBe(false)
    expect(fetchedUrls.some((u) => u.includes('/api/v2/agents'))).toBe(false)

    // Switch to 提示词与规则 tab: prompt rules (with inline refusal retry) & per-channel sanitize.
    fireEvent.click(screen.getByRole('tab', { name: /提示词与规则/ }))
    expect(await screen.findByText('系统提示词规则（支持多条、直接在线编写）')).toBeInTheDocument()
    expect(screen.getByText('系统提示词净化（按渠道独立配置）')).toBeInTheDocument()
    expect(screen.getByDisplayValue('Always be concise.')).toBeInTheDocument()
    expect(screen.getByRole('checkbox', { name: '拒绝重试' })).toBeInTheDocument()

    // Switch to 性能与限额 tab: concurrency table.
    fireEvent.click(screen.getByRole('tab', { name: '性能与限额' }))
    expect(await screen.findByText('单账号并发限制')).toBeInTheDocument()
    expect(screen.getAllByText('100').length).toBeGreaterThanOrEqual(2)

    // Switch to 自动化与系统 tab: proxy assign controls + lazy /updates & /agents.
    fireEvent.click(screen.getByRole('tab', { name: '自动化与系统' }))
    expect(await screen.findByRole('button', { name: /分配代理/ })).toBeDisabled()
    expect(screen.getByRole('button', { name: /按渠道取消代理/ })).toBeEnabled()

    // Select one proxy slot and verify assign button activates.
    const cb = screen.getByRole('checkbox', { name: '选择代理 slot-1' })
    fireEvent.click(cb)
    await waitFor(() => {
      expect(screen.getByRole('button', { name: /分配代理 \(1\)/ })).toBeEnabled()
    })
  })
})

describe('ModelsPage custom pricing modal', () => {
  it('opens pricing modal and posts manual pricing policy', async () => {
    let postedBody: unknown = null
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input)
      if (url.includes('/api/v2/settings')) return json(baseSettings)
      if (url.includes('/api/v2/models/cooldowns')) return json({ models: [], enabled: {} })
      if (url.includes('/api/v2/models?realm=')) {
        return json({
          realm: 'intl',
          source: 'bundled',
          fetched_at: 1700000000,
          models: [{ id: 'gpt-5.4', name: 'GPT 5.4', price_usd_per_mtok: { in: 1.5, out: 6.0 } }],
        })
      }
      if (url.includes('/api/v2/pricing/policy') && init?.method === 'POST') {
        postedBody = JSON.parse(String(init.body))
        return json({ policies: {} })
      }
      return json({}, 404)
    }) as unknown as typeof fetch

    renderPage(<ModelsPage />)
    const editBtn = await screen.findByRole('button', { name: '修改 gpt-5.4 定价' })
    fireEvent.click(editBtn)
    expect(await screen.findByText(/修改模型定价/)).toBeInTheDocument()
    const saveBtn = screen.getByRole('button', { name: '保存定价' })
    fireEvent.click(saveBtn)
    await waitFor(() => {
      expect(postedBody).toMatchObject({ model: 'gpt-5.4', mode: 'manual', input: 1.5, output: 6 })
    })
  })
})

describe('Mistral dual progress bars and one-click update UI', () => {
  it('renders both Vibe $300 and 直连 $30 bars on the Mistral channel card', async () => {
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url.includes('/api/v2/settings')) return json(baseSettings)
      if (url.includes('/api/v2/accounts/summary')) {
        return json({
          total: 1,
          by_status: { ready: 1 },
          by_realm: { mistral: { ready: 1 } },
          today: { requests: 0, tokens: 0, credit: 0 },
          keys: 0,
          realms: [
            {
              realm: 'mistral',
              label: 'Mistral',
              unit: 'USD 额度',
              balance_known: true,
              remain: 300,
              available: 300,
              expiring_7d: 0,
              today_used: 0,
              total: 1,
              ready: 1,
              zero: 0,
              keys: 0,
              exhausted: 0,
              mistral: {
                preferred: 'vibe',
                all_exhausted: false,
                refresh_at: 1796083200,
                scopes: [
                  { scope: 'vibe', label: 'Vibe $300', keys: 1, ready: 1, exhausted: 0, face_usd: 300, spent_usd: 0, left_usd: 300 },
                  { scope: 'studio', label: '直连 $30', keys: 0, ready: 0, exhausted: 0, face_usd: 0, spent_usd: 0, left_usd: 0 },
                ],
              },
            },
          ],
        })
      }
      if (url.includes('/api/v2/scheduler/state')) {
        return json({ inflight: 0, capacity: 100, avg_ttft_ms: 0, avg_error_rate: 0, top_k: 1, sticky_bindings: 0, accounts: [] })
      }
      if (url.includes('/api/v2/accounts')) return json({ items: [], total: 0, limit: 100, offset: 0 })
      return json({}, 404)
    }) as unknown as typeof fetch

    renderPage(<AccountsPage />)
    expect((await screen.findAllByText('$300.00')).length).toBeGreaterThanOrEqual(1)
    expect(screen.getByText('Vibe $300')).toBeInTheDocument()
    expect(screen.getByText('直连 $30')).toBeInTheDocument()
    expect(screen.getByText('暂无 Key')).toBeInTheDocument()
  })

  it('shows Docker/binary deploy badge and triggers POST /api/v2/updates/apply', async () => {
    let applyPosted: unknown = null
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input)
      if (url.includes('/api/v2/settings')) return json(baseSettings)
      if (url.includes('/api/v2/agents')) return json({ clients: [], loopback: true, base_url: 'http://127.0.0.1:8788' })
      if (url.includes('/api/v2/updates/apply') && init?.method === 'POST') {
        applyPosted = JSON.parse(String(init.body))
        return json({
          current_version: '2.13.0',
          latest_version: '2.14.0',
          latest_tag: 'v2.14.0',
          update_available: true,
          enabled: true,
          checking: false,
          last_attempt: '2026-11-30 10:00:00',
          last_success: true,
          last_error: '',
          release_url: 'https://github.com/JnmHub/wb2api/releases/tag/v2.14.0',
          repo_url: 'https://github.com/JnmHub/wb2api',
          published_at: '',
          deploy_mode: 'docker',
          platform: 'linux/amd64',
          can_self_update: true,
          applying: true,
          apply_stage: 'downloading',
          apply_progress: 35,
          apply_target: 'v2.14.0',
          apply_detail: '已下载 8.00 / 22.00 MiB',
        }, 202)
      }
      if (url.includes('/api/v2/updates')) {
        return json({
          current_version: '2.13.0',
          latest_version: '2.14.0',
          latest_tag: 'v2.14.0',
          update_available: true,
          enabled: true,
          checking: false,
          last_attempt: '2026-11-30 10:00:00',
          last_success: true,
          last_error: '',
          release_url: 'https://github.com/JnmHub/wb2api/releases/tag/v2.14.0',
          repo_url: 'https://github.com/JnmHub/wb2api',
          published_at: '',
          deploy_mode: 'docker',
          platform: 'linux/amd64',
          can_self_update: true,
          applying: false,
        })
      }
      return json({}, 404)
    }) as unknown as typeof fetch

    window.sessionStorage.clear()
    renderPage(<SettingsPage />)
    fireEvent.click(await screen.findByRole('tab', { name: '自动化与系统' }))
    expect(await screen.findByText('Docker 容器')).toBeInTheDocument()
    const updateBtn = await screen.findByRole('button', { name: /一键更新 v2\.14\.0/ })
    fireEvent.click(updateBtn)
    const confirmBtn = await screen.findByRole('button', { name: '立即更新' })
    fireEvent.click(confirmBtn)
    await waitFor(() => {
      expect(applyPosted).toMatchObject({ version: 'v2.14.0', force: false })
    })
  })

  it('filters BatchBar menu items strictly by selected channel capabilities', () => {
    const keysOf = (realms: string[]) =>
      buildBatchMenuItems(realms)
        .filter((item): item is { key: string; label?: string } => !!item && 'key' in item && typeof item.key === 'string')
        .map((item) => item.key)

    const mistralKeys = keysOf(['mistral'])
    expect(mistralKeys).toContain('set_mistral_scope')
    expect(mistralKeys).toContain('discover_models')
    expect(mistralKeys).not.toContain('set_product')
    expect(mistralKeys).not.toContain('refresh_token')
    expect(mistralKeys).not.toContain('refresh_credits')
    expect(mistralKeys).not.toContain('checkin')
    expect(mistralKeys).not.toContain('daily_chat')

    const customKeys = keysOf(['zako'])
    expect(customKeys).toContain('refresh_credits')
    expect(customKeys).not.toContain('set_product')
    expect(customKeys).not.toContain('set_mistral_scope')
    expect(customKeys).not.toContain('refresh_token')
    expect(customKeys).not.toContain('checkin')
    expect(customKeys).not.toContain('daily_chat')

    const cnKeys = keysOf(['cn'])
    expect(cnKeys).toContain('set_product')
    expect(cnKeys).toContain('checkin')
    expect(cnKeys).not.toContain('daily_chat')
    expect(cnKeys).not.toContain('set_mistral_scope')
  })
})
