import { lazy, Suspense, useState } from 'react'
import { Spin, Tabs, Typography } from 'antd'
import { useSettings, useSaveSettings } from './hooks'

export { useSettings, useSaveSettings }

const GeneralTab = lazy(() => import('./GeneralTab'))
const PromptTab = lazy(() => import('./PromptTab'))
const KeysTab = lazy(() => import('./KeysTab'))
const ModelsTab = lazy(() => import('./ModelsTab'))
const PerformanceTab = lazy(() => import('./PerformanceTab'))
const SystemTab = lazy(() => import('./SystemTab'))

type TabKey = 'general' | 'prompt' | 'keys' | 'models' | 'performance' | 'system'

const VALID_TABS = new Set<TabKey>(['general', 'prompt', 'keys', 'models', 'performance', 'system'])
const STORAGE_KEY = 'wb2api.settings.tab'

function readInitialTab(): TabKey {
  try {
    const saved = window.sessionStorage.getItem(STORAGE_KEY) as TabKey | null
    if (saved && VALID_TABS.has(saved)) return saved
  } catch {
    // ignore storage errors in private/test environments
  }
  return 'general'
}

const TabLoading = (
  <div style={{ padding: '48px 0', textAlign: 'center' }}>
    <Spin tip="加载分组…" />
  </div>
)

export function SettingsPage() {
  const q = useSettings()
  const [active, setActive] = useState<TabKey>(readInitialTab)
  // Track which tabs have been visited so unvisited tabs neither load their
  // lazy JS chunks nor fire secondary network requests (/updates, /agents).
  const [visited, setVisited] = useState<Record<TabKey, boolean>>(() => ({
    general: false,
    prompt: false,
    keys: false,
    models: false,
    performance: false,
    system: false,
    [readInitialTab()]: true,
  }))

  const handleChange = (key: string) => {
    const next = (VALID_TABS.has(key as TabKey) ? key : 'general') as TabKey
    setActive(next)
    setVisited((cur) => (cur[next] ? cur : { ...cur, [next]: true }))
    try {
      window.sessionStorage.setItem(STORAGE_KEY, next)
    } catch {
      // ignore
    }
  }

  if (q.isPending) return <div className="page dim">加载中…</div>
  if (q.isError) return <div className="page err">{(q.error as Error).message}</div>
  const s = q.data

  const items = [
    {
      key: 'general',
      label: '出口与开关',
      children: visited.general ? (
        <Suspense fallback={TabLoading}>
          <GeneralTab s={s} />
        </Suspense>
      ) : null,
    },
    {
      key: 'prompt',
      label: `提示词与规则${(s.prompt.rules?.length ?? 0) > 0 ? ` (${s.prompt.rules!.length})` : ''}`,
      children: visited.prompt ? (
        <Suspense fallback={TabLoading}>
          <PromptTab s={s} />
        </Suspense>
      ) : null,
    },
    {
      key: 'keys',
      label: `API Key${s.keys.filter((k) => !k.deleted).length > 0 ? ` (${s.keys.filter((k) => !k.deleted).length})` : ''}`,
      children: visited.keys ? (
        <Suspense fallback={TabLoading}>
          <KeysTab s={s} />
        </Suspense>
      ) : null,
    },
    {
      key: 'models',
      label: '模型与路由',
      children: visited.models ? (
        <Suspense fallback={TabLoading}>
          <ModelsTab s={s} />
        </Suspense>
      ) : null,
    },
    {
      key: 'performance',
      label: '性能与限额',
      children: visited.performance ? (
        <Suspense fallback={TabLoading}>
          <PerformanceTab s={s} />
        </Suspense>
      ) : null,
    },
    {
      key: 'system',
      label: '自动化与系统',
      children: visited.system ? (
        <Suspense fallback={TabLoading}>
          <SystemTab s={s} />
        </Suspense>
      ) : null,
    },
  ]

  return (
    <div className="page settings">
      <div className="page-head">
        <div>
          <Typography.Title level={3} style={{ margin: 0 }}>
            设置
          </Typography.Title>
          <Typography.Text type="secondary">按模块分组懒加载；修改后立即生效。</Typography.Text>
        </div>
      </div>

      <Tabs
        activeKey={active}
        onChange={handleChange}
        items={items}
        destroyOnHidden={false}
      />
    </div>
  )
}
