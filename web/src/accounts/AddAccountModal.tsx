import { useEffect, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Alert, Button, Input, InputNumber, Segmented, Select, Space, Typography } from 'antd'
import { get, post, type LoginPoll, type LoginStart, type Realm, type SettingsView } from '../api'
import { CopyButton, Modal } from '../components/Modal'
import { buildRealmOptions, isBuiltInRealm } from '../format'

/**
 * Browser (OAuth device) login: the gateway asks the upstream for a state and
 * an auth URL; the operator opens that URL, signs in, and the gateway polls
 * until the token arrives and the account has been added to the pool.
 */
export function AddAccountModal({ onClose }: { onClose: () => void }) {
  const qc = useQueryClient()
  const settings = useQuery({ queryKey: ['settings'], queryFn: () => get<SettingsView>('/api/v2/settings'), retry: false })
  const customChannels = settings.data?.custom_channels ?? []
  const [realm, setRealm] = useState<Realm>('intl')
  const [platform, setPlatform] = useState('CLI')
  const isCustom = !isBuiltInRealm(realm)
  const activeCustom = customChannels.find((c) => c.id === realm)
  const [customURL, setCustomURL] = useState('')
  const [customKey, setCustomKey] = useState('')
  const [customName, setCustomName] = useState('')
  const [customInflight, setCustomInflight] = useState<number>(0)
  const [customNote, setCustomNote] = useState('')
  const addCustomAccount = useMutation({
    mutationFn: () =>
      post<{ ok: boolean; uid: string; nickname?: string; base_url?: string }>(
        `/api/v2/custom-channels/${realm}/accounts/add`,
        {
          url: customURL.trim() || activeCustom?.default_base_url || '',
          key: customKey.trim(),
          name: customName.trim(),
          max_inflight: customInflight,
          note: customNote.trim(),
        },
      ),
    onSuccess: () => {
      setCustomKey('')
      void qc.invalidateQueries({ queryKey: ['accounts'] })
      void qc.invalidateQueries({ queryKey: ['accounts-summary'] })
    },
  })
  const start = useMutation({
    mutationFn: async () => {
      if (realm === 'raccoon') {
        // The raccoon sign-in has its own endpoint pair: the authorize page is
        // not the WorkBuddy one and the callback is a custom scheme.
        const res = await post<LoginStart>('/api/v2/raccoon/login/start', {})
        return { ...res, realm, platform }
      }
      if (realm === 'google-ai-plan') {
        return post<LoginStart>('/api/v2/google-ai-plan/login/start', {})
      }
      if (realm === 'mistral-vibe') return post<LoginStart>('/api/v2/mistral-vibe/login/start', {})
      return post<LoginStart>('/api/v2/accounts/login/start', { realm, platform })
    },
  })
  const state = start.data?.state ?? ''
  const attemptRealm = start.data?.realm ?? realm
  const poll = useQuery({
    queryKey: ['login-poll', state],
    enabled: !!state,
    queryFn: () =>
      get<LoginPoll>(
        (attemptRealm === 'raccoon'
          ? '/api/v2/raccoon/login/poll?state='
          : attemptRealm === 'google-ai-plan' || attemptRealm === 'mistral-vibe'
            ? `/api/v2/${attemptRealm}/login/poll?state=`
            : '/api/v2/accounts/login/poll?state=') +
          encodeURIComponent(state),
      ),
    refetchInterval: (q) => (q.state.data && q.state.data.status !== 'pending' ? false : 2000),
    gcTime: 0,
  })
  const status = poll.data?.status
  const [callbackURL, setCallbackURL] = useState('')
  const complete = useMutation({
    mutationFn: () =>
      post<{ ok: boolean; uid: string; nickname?: string }>(
        attemptRealm === 'raccoon'
          ? '/api/v2/raccoon/login/complete'
          : attemptRealm === 'google-ai-plan'
            ? '/api/v2/google-ai-plan/login/complete'
            : '/api/v2/codearts/login/complete',
        attemptRealm === 'raccoon' || attemptRealm === 'google-ai-plan'
          ? { state, url: callbackURL }
          : { attempt: state, url: callbackURL },
      ),
    onSuccess: () => {
      setCallbackURL('')
      void qc.invalidateQueries({ queryKey: ['login-poll', state] })
      void qc.invalidateQueries({ queryKey: ['accounts'] })
    },
  })
  // Pasting the official client's auth.json (or a bare token) works from any
  // deployment, including one behind a domain name.
  // mistral has no login flow at all: an API key is the whole credential, and
  // the operator picks which monthly allowance it should spend.
  const [mistralKey, setMistralKey] = useState('')
  const [mistralScope, setMistralScope] = useState<'vibe' | 'studio' | ''>('')
  const [mistralName, setMistralName] = useState('')
  const importMistral = useMutation({
    mutationFn: () =>
      post<{ ok: boolean; uid: string; nickname?: string; scope?: string; face_usd?: number }>(
        `/api/v2/${realm}/accounts/import`,
        {
          key: mistralKey.trim(),
          scope: mistralScope,
          name: mistralName.trim(),
        },
      ),
    onSuccess: () => {
      setMistralKey('')
      void qc.invalidateQueries({ queryKey: ['accounts'] })
      void qc.invalidateQueries({ queryKey: ['accounts-summary'] })
      void qc.invalidateQueries({ queryKey: ['models', realm] })
    },
  })
  const [tokenText, setTokenText] = useState('')
  const importToken = useMutation({
    mutationFn: () =>
      post<{ ok: boolean; uid: string; nickname?: string; iam?: boolean }>(
        '/api/v2/raccoon/accounts/import',
        { token: tokenText.trim() },
      ),
    onSuccess: () => {
      setTokenText('')
      void qc.invalidateQueries({ queryKey: ['accounts'] })
      void qc.invalidateQueries({ queryKey: ['accounts-summary'] })
    },
  })

  useEffect(() => {
    if (status === 'ok') {
      qc.invalidateQueries({ queryKey: ['accounts'] })
      qc.invalidateQueries({ queryKey: ['accounts-summary'] })
    }
  }, [status, qc])

  const cancel = useMutation({
    mutationFn: () =>
      post(
        attemptRealm === 'raccoon'
          ? '/api/v2/raccoon/login/cancel'
          : attemptRealm === 'google-ai-plan' || attemptRealm === 'mistral-vibe'
            ? `/api/v2/${attemptRealm}/login/cancel`
            : '/api/v2/accounts/login/cancel',
        { state },
      ),
  })
  const close = () => {
    if (state && status !== 'ok') cancel.mutate()
    onClose()
  }

  return (
    <Modal title="添加账号" onCancel={close} wide>
      <Space direction="vertical" size={12} style={{ width: '100%' }}>
        {!state && (
          <>
            <Typography.Paragraph type="secondary" style={{ margin: 0 }}>
              {realm === 'codearts'
                ? '用华为云账号完成登录后，网关会自动领取 STS 凭据、写入账号，并拉取一次模型目录。'
                : realm === 'raccoon'
                  ? '小浣熊走网页授权或粘贴登录态。登录成功后网关会拉一次模型目录，并顺带领取新手奖励。'
                  : realm === 'mistral'
                    ? 'Mistral 没有登录流程：直接粘贴 API Key，并选择这把 Key 花哪一份月度额度。'
                    : realm === 'mistral-vibe'
                      ? '登录并选择工作区，或粘贴 Vibe 密钥。开启自动降级时，后台会验证 Studio 直连权限（最多生成 1 个 token），通过后自动关联账号。'
                    : realm === 'google-ai-plan'
                      ? '使用 Google AI Ultra 订阅的 OAuth（PKCE + DPoP，与 OpenCode 指纹一致）登录。本机部署自动回调，远程部署粘贴跳转后的 127.0.0.1 地址即可。'
                      : isCustom
                      ? '自定义渠道使用 Base URL + API Key 添加账号；如需批量导入 URL----KEY 文本请使用「导入」按钮。'
                      : '用浏览器完成 WorkBuddy 登录后，账号会自动写进网关。国内版首次登录会顺带签到一次。'}
            </Typography.Paragraph>
            <div>
              <Typography.Text type="secondary">渠道</Typography.Text>
              <div style={{ marginTop: 4 }}>
                <Select
                  style={{ width: '100%' }}
                  value={realm}
                  onChange={(v) => {
                    setRealm(v as Realm)
                    const ch = customChannels.find((c) => c.id === v)
                    setCustomURL(ch?.default_base_url ?? '')
                  }}
                  options={buildRealmOptions(customChannels)}
                />
              </div>
            </div>
            {isCustom && (
              <Space direction="vertical" size={10} style={{ width: '100%' }}>
                <div>
                  <Typography.Text type="secondary">Base URL（自动拼接 /v1）</Typography.Text>
                  <Input
                    className="mono"
                    placeholder={activeCustom?.default_base_url || 'https://zako.abq.asia'}
                    value={customURL}
                    onChange={(e) => setCustomURL(e.target.value)}
                  />
                </div>
                <div>
                  <Typography.Text type="secondary">API Key</Typography.Text>
                  <Input.Password
                    className="mono"
                    placeholder="sk-..."
                    value={customKey}
                    onChange={(e) => setCustomKey(e.target.value)}
                    autoComplete="off"
                  />
                </div>
                <Space style={{ width: '100%' }} wrap>
                  <div style={{ width: 200 }}>
                    <Typography.Text type="secondary">显示名称（可选）</Typography.Text>
                    <Input value={customName} onChange={(e) => setCustomName(e.target.value)} placeholder="留空自动生成" />
                  </div>
                  <div style={{ width: 180 }}>
                    <Typography.Text type="secondary">单账号并发（0 = 继承渠道）</Typography.Text>
                    <InputNumber
                      min={0}
                      max={10000}
                      style={{ width: '100%' }}
                      value={customInflight}
                      onChange={(v) => setCustomInflight(v ?? 0)}
                    />
                  </div>
                  <div style={{ flex: 1, minWidth: 160 }}>
                    <Typography.Text type="secondary">备注（可选）</Typography.Text>
                    <Input value={customNote} onChange={(e) => setCustomNote(e.target.value)} />
                  </div>
                </Space>
                <Space wrap>
                  <Button
                    size="small"
                    type="primary"
                    disabled={!customKey.trim() || (!customURL.trim() && !activeCustom?.default_base_url)}
                    loading={addCustomAccount.isPending}
                    onClick={() => addCustomAccount.mutate()}
                  >
                    添加自定义渠道账号
                  </Button>
                  {addCustomAccount.data && (
                    <Typography.Text type="success">
                      已添加：{addCustomAccount.data.nickname || addCustomAccount.data.uid}
                    </Typography.Text>
                  )}
                  {addCustomAccount.error && (
                    <Typography.Text type="danger">{(addCustomAccount.error as Error).message}</Typography.Text>
                  )}
                </Space>
              </Space>
            )}
            {realm === 'mistral-vibe' && (
              <Space wrap>
                <Input.Password
                  autoComplete="off"
                  placeholder="Mistral Vibe key"
                  value={mistralKey}
                  onChange={(e) => setMistralKey(e.target.value)}
                />
                <Button disabled={!mistralKey.trim()} loading={importMistral.isPending} onClick={() => importMistral.mutate()}>
                  导入密钥
                </Button>
                {importMistral.isError && <Typography.Text type="danger">{importMistral.error.message}</Typography.Text>}
                {importMistral.isSuccess && <Typography.Text type="success">已添加</Typography.Text>}
              </Space>
            )}
            {realm === 'mistral' && (
              <div>
                <Typography.Text type="secondary">
                  粘贴 Mistral API Key（<span className="mono">mstrl_…</span>）
                </Typography.Text>
                <Input.Password
                  className="mono"
                  placeholder="mstrl_..."
                  value={mistralKey}
                  onChange={(e) => setMistralKey(e.target.value)}
                  autoComplete="off"
                />
                <div style={{ marginTop: 10 }}>
                  <Typography.Text type="secondary">这份 Key 花哪一份月度额度</Typography.Text>
                  <div style={{ marginTop: 4 }}>
                    <Segmented
                      value={mistralScope}
                      onChange={(v) => setMistralScope(v as 'vibe' | 'studio' | '')}
                      options={[
                        { value: '', label: '自动判断' },
                        { value: 'vibe', label: 'Vibe $300' },
                        { value: 'studio', label: '直连 $30' },
                      ]}
                    />
                  </div>
                </div>
                <Typography.Paragraph type="secondary" style={{ margin: '6px 0 0', fontSize: 12 }}>
                  两个额度都在月初刷新。选「自动判断」时网关按 Key 推断；填错也能在账号详情里改。
                  Vibe 额度用完后，网关优先用直连额度继续服务，两边都为空才把账号冷却到月初。
                </Typography.Paragraph>
                <div style={{ marginTop: 10 }}>
                  <Typography.Text type="secondary">备注名（可留空）</Typography.Text>
                  <Input
                    placeholder="例如 work-vibe / personal-api"
                    value={mistralName}
                    onChange={(e) => setMistralName(e.target.value)}
                  />
                </div>
                <Space style={{ marginTop: 8 }} wrap>
                  <Button
                    size="small"
                    type="primary"
                    disabled={!mistralKey.trim()}
                    loading={importMistral.isPending}
                    onClick={() => importMistral.mutate()}
                  >
                    用这个 Key 添加
                  </Button>
                  {importMistral.data && (
                    <Typography.Text type="success">
                      已添加：{importMistral.data.nickname || importMistral.data.uid} ·{' '}
                      {importMistral.data.scope === 'vibe' ? 'Vibe $300' : '直连 $30'}
                    </Typography.Text>
                  )}
                  {importMistral.error && (
                    <Typography.Text type="danger">{(importMistral.error as Error).message}</Typography.Text>
                  )}
                </Space>
              </div>
            )}
            {realm === 'raccoon' && (
              <div>
                <Typography.Text type="secondary">
                  粘贴小浣熊客户端登录态（<span className="mono">auth.json</span> 内容或裸 accessToken）
                </Typography.Text>
                <Input.TextArea
                  className="mono"
                  autoSize={{ minRows: 3, maxRows: 8 }}
                  placeholder='{"access_token":"eyJ…","refresh_token":"…"} 或直接粘 eyJ…'
                  value={tokenText}
                  onChange={(e) => setTokenText(e.target.value)}
                />
                <Space style={{ marginTop: 8 }}>
                  <Button
                    size="small"
                    disabled={!tokenText.trim()}
                    loading={importToken.isPending}
                    onClick={() => importToken.mutate()}
                  >
                    用这个登录态添加
                  </Button>
                  {importToken.data && (
                    <Typography.Text type="success">已添加：{importToken.data.uid}</Typography.Text>
                  )}
                  {importToken.error && (
                    <Typography.Text type="danger">{(importToken.error as Error).message}</Typography.Text>
                  )}
                </Space>
              </div>
            )}
            {realm !== 'codearts' && realm !== 'raccoon' && realm !== 'mistral' && realm !== 'mistral-vibe' && realm !== 'google-ai-plan' && !isCustom && (
              <div>
                <Typography.Text type="secondary">登录身份</Typography.Text>
                <Select
                  style={{ width: '100%' }}
                  value={platform}
                  onChange={setPlatform}
                  options={[
                    { value: 'CLI', label: 'CLI（默认）' },
                    { value: 'VSCode', label: 'VSCode 扩展' },
                  ]}
                />
              </div>
            )}
            {start.isError && <Alert type="error" showIcon message={String(start.error)} />}
            <Space style={{ width: '100%', justifyContent: 'flex-end' }}>
              <Button onClick={onClose}>{realm === 'mistral' || isCustom ? '关闭' : '取消'}</Button>
              {realm !== 'mistral' && !isCustom && (
                <Button type="primary" loading={start.isPending} onClick={() => start.mutate()}>
                  开始登录
                </Button>
              )}
            </Space>
          </>
        )}

        {state && (
          <>
            {status === 'ok' ? (
              <Alert
                type="success"
                showIcon
                message={`登录成功：${poll.data?.nickname || poll.data?.uid || ''}`}
                description={poll.data?.uid && <span className="mono">{poll.data.uid}</span>}
              />
            ) : (
              <>
                <div>
                  <Typography.Text type="secondary">在浏览器里打开下面的链接并完成登录</Typography.Text>
                  <Input.TextArea className="mono" readOnly autoSize={{ minRows: 1, maxRows: 3 }} value={start.data?.authUrl ?? ''} />
                </div>
                <Space wrap>
                  <Button type="primary" size="small" href={start.data?.authUrl} target="_blank">
                    打开登录页
                  </Button>
                  {start.data?.authUrl && <CopyButton text={start.data.authUrl} label="复制链接" />}
                  <Typography.Text type="secondary">
                    {status === 'expired'
                      ? '登录窗口已过期，请重新开始。'
                      : status === 'error'
                        ? poll.data?.message || '登录失败'
                        : poll.data?.message || '等待浏览器完成登录…'}
                  </Typography.Text>
                </Space>
                {status !== 'expired' && status !== 'error' && (
                  <Typography.Text type="secondary">登录完成后这里会自动跳转，不需要刷新页面。</Typography.Text>
                )}
                {realm === 'codearts' && (
                  <div>
                    <Typography.Text type="secondary">
                      部署在服务器上时，浏览器打不开 127.0.0.1 的回调地址。把登录后浏览器地址栏那一行
                      （<span className="mono">…/oauth/callback?code=…</span>）粘到这里即可完成登录。
                    </Typography.Text>
                    <Input.TextArea
                      className="mono"
                      autoSize={{ minRows: 2, maxRows: 4 }}
                      placeholder="http://127.0.0.1:52917/oauth/callback?code=…&state=…"
                      value={callbackURL}
                      onChange={(e) => setCallbackURL(e.target.value)}
                    />
                    <Space style={{ marginTop: 8 }}>
                      <Button
                        size="small"
                        disabled={!callbackURL.trim()}
                        loading={complete.isPending}
                        onClick={() => complete.mutate()}
                      >
                        用这个地址完成登录
                      </Button>
                      {complete.data && <Typography.Text type="success">已登录：{complete.data.uid}</Typography.Text>}
                      {complete.error && (
                        <Typography.Text type="danger">{(complete.error as Error).message}</Typography.Text>
                      )}
                    </Space>
                  </div>
                )}
                {realm === 'google-ai-plan' && (
                  <div>
                    {start.data?.notice && (
                      <Alert type="info" showIcon message={start.data.notice} style={{ marginBottom: 8 }} />
                    )}
                    <Typography.Text type="secondary">
                      部署在远程服务器时，浏览器完成 Google 授权后跳到 127.0.0.1 打不开属正常。把地址栏整条回调链接
                      （<span className="mono">http://127.0.0.1:…/oauth2callback?state=…&amp;code=…</span>）粘到这里即可完成登录。
                    </Typography.Text>
                    <Input.TextArea
                      className="mono"
                      autoSize={{ minRows: 2, maxRows: 4 }}
                      placeholder="http://127.0.0.1:52917/oauth2callback?state=…&code=…"
                      value={callbackURL}
                      onChange={(e) => setCallbackURL(e.target.value)}
                    />
                    <Space style={{ marginTop: 8 }}>
                      <Button
                        size="small"
                        type="primary"
                        disabled={!callbackURL.trim()}
                        loading={complete.isPending}
                        onClick={() => complete.mutate()}
                      >
                        用这个地址完成登录
                      </Button>
                      {complete.data && <Typography.Text type="success">已登录：{complete.data.nickname || complete.data.uid}</Typography.Text>}
                      {complete.error && (
                        <Typography.Text type="danger">{(complete.error as Error).message}</Typography.Text>
                      )}
                    </Space>
                  </div>
                )}
                {realm === 'raccoon' && (
                  <div>
                    <Typography.Text type="secondary">
                      {start.data?.mode === 'web'
                        ? `在打开的页面里完成登录，浏览器会带着授权码回到 ${start.data.callback ?? '面板'}。`
                        : '登录成功后浏览器会跳到 office-raccoon://… 地址（服务器部署时这一跳打不开属正常）。'}{' '}
                      回不到面板也没关系：把地址栏整条链接（或只粘授权码）放进下面这一栏，一样能完成登录。
                    </Typography.Text>
                    <Input.TextArea
                      className="mono"
                      autoSize={{ minRows: 2, maxRows: 4 }}
                      placeholder="office-raccoon://auth/callback?code=…&state=…　或　http://127.0.0.1:8788/api/v2/raccoon/login/callback?code=…&state=…　或直接粘授权码"
                      value={callbackURL}
                      onChange={(e) => setCallbackURL(e.target.value)}
                    />
                    <Space style={{ marginTop: 8 }} wrap>
                      <Button
                        size="small"
                        type="primary"
                        disabled={!callbackURL.trim()}
                        loading={complete.isPending}
                        onClick={() => complete.mutate()}
                      >
                        用这个回调完成登录
                      </Button>
                      {start.data?.callback && <CopyButton text={start.data.callback} label="复制回调地址" />}
                      {complete.data && (
                        <Typography.Text type="success">已登录：{complete.data.uid}</Typography.Text>
                      )}
                      {complete.error && (
                        <Typography.Text type="danger">{(complete.error as Error).message}</Typography.Text>
                      )}
                    </Space>
                  </div>
                )}
              </>
            )}
            <Space style={{ width: '100%', justifyContent: 'flex-end' }}>
              <Button onClick={close}>{status === 'ok' ? '完成' : '取消'}</Button>
            </Space>
          </>
        )}
      </Space>
    </Modal>
  )
}
