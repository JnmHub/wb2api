import { createInterface } from 'node:readline'
import { appendFileSync, readFileSync } from 'node:fs'

for await (const line of createInterface({ input: process.stdin })) {
  const { id, method } = JSON.parse(line)
  appendFileSync(process.env.ACP_TEST_LOG, `${method}\n`)
  if (method === 'session/prompt' && process.env.ACP_TEST_LIMITS) {
    const n = readFileSync(process.env.ACP_TEST_LOG, 'utf8').split('session/prompt\n').length - 1
    if (process.env.ACP_TEST_LIMITS.split(',').includes(String(n))) {
      const error = { code: -31001, message: 'out of allowance', data: { reason: 'usage_limit' } }
      console.log(JSON.stringify({ jsonrpc: '2.0', id, error }))
      continue
    }
  }
  const result = method === 'session/new' ? { sessionId: 'empty' }
    : method === 'session/prompt' ? { stopReason: 'end_turn' } : {}
  console.log(JSON.stringify({ jsonrpc: '2.0', id, result }))
}
