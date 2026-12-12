// Thin fetch wrapper for the dashboard API. The session lives in an HttpOnly
// cookie (JS never sees it); the CSRF token is kept in memory and re-fetched
// from /session after a page reload.

// Realm names the upstream channel an account or API key belongs to: the five
// built-in channels plus any user-defined custom channels.
export type BuiltInRealm = 'intl' | 'cn' | 'codearts' | 'raccoon' | 'mistral' | 'google-ai-plan' | 'mistral-vibe'
export type Realm = BuiltInRealm | (string & {})

/** Which budget a Mistral key spends from: the $300 Vibe one or the $30 direct one. */
export type MistralScope = 'vibe' | 'studio'

export class ApiError extends Error {
  status: number
  code?: string
  constructor(status: number, message: string, code?: string) {
    super(message)
    this.status = status
    this.code = code
  }
}

let csrf = ''
export function setCsrf(v: string) {
  csrf = v
}

type Unauthorized = () => void
const listeners = new Set<Unauthorized>()
export function onUnauthorized(fn: Unauthorized) {
  listeners.add(fn)
  return () => {
    listeners.delete(fn)
  }
}

export async function api<T>(method: string, path: string, body?: unknown): Promise<T> {
  const headers: Record<string, string> = { Accept: 'application/json' }
  if (body !== undefined) headers['Content-Type'] = 'application/json'
  if (method !== 'GET' && csrf) headers['X-WB-CSRF'] = csrf
  const res = await fetch(path, {
    method,
    headers,
    credentials: 'same-origin',
    body: body === undefined ? undefined : JSON.stringify(body),
  })
  let data: unknown = null
  const text = await res.text()
  if (text) {
    try {
      data = JSON.parse(text)
    } catch {
      data = null
    }
  }
  if (!res.ok) {
    const err = (data as { error?: { message?: string; code?: string } } | null)?.error
    // Only "your session is gone" signs the user out. A 401 for a wrong password
    // (code invalid_password) or the session probe itself must not.
    if (res.status === 401 && err?.code === 'login_required') listeners.forEach((fn) => fn())
    throw new ApiError(res.status, err?.message ?? `HTTP ${res.status}`, err?.code)
  }
  return data as T
}

export const get = <T>(path: string) => api<T>('GET', path)
export const post = <T>(path: string, body?: unknown) => api<T>('POST', path, body ?? {})
export const patch = <T>(path: string, body: unknown) => api<T>('PATCH', path, body)
export const del = <T>(path: string) => api<T>('DELETE', path)
export const put = <T>(path: string, body: unknown) => api<T>('PUT', path, body)

// ------------------------------------------------------------------- types

export interface SessionInfo {
  authenticated: boolean
  csrf?: string
  remember?: boolean
  expires_at?: number
  using_default_password: boolean
}

export type Status = 'ready' | 'expiring' | 'cooling' | 'restricted' | 'need_login' | 'disabled' | 'no_credit'

export interface Account {
  uid: string
  short_id: string
  nickname: string
  realm: Realm
  product: string
  enterprise_id: string
  enabled: boolean
  weight: number
  max_inflight?: number
  effective_max_inflight?: number
  base_url?: string
  note: string
  disabled_models: string[]
  source: string
  proxy_slot: string
  proxy: string
  expires_at: number
  status: Status
  need_login: boolean
  has_refresh_token: boolean
  added_at: number
  inflight: number
  today: { requests: number; tokens: number; credit: number }
  tasks_enabled: boolean
  tier: string
  cooldown_for?: number
  restricted_for?: number
  unavailable_reason?: string
  model_cooldowns?: { model: string; expires_at: number; reason?: string }[]
  credits?: {
    remain?: number
    total?: number
    used?: number
    plan?: string
    reset?: string
    payg?: boolean
    updated_at?: number
    other_budget?: { platform: string; unit: string; total: number; remain: number; reset?: string; payg?: boolean }
    studio_uid?: string
    studio_status?: string
    source?: string
    /** Raccoon: the unit label ("积分") or custom channel ("USD"). */
    unit?: string
    unlimited?: boolean
    platform?: string
    endpoint?: string
    available?: number
    wallets?: { type: string; displayName?: string; balance: number }[]
    subscription?: { planName?: string; status?: string; expireAt?: string }
  }
  refresh?: { failures: number; next_try: number; last_error: string }
  /** Mistral only: the monthly budget this key spends, and what is left of it. */
  mistral?: MistralBudget
  /** Set to the spent scope ("vibe" | "studio") when that budget is gone. */
  budget_exhausted?: string
  /** Last check-in result, normalised by the gateway for both channels. */
  checkin?: { at?: string | number; ok?: boolean; message?: string; credits?: number; channel?: string }
  // detail only
  machine_id?: string
  session_id?: string
  domain?: string
  stats?: { requests: number; failures: number }
  credits_raw?: unknown
  model_caps?: unknown
}

