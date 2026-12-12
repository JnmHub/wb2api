import { useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Button, Card, Input, Space, Switch, Typography } from 'antd'
import { ApiError, post, type SettingsView } from '../api'
import { getRealmLabel, isBuiltInRealm } from '../format'
import { useSaveSettings } from './hooks'

function CatalogSection({ s }: { s: SettingsView }) {
  const qc = useQueryClient()
  const [msg, setMsg] = useState<Record<string, string>>({})
  const refresh = useMutation({
    mutationFn: async (realm: string) => {
      try {
        return await post<{ ok: boolean; msg: string }>('/api/v2/catalog/refresh', { realm })
      } catch (e) {
        if (e instanceof ApiError) return { ok: false, msg: e.message }
        throw e
      }
    },
    onSuccess: (r, realm) => {
      setMsg((m) => ({ ...m, [realm]: r.msg }))
      qc.invalidateQueries({ queryKey: ['settings'] })
    },
  })
  const label: Record<string, string> = {
    remote: '上游 API 实时',
    cache: '本机桌面缓存文件',
    legacy: '桌面缓存（宽松解析）',
    bundled: '内置快照',
    custom: '自定义渠道目录',
    'not built yet': '尚未加载',
  }
  return (
    <Card title="模型清单" extra={<Typography.Text type="secondary">同一出口 30 秒冷却</Typography.Text>}>
      <Typography.Paragraph type="secondary" style={{ marginBottom: 8 }}>
        /v1/models 的内容。优先从上游 /v3/config 取，每 5 分钟缓存；这里可以手动刷新。
      </Typography.Paragraph>
      <Space direction="vertical" size={0} style={{ width: '100%' }}>
        {(s.catalog ?? []).map((c) => (
          <div key={c.realm} className="catline">
            <b>{getRealmLabel(c.realm, s.custom_channels)}</b>
            <span>{label[c.source] ?? c.source}</span>
            <span className="dim">{c.count ? c.count + ' 个模型' : '暂无'}</span>
            <span className="dim">{c.fetched_at ? new Date(c.fetched_at * 1000).toLocaleString() : ''}</span>
            <span className="spacer" />
            {msg[c.realm] && <span className="dim">{msg[c.realm]}</span>}
            {c.realm === 'mistral' || c.realm === 'google-ai-plan' || !isBuiltInRealm(c.realm) ? (
              <Button size="small" href="/#/models" title="去模型页刷新或获取模型">
                去模型页
              </Button>
            ) : (
              <Button size="small" loading={refresh.isPending} onClick={() => refresh.mutate(c.realm)}>
                刷新
              </Button>
            )}
          </div>
        ))}
      </Space>
    </Card>
  )
}

function ModelsSection({ s }: { s: SettingsView }) {
  const save = useSaveSettings()
  const [models, setModels] = useState(s.banned_models.join('\n'))
  const [sub, setSub] = useState(s.banned_substring)
  const dirty = models !== s.banned_models.join('\n') || sub !== s.banned_substring
  return (
    <Card
      title="模型封锁"
      extra={
        <Button
          type="primary"
          size="small"
          disabled={!dirty || save.isPending}
          onClick={() => save.mutate({ banned_models: models.split(/[\s,]+/).filter(Boolean), banned_substring: sub })}
        >
          保存封锁名单
        </Button>
      }
    >
      <Typography.Paragraph type="secondary">
        命中的模型在网关本机直接返回 400，不会发往上游；同时从 `/v1/models` 列表里隐藏。精确名单优先于封锁子串，白名单（`allowed_models` / `allowed_prefixes`，默认空）又会覆盖两者。
      </Typography.Paragraph>
      <Typography.Text type="secondary">精确封锁的模型（每行一个，大小写不敏感）</Typography.Text>
      <Input.TextArea className="mono" rows={4} value={models} onChange={(e) => setModels(e.target.value)} placeholder={'gpt-5.5\ndeepseek-v4-pro'} />
      <div style={{ marginTop: 12 }}>
        <Typography.Text type="secondary">封锁子串（模型名包含它就拒绝，留空 = 关闭）</Typography.Text>
        <Input className="mono" value={sub} onChange={(e) => setSub(e.target.value)} placeholder="image-alpha" />
      </div>
      {save.isError && <Typography.Text type="danger">{String(save.error)}</Typography.Text>}
    </Card>
  )
}

