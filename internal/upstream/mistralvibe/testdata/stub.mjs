import { createInterface } from 'node:readline'
import { appendFileSync } from 'node:fs'

for await (const line of createInterface({ input: process.stdin })) {
  const { id, method } = JSON.parse(line)
  appendFileSync(process.env.ACP_TEST_LOG, `${method}\n`)
  const result = method === 'session/new' ? { sessionId: 'empty' }
    : method === 'session/prompt' ? { stopReason: 'end_turn' } : {}
  console.log(JSON.stringify({ jsonrpc: '2.0', id, result }))
}