export interface MistralOfficialBudgetDetail {
  initial_budget: number
  usage_percentage: number
  used_usd: number
  remaining_usd: number
  currency?: string
  reset_at?: string
  reset_unix?: number
  payg_enabled?: boolean
}

export interface MistralWalletBrief {
  face_usd: number
  spent_usd: number
  left_usd: number
  used_pct: number
  payg_enabled?: boolean
  official?: boolean
  exhausted?: boolean
}

export interface MistralBudget {
  scope: string
  scope_label: string
  face_usd: number
  spent_usd: number
  left_usd: number
  used_pct: number
  exhausted: boolean
  /** Unix seconds of the next monthly allowance refresh. */
  refresh_at: number
  last_used: number
  requests: number
  rejected?: string
  official?: boolean
  plan?: string
  payg_enabled?: boolean
  billing_probed_at?: number
  vibe_official?: MistralOfficialBudgetDetail
  api_official?: MistralOfficialBudgetDetail
  vibe?: MistralWalletBrief
  api?: MistralWalletBrief
  total_face_usd?: number
  total_left_usd?: number
  /**
   * Always true in the current build: both allowances are spendable, and which
   * one a call draws from is decided by the outbound body's metadata block
   * (verified 2026-11-30 end to end: gateway chat moved vibe_budget, api_budget
   * stayed flat). Kept so a future routing change can flip it again.
   */
  vibe_billable?: boolean
  /** How the outbound call is routed to an allowance: "metadata". */
  billing_route?: string
}

/** One channel's aggregated state for the accounts page. */
export interface RealmRow {
  realm: Realm | string
  label: string
  /** What the number means: 积分 / 积分（签到）/ USD 额度. */
  unit: string
  /** false when the channel has no balance source (CodeArts): show "—", not 0. */
  balance_known: boolean
  monthly_limit?: number
  budget_count?: number
  remain: number
  available: number
  expiring_7d: number
  today_used: number
  total: number
  ready: number
  zero: number
  keys: number
  exhausted: number
  mistral?: {
    scopes: { scope: string; label: string; keys: number; ready: number; exhausted: number; face_usd: number; spent_usd: number; left_usd: number }[]
    preferred: string
    all_exhausted: boolean
    refresh_at: number
    /** Whether any chat call can still spend the Vibe allowance (false after v2). */
    vibe_billable?: boolean
  }
}

/** One Mistral budget's aggregate across the pool. */
export interface MistralScopeSummary {
  scope: string
  label: string
  keys: number
  ready: number
  exhausted: number
  face_usd: number
  spent_usd: number
  left_usd: number
  refresh_at: number
}

export interface MistralSummary {
  keys: number
  enabled: number
  scopes: MistralScopeSummary[]
  /** The budget the scheduler will draw from first (empty = nothing usable). */
  preferred: string
  all_exhausted: boolean
  refresh_at: number
  /** See MistralBudget.vibe_billable. */
  vibe_billable?: boolean
}

export interface AccountPage {
  items: Account[]
  total: number
  offset: number
  limit: number
}

export interface AccountSummary {
  total: number
  by_status: Partial<Record<Status, number>>
  by_realm: Record<string, Partial<Record<Status, number>>>
  model_cooling?: number
  cooling_total?: number
  today: { tokens: number; requests: number; credit?: number }
  credits?: {
    remain: number
    available: number
    expiring_7d: number
    today_used: number
    known: number
    zero: number
  }
  by_realm_credits?: Record<
    string,
    { remain: number; available: number; expiring_7d: number; total: number; ready: number; zero: number; keys: number }
  >
  keys?: number
  mistral?: MistralSummary
  /** One row per channel that holds at least one account, in its own unit. */
  realms?: RealmRow[]
}

export interface SchedulerSummary {
  realm: string
  top_k: number
  total: number
  inflight: number
  capacity: number
  tracked: number
  ttft_ms: number
  error_rate: number
  states: Partial<Record<Status, number>>
  hot: {
    uid: string
    short_id: string
    nickname: string
    realm: string
    state: Status
    inflight: number
    max_inflight: number
    weight: number
    score: number
    ttft_ms?: number
    error_rate?: number
  }[]
}