function ModelRoutingSection({ s }: { s: SettingsView }) {
  const save = useSaveSettings()
  const asText = (m: Record<string, string> | undefined) => Object.entries(m ?? {}).map(([k, v]) => `${k}=${v}`).join('\n')
  const chainText = (m: Record<string, string[]> | undefined) =>
    Object.entries(m ?? {}).map(([k, v]) => `${k}: ${v.join(', ')}`).join('\n')
  const [alias, setAlias] = useState(asText(s.model_aliases))
  const [chain, setChain] = useState(chainText(s.model_fallbacks))
  const [onlyAvailable, setOnlyAvailable] = useState<boolean>(s.models_only_available ?? false)
  const dirty = alias !== asText(s.model_aliases) || chain !== chainText(s.model_fallbacks) || onlyAvailable !== (s.models_only_available ?? false)
  const saveAll = () => {
    const map: Record<string, string> = {}
    for (const line of alias.split(/\r?\n/)) {
      const i = line.indexOf('=')
      if (i <= 0) continue
      const k = line.slice(0, i).trim().toLowerCase()
      const v = line.slice(i + 1).trim()
      if (k && v) map[k] = v
    }
    const chains: Record<string, string[]> = {}
    for (const line of chain.split(/\r?\n/)) {
      const i = line.indexOf(':')
      if (i <= 0) continue
      const k = line.slice(0, i).trim().toLowerCase()
      const v = line.slice(i + 1).split(',').map((x) => x.trim().toLowerCase()).filter(Boolean)
      if (k && v.length > 0) chains[k] = v.slice(0, 8)
    }
    save.mutate({ model_aliases: map, model_fallbacks: chains, models_only_available: onlyAvailable })
  }
  return (
    <Card
      title="模型路由"
      extra={
        <Button type="primary" size="small" disabled={!dirty || save.isPending} onClick={saveAll}>
          保存路由规则
        </Button>
      }
    >
      <Typography.Paragraph type="secondary">
        别名把客户端发来的模型名映射成真实模型（每行 <code>别名=真实模型</code>，大小写不敏感）。别名在封锁 / 限额 / 选号之前解析，所以整条链路只看到真实模型；带别名的模型也会出现在 `/v1/models` 里（`alias_of` 指向真实 id）。
      </Typography.Paragraph>
      <Input.TextArea className="mono" rows={4} value={alias} onChange={(e) => setAlias(e.target.value)} placeholder={'claude-sonnet-4=glm-4.7\nclaude-3-5-haiku=deepseek-v4.1-flash'} />
      <div style={{ marginTop: 12 }}>
        <Typography.Paragraph type="secondary">
          模型后备链（每行 <code>模型: 后备1, 后备2</code>）。只有当前模型在<strong>所有</strong>账号上都被限流 / 冷却 / 失去权限时才会往下走一步，最多 8 段；返回体里的 <code>model</code> 仍然是客户端请求的名字。
        </Typography.Paragraph>
        <Input.TextArea className="mono" rows={4} value={chain} onChange={(e) => setChain(e.target.value)} placeholder={'deepseek-v4.1-flash: space-bunny, glm-4.7'} />
      </div>
      <div style={{ marginTop: 12 }}>
        <Space>
          <Switch checked={onlyAvailable} onChange={setOnlyAvailable} />
          <Typography.Text>仅列出当前可用的模型（关闭时 `/v1/models` 返回完整目录）</Typography.Text>
        </Space>
      </div>
      {save.isError && <Typography.Text type="danger">{String(save.error)}</Typography.Text>}
    </Card>
  )
}

export default function ModelsTab({ s }: { s: SettingsView }) {
  return (
    <Space direction="vertical" size={16} style={{ width: '100%' }}>
      <CatalogSection s={s} />
      <ModelRoutingSection s={s} />
      <ModelsSection s={s} />
    </Space>
  )
}
