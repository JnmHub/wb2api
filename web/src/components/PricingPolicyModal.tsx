import { useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Alert, Button, Col, Input, InputNumber, Modal, Row, Segmented, Space, Typography } from 'antd'
import { post, type PricingPolicy, type PricingStatus } from '../api'

export interface PricingPolicyTarget {
  model: string
  current?: { in?: number; out?: number; cached?: number; cache_write?: number }
  policy?: PricingPolicy
}

/**
 * Shared modal to customize per-model pricing (direct USD/1M token rates,
 * OpenRouter ID mapping, ignore, or reset to auto).
 */
export function PricingPolicyModal(props: { target: PricingPolicyTarget; onClose: () => void }) {
  const { target, onClose } = props
  const qc = useQueryClient()
  const initMode =
    target.policy?.mode === 'ignore'
      ? 'ignore'
      : target.policy?.mode === 'manual' && target.policy?.or_id && target.policy?.input == null && target.policy?.output == null
        ? 'or_id'
        : 'manual'
  const [mode, setMode] = useState<'manual' | 'or_id' | 'ignore'>(initMode)
  const [inputPrice, setInputPrice] = useState<number | null>(
    target.policy?.input ?? target.current?.in ?? null,
  )
  const [outputPrice, setOutputPrice] = useState<number | null>(
    target.policy?.output ?? target.current?.out ?? null,
  )
  const [cacheRead, setCacheRead] = useState<number | null>(
    target.policy?.cache_read ?? target.current?.cached ?? null,
  )
  const [cacheWrite, setCacheWrite] = useState<number | null>(
    target.policy?.cache_write ?? target.current?.cache_write ?? null,
  )
  const [orId, setOrId] = useState(target.policy?.or_id ?? '')
  const [note, setNote] = useState(target.policy?.note ?? '')

  const invalidate = () => {
    void qc.invalidateQueries({ queryKey: ['pricing'] })
    void qc.invalidateQueries({ queryKey: ['pricing-cost'] })
    void qc.invalidateQueries({ queryKey: ['models'] })
  }

  const save = useMutation({
    mutationFn: () => {
      if (mode === 'ignore') {
        return post<PricingStatus>('/api/v2/pricing/policy', { model: target.model, mode: 'ignore', note: note.trim() })
      }
      if (mode === 'or_id') {
        return post<PricingStatus>('/api/v2/pricing/policy', {
          model: target.model,
          mode: 'manual',
          or_id: orId.trim(),
          note: note.trim(),
        })
      }
      return post<PricingStatus>('/api/v2/pricing/policy', {
        model: target.model,
        mode: 'manual',
        input: inputPrice ?? 0,
        output: outputPrice ?? 0,
        ...(cacheRead != null ? { cache_read: cacheRead } : {}),
        ...(cacheWrite != null ? { cache_write: cacheWrite } : {}),
        note: note.trim(),
      })
    },
    onSuccess: () => {
      invalidate()
      onClose()
    },
  })

  const reset = useMutation({
    mutationFn: () => post<PricingStatus>('/api/v2/pricing/policy', { model: target.model, mode: '' }),
    onSuccess: () => {
      invalidate()
      onClose()
    },
  })

  const canSave =
    mode === 'ignore' ||
    (mode === 'or_id' && orId.trim().length > 0) ||
    (mode === 'manual' && (inputPrice != null || outputPrice != null))

  return (
    <Modal
      title={
        <span>
          修改模型定价：<span className="mono">{target.model}</span>
        </span>
      }
      open
      onCancel={onClose}
      footer={[
        target.policy && (
          <Button key="reset" loading={reset.isPending} onClick={() => reset.mutate()}>
            恢复自动定价
          </Button>
        ),
        <Button key="cancel" onClick={onClose}>
          取消
        </Button>,
        <Button key="save" type="primary" disabled={!canSave} loading={save.isPending} onClick={() => save.mutate()}>
          保存定价
        </Button>,
      ]}
    >
      <Space direction="vertical" size={12} style={{ width: '100%' }}>
        <Segmented
          block
          value={mode}
          onChange={(v) => setMode(v as typeof mode)}
          options={[
            { value: 'manual', label: '自定义单价 (USD/1M)' },
            { value: 'or_id', label: '映射 OpenRouter ID' },
            { value: 'ignore', label: '忽略计价' },
          ]}
        />
        {mode === 'manual' && (
          <>
            <Typography.Text type="secondary">
              单位为 <b>USD / 百万 tokens</b>（可填 0 表示免费）。缓存读取留空时默认与输入单价一致。
            </Typography.Text>
            <Row gutter={[12, 12]}>
              <Col span={12}>
                <Typography.Text type="secondary">输入单价 ($/1M)</Typography.Text>
                <InputNumber
                  min={0}
                  step={0.05}
                  style={{ width: '100%' }}
                  value={inputPrice}
                  onChange={(v) => setInputPrice(v)}
                  placeholder="例如 0.30"
                />
              </Col>
              <Col span={12}>
                <Typography.Text type="secondary">输出单价 ($/1M)</Typography.Text>
                <InputNumber
                  min={0}
                  step={0.05}
                  style={{ width: '100%' }}
                  value={outputPrice}
                  onChange={(v) => setOutputPrice(v)}
                  placeholder="例如 1.20"
                />
              </Col>
              <Col span={12}>
                <Typography.Text type="secondary">缓存读取 ($/1M，可选)</Typography.Text>
                <InputNumber
                  min={0}
                  step={0.01}
                  style={{ width: '100%' }}
                  value={cacheRead}
                  onChange={(v) => setCacheRead(v)}
                  placeholder="留空 = 同输入价"
                />
              </Col>
              <Col span={12}>
                <Typography.Text type="secondary">缓存写入 ($/1M，可选)</Typography.Text>
                <InputNumber
                  min={0}
                  step={0.01}
                  style={{ width: '100%' }}
                  value={cacheWrite}
                  onChange={(v) => setCacheWrite(v)}
                  placeholder="可选"
                />
              </Col>
            </Row>
          </>
        )}
        {mode === 'or_id' && (
          <div>
            <Typography.Text type="secondary">OpenRouter 模型 ID（如 z-ai/glm-5.3-flash）</Typography.Text>
            <Input
              className="mono"
              value={orId}
              onChange={(e) => setOrId(e.target.value)}
              placeholder="provider/model-id"
            />
          </div>
        )}
        {mode === 'ignore' && (
          <Typography.Text type="secondary">
            忽略计价后，该模型在用量成本估算中标记为未定价，不计入总等值成本。
          </Typography.Text>
        )}
        <div>
          <Typography.Text type="secondary">备注（可选）</Typography.Text>
          <Input value={note} onChange={(e) => setNote(e.target.value)} placeholder="例如：自定义中转站报价" />
        </div>
        {(save.isError || reset.isError) && (
          <Alert type="error" showIcon message={String(save.error || reset.error)} />
        )}
      </Space>
    </Modal>
  )
}