export interface Job {
  id: string
  kind: string
  state: 'running' | 'done' | 'cancelled'
  total: number
  done: number
  failed: number
  errors?: { item: string; error: string }[]
}

export interface UsageAgg {  requests: number
  ok: number
  aborted: number
  failed: number
  prompt_tokens: number
  completion_tokens: number
  reasoning_tokens: number
  cached_tokens: number
  total_tokens: number
  credit: number
  avg_elapsed_ms: number
  avg_ttft_ms: number
  tokens_per_sec: number
  cache_hit_pct: number
}

/** One upstream channel's share of the traffic. */
export interface ChannelUsageRow extends UsageAgg {
  key: string
  realm: string
  /** Display name the gateway sent ("WorkBuddy 国际版", "Mistral", …). */
  label: string
  /** Upstream vendor family (intl and cn are both "workbuddy"). */
  family: string
  /** Token share of the whole window, 0–100. */
  token_share_pct?: number
}

export interface UsageSummary {
  totals: UsageAgg
  by_model: (UsageAgg & { key: string })[]
  by_account: (UsageAgg & { key: string })[]
  by_key: (UsageAgg & { key: string })[]
  by_realm: (UsageAgg & { key: string })[]
  /** Decorated per-channel rows (label / family / share). */
  channels?: ChannelUsageRow[]
  by_account_truncated: boolean
  queue: {
    written: number
    dropped: number
    last_error: string
    depth: number
    capacity: number
    workers: number
    batches: number
    failed: number
    overflow: string
  }
}

export interface SeriesPoint extends UsageAgg {
  bucket: string
}

export interface UsageRequest {
  mistral_route?: { realm: string; scope: 'vibe' | 'studio'; fallback?: boolean }
  id: number
  at: number
  model: string
  account: string
  realm: string
  key: string
  stream: boolean
  outcome: string
  status: number
  elapsed_ms: number
  ttft_ms?: number
  gen_ms?: number
  held_ms: number
  prompt_tokens: number
  completion_tokens: number
  reasoning_tokens: number
  cached_tokens: number
  total_tokens: number
  credit: number
  reasoning_effort: string
  usage_estimated: boolean
  error: string
  tokens_per_sec: number
}

export interface UsageRequestPage {
  requests: UsageRequest[]
  next_before: number
}

export interface CatalogModel {
  id: string
  name?: string
  description?: string
  context_length?: number
  context_windows?: number[]
  max_output_tokens?: number
  reasoning_efforts?: string[] | Record<string, string>
  reasoning_mode?: 'passthrough' | 'unsupported' | 'fixed'
  supports_vision?: boolean
  supports_tool_calls?: boolean
  supports_reasoning?: boolean
  vision_note?: string
  /** Per-million-token pricing (custom policy override > OpenRouter > channel preset). */
  price_usd_per_mtok?: { in: number; out: number; cached?: number; cache_write?: number }
  price_source?: string
  price_policy?: PricingPolicy
  /** Custom channel per-model effective max request images (0 = unlimited). */
  max_request_images?: number
  /** Custom channel explicit per-model override (>0 limit, -1 unlimited, undefined inherit). */
  model_max_images?: number
  channel_default_max_images?: number
  /** Raccoon only: the credit multiplier of one call. */
  multiplier?: number
}

export interface ModelCatalogue {
  realm: string
  source: string
  fetched_at: number
  models: CatalogModel[]
  /** Account count of the channel (only sent for codearts / raccoon). */
  accounts?: number
}

// ---------------------------------------------------------------- settings

export interface KeyView {
  id: string
  name: string
  key_preview: string
  realm: '' | Realm
  models: string[]
  accounts: string[]
  /** Pins the key to one mistral budget; '' = let the channel decide. */
  mistral_scope?: '' | MistralScope
  concurrency_limit: number
  tps_limit: number
  enabled: boolean
  debug?: boolean
  created_at: string
  deleted_at: string
  deleted: boolean
}

export interface LimitEntry {
  global: number
  intl: number | null
  cn: number | null
}

export interface ProxySlot {
  id: string
  name: string
  url: string
  enabled: boolean
  ip: string
  country: string
  country_code: string
  ip_type: string
  isp: string
  asn: string
  probed_at: number
}

export interface CatalogStatus {
  realm: string
  source: string
  fetched_at: number
  count: number
}

