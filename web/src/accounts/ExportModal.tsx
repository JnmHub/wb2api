import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Button, Select, Space, Typography } from 'antd'
import { get, type SettingsView } from '../api'
import { Modal, Toggle } from '../components/Modal'
import { buildRealmOptions } from '../format'

/** Download the accounts as the gateway's own JSON export. */
export function ExportModal({ onClose, uids = [] }: { onClose: () => void; uids?: string[] }) {
  const settings = useQuery({ queryKey: ['settings'], queryFn: () => get<SettingsView>('/api/v2/settings'), retry: false })
  const [realm, setRealm] = useState('')
  const [secrets, setSecrets] = useState(true)
  const p = new URLSearchParams()
  if (realm && !uids.length) p.set('realm', realm)
  if (!secrets) p.set('secrets', '0')
  if (uids.length) p.set('uids', uids.join(','))
  const url = '/api/v2/accounts/export?' + p
  return (
    <Modal title="导出账号" onCancel={onClose}>
      <Space direction="vertical" size={12} style={{ width: '100%' }}>
        <Typography.Paragraph type="secondary" style={{ margin: 0 }}>
          {uids.length
            ? `导出选中的 ${uids.length} 个账号。区域筛选只对“全部账号”生效。`
            : '导出成 JSON 文件，可以再导入到本网关。旧版 Python 网关仅支持 WorkBuddy 账号。'}
        </Typography.Paragraph>
        <div>
          <Typography.Text type="secondary">区域 / 渠道</Typography.Text>
          <div style={{ marginTop: 4 }}>
            <Select
              style={{ width: '100%' }}
              value={realm}
              onChange={(v) => setRealm(String(v))}
              disabled={uids.length > 0}
              options={[{ value: '', label: '全部渠道' }, ...buildRealmOptions(settings.data?.custom_channels)]}
            />
          </div>
        </div>
        <Toggle
          label="包含 Token 等凭据"
          hint="关掉后导出的是脱敏副本：可以看账号清单，不能直接导入使用。"
          checked={secrets}
          onChange={setSecrets}
        />
        <Space style={{ width: '100%', justifyContent: 'flex-end' }}>
          <Button onClick={onClose}>取消</Button>
          <Button type="primary" href={url} download onClick={onClose}>
            下载
          </Button>
        </Space>
      </Space>
    </Modal>
  )
}