export interface CustomChannelModel {
  id: string
  name?: string
  owned_by?: string
  context_length?: number
  max_output_tokens?: number
  supports_vision?: boolean
}

export type CustomPlatformType = 'auto' | 'sub2api' | 'newapi' | 'opendesign'

export interface CustomChannel {
  id: string
  name: string
  enabled: boolean
  platform_type?: CustomPlatformType
  default_base_url?: string
  default_inflight: number
  max_request_images: number
  model_max_images?: Record<string, number>
  headers?: Record<string, string>
  models?: CustomChannelModel[]
  models_fetched_at?: number
  note?: string
  accounts_total?: number
  accounts_ready?: number
}

export interface PromptRule {
  id: string
  name?: string
  realm: string
  model?: string
  /** API key id. Empty = every key; a value limits the rule to that key only. */
  key?: string
  mode: 'append' | 'custom'
  content: string
  /** Built-in preset id. The gateway resolves the body, so a release can update the wording. */
  preset?: string
  enabled: boolean
  /** Custom-mode fine-grained Agent cleanup controls. */
  strip_agent_user?: boolean
  keep_project_docs?: boolean
  tools_mode?: 'keep' | 'compact' | 'strip'
  /** Per-rule refusal retry (scoped together with this rule's Key + Channel + Model). */
  refusal_retry?: boolean
  refusal_retry_attempts?: number
}

/** One built-in system-prompt body the panel offers as a dropdown entry. */
export interface PromptPreset {
  id: string
  name: string
  group: string
  description: string
  content: string
}

/** One scoped override for refusal retry. Empty realm/model means "any". */
export interface AnswerRetryRule {
  id: string
  realm: string
  model: string
  enabled: boolean
  /** 0 = inherit the global attempt count. */
  attempts: number
}

/** Refusal retry: an apology answer is re-asked instead of being returned. */
export interface AnswerRetryConfig {
  enabled: boolean
  attempts: number
  rules: AnswerRetryRule[]
}

export interface ChannelInflightView {
  overrides: Record<string, number>
  effective: Record<string, number>
  defaults: Record<string, number>
}

export interface RuntimeConfig {
  sched_top_k: number
  max_attempts: number
  sticky_escape_ttft_ms: number
  sticky_escape_error_rate: number
  per_account_inflight: number
  redis_inflight: number
  redis_wait_ms: number
  shared_limit_fail_open: boolean
  max_body_mb: number
  first_output_ms: number
  downstream_write_ms: number
}

export interface SettingsView {
  realm: { current: Realm; options: string[] }
  custom_channels?: CustomChannel[]
  runtime?: RuntimeConfig
  runtime_defaults?: RuntimeConfig
  redis_connected?: boolean
  channel_inflight?: ChannelInflightView
  keys: KeyView[]
  auth_required: boolean
  limits: Record<string, LimitEntry>
  switches: Record<string, boolean>
  auto_switch_products: string[]
  upstream: {
    header_timeout_seconds: number
    idle_timeout_seconds: number
    codearts_history_limit_mib: number
    raccoon_history_limit_mib: number
    mistral_history_limit_mib?: number
    [key: `${string}_history_limit_mib`]: number | undefined
    [key: `${string}_history_limit_tokens`]: number | undefined
    history_report_removed_tokens?: boolean
    mistral_h2_enabled?: boolean
    mistral_h2_conns?: number
    device_token_set: boolean
    device_token_file: string
  }
  prompt: {
    mode: 'passthrough' | 'custom' | 'append'
    file: string
    content?: string
    sanitize: 'off' | 'identity' | 'full'
    sanitize_by_realm?: Record<string, 'off' | 'identity' | 'full'>
    rules?: PromptRule[]
    /** Built-in bodies the panel offers as a dropdown; the gateway owns the text. */
    presets?: PromptPreset[]
  }
  /** Refusal retry defaults and per channel/model overrides. */
  answer_retry?: AnswerRetryConfig
  credits_refresh_hours: number
  window_probe: boolean
  quota_scan_models: string[]
  banned_models: string[]
  banned_substring: string
  daily_chat_web_attempts: number
  daily_chat_web_timeout: number
  ops_concurrency: number
  ops_interval_ms: number
  output_tps_limit: number
  model_aliases: Record<string, string>
  models_only_available: boolean
  model_fallbacks?: Record<string, string[]>
  proxy_slots: ProxySlot[]
  proxy_slot_counts?: Record<string, number>
  catalog?: CatalogStatus[]
  /** Live value of the mistral budget fallback (pool authority). */
  mistral_auto_switch?: boolean
}

export interface LogEntry {
  id: number
  ts: string
  time: string
  level: 'INFO' | 'WARN' | 'ERROR'
  tag: string
  msg: string
}

export interface LogList {
  entries: LogEntry[]
  last: number
  tags: string[]
}

export interface DebugPromptTrace {
  mode?: string
  from_rule?: boolean
  replaced?: boolean
  sanitize?: string
  text_length?: number
}

export interface DebugAttempt {
  index: number
  account_uid?: string
  account_nick?: string
  realm?: string
  product?: string
  url?: string
  request_headers?: Record<string, string>
  request_body?: string
  request_bytes?: number
  request_truncated?: boolean
  status?: number
  response_headers?: Record<string, string>
  response_body?: string
  response_bytes?: number
  response_truncated?: boolean
  transport_error?: string
  duration_ms: number
}

export interface DebugLogEntry {
  capture_keywords?: string[]
  matched_passages?: string[]
  removed_empty_user_count?: number
  removed_empty_user_indices?: number[]
  id: number
  request_id?: string
  at: number
  time: string
  key_id: string
  key_name: string
  endpoint: string
  method: string
  path: string
  realm?: string
  client_model?: string
  model?: string
  stream: boolean
  status?: number
  elapsed_ms: number
  error?: string
  prompt?: DebugPromptTrace
  client_headers?: Record<string, string>
  client_body?: string
  client_bytes?: number
  client_body_truncated?: boolean
  attempts?: DebugAttempt[]
}

export interface DebugLogSummary {
  id: number
  request_id?: string
  at: number
  time: string
  key_id: string
  key_name: string
  endpoint: string
  realm?: string
  client_model?: string
  model?: string
  stream: boolean
  status?: number
  elapsed_ms: number
  error?: string
  account_nick?: string
  attempts_count: number
  prompt_mode?: string
  prompt_from_rule?: boolean
  prompt_sanitize?: string
  client_bytes?: number
  response_bytes?: number
}

export interface DebugLogList {
  capture_keywords?: string[]
  entries: DebugLogSummary[]
  total: number
  max_entries: number
  debug_keys: { id: string; name: string; realm?: string; enabled: boolean }[]
}

export interface ActivityRow {
  ts: string
  uid: string
  nickname: string
  realm: string
  task: string
  trigger: string
  ok: boolean
  message: string
  state?: string
  day?: string
  credits?: number
  next_retry_at?: number
}

export interface ActivityList {
  rows: ActivityRow[]
  total: number
  limit: number
  truncated: boolean
}

export interface SchedulerStatus {
  enabled: boolean
  running: boolean
  last_run_time: string
  next_run_time: string
  last_summary: string
  schedule: Record<string, number[]>
  logs: string[]
  credits: { ttl_hours: number; last_run: string; last_uid: string; last_error: string }
  codearts_daily: CodeArtsDailyStatus
  raccoon_daily: RaccoonDailyStatus
}

/** Raccoon (小浣熊) daily task: the desktop "home" points grant. */
export interface RaccoonDailyStatus {
  available: boolean
  enabled: boolean
  time: string
  uids: string[]
  running: boolean
  last_run_at?: string
  next_run_at?: string
  account_count: number
  states: Record<string, number>
}

export interface CodeArtsDailyStatus {
  available: boolean
  enabled: boolean
  time: string
  uids: string[]
  running: boolean
  last_run_at?: string
  next_run_at?: string
  account_count: number
  states: Record<string, number>
}

export interface ActionResult {
  ok: boolean
  msg?: string
  error?: string
  need_relogin?: boolean
  // probe results
  reply?: string
  elapsed_ms?: number
  status?: number
  restricted?: boolean
  network?: boolean
  // The model the probe actually sent: the input is left empty when the
  // operator wants automatic selection, so echoing it back turns a bare
  // "failed" into "failed on <model>".
  model?: string
}

export interface ImportReport {
  added: string[]
  updated: string[]
  skipped: { uid: string; reason: string }[]
  invalid: { index: number; reason: string }[]
}

export interface ImportResponse {
  count: number
  dry_run: boolean
  result: ImportReport
}

export interface LoginStart {
  state: string
  authUrl: string
  realm: Realm
  platform: string
  /** Raccoon only: "web" (loopback callback) or "desktop" (custom scheme). */
  mode?: 'web' | 'desktop'
  /** Raccoon / Google AI Ultra: the URL the browser will try to land on after sign-in. */
  callback?: string
  hint?: string
  notice?: string
}

export interface LoginPoll {
  status: 'pending' | 'ok' | 'error' | 'expired' | 'unknown'
  message?: string
  uid?: string
  nickname?: string
}

export interface GrowthTask {
  code: string
  title: string
  description: string
  jump_url: string
  status: string
  type: string
  current: number
  target: number
  reward_credit: number
  reward_energy: number
}

export interface GrowthSummary {
  energy: number
  streak_days: number
  travel: { state: string; daily_limit_reached?: boolean }
}

export interface TasksSnapshot {
  // Null when the gateway holds no WorkBuddy 国内版 account at all: the endpoint
  // answers 200 with an empty snapshot and a reason rather than 404.
  account: { uid: string; nickname: string; realm: string; enterprise: boolean } | null
  accounts: { uid: string; nickname: string; realm: string; enterprise: boolean }[]
  tasks: GrowthTask[]
  summary: GrowthSummary
  available?: boolean
  reason?: string
}

export interface GrowthRun {
  ok: boolean
  credit_added?: number
  logs?: string[]
  msg?: string
  accounts_count?: number
}

export interface RemainingRow {
  uid: string
  nickname: string
  realm: string
  model: string
  used: number
  budget: number | null
  remaining: number | null
  used_pct: number | null
  reset_at?: number
  cooling: boolean
  estimated: boolean
}

export interface RemainingModel {
  realm: string
  model: string
  budget: number | null
  total_remaining: number | null
  pairs: number
  cooling: number
  unknown: number
}

export interface RemainingPayload {
  window_seconds: number
  generated_at: number
  rows: RemainingRow[]
  models: RemainingModel[]
  etag: string
}

export interface UpdateStatus {
  current_version: string
  latest_version: string | null
  latest_tag: string
  update_available: boolean
  enabled: boolean
  checking: boolean
  last_attempt: string
  last_success: boolean
  last_error: string
  release_url: string
  repo_url: string
  published_at: string
  skipped?: string
  deploy_mode?: 'docker' | 'binary' | string
  platform?: string
  asset_name?: string
  can_self_update?: boolean
  applying?: boolean
  apply_stage?: string
  apply_progress?: number
  apply_target?: string
  apply_detail?: string
  apply_error?: string
}

export interface DesktopFile {
  path: string
  file: string
  realm: string
  realm_name: string
  domain: string
  uid: string
  nickname: string
  expires_at: number
  readable: boolean
  valid: boolean
  encrypted: boolean
  needs_key: boolean
  error: string
}

export interface DesktopStatus {
  platform: string
  hunt_supported: boolean
  hunt_hint: string
  keyblob: string
  keyblob_found: boolean
  key_id: string
  key_cached: boolean
  key_source: string
  error: string
}

export interface DesktopResult {
  ok?: boolean
  status: DesktopStatus
  files: DesktopFile[]
  imported?: { path: string; uid?: string; nickname?: string; realm?: string; ok?: boolean; error?: string }[]
}

export interface PricingPrice {
  input: number
  output: number
  cache_read: number
  cache_write: number
}

export interface PricingModel {
  id: string
  name: string
  price: PricingPrice
}

export interface PricingPolicy {
  mode: string
  or_id?: string
  input?: number
  output?: number
  cache_read?: number
  cache_write?: number
  note?: string
}

export interface PricingStatus {
  fetched_at: string
  usd_cny: number
  source: string
  models: number
  catalogue: PricingModel[]
  policies: Record<string, PricingPolicy>
  error: string
  stale: boolean
}

export interface PricingCostRow {
  model: string
  requests: number
  prompt_tokens: number
  completion_tokens: number
  cached_tokens: number
  cost_cny: number
  cost_usd: number
  priced: boolean
  source: string
}

export interface PricingCost {
  since: string
  until: string
  models: PricingCostRow[]
  totals: { cost_cny: number; cost_usd: number; priced_models: number; unpriced_models: number }
}

export interface AgentApplied {
  at: string
  base_url: string
  model: string
  files: number
  external_change: boolean
}

export interface AgentClient {
  id: string
  label: string
  desc: string
  protocol: string
  installed: boolean
  configured: boolean
  config_paths: string[]
  applied?: AgentApplied
}

export interface AgentsView {
  clients: AgentClient[]
  loopback: boolean
  base_url: string
}

export interface ModelCoolingRow {
  model: string
  realm: string
  cooling: number
  available: number
  earliest_expiry: number
  latest_expiry: number
  reasons: Record<string, number>
}
