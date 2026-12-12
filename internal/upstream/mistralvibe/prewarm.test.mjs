import { test } from 'node:test'
import assert from 'node:assert/strict'
import { mkdtempSync, readFileSync, rmSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { Bridge } from './plugin/relay.mjs'

test('ACP spare opens once without sending a prompt and respects the last busy slot', async t => {
  const home = mkdtempSync(join(tmpdir(), 'wb-acp-'))
  const log = join(home, 'calls')
  const bridge = new Bridge({
    findAcp: () => fileURLToPath(new URL('./testdata/stub.mjs', import.meta.url)),
    vibeHome: home, extraEnv: { ACP_TEST_LOG: log }, maxProcs: 1,
  })
  t.after(() => { bridge.close(); rmSync(home, { recursive: true, force: true }) })
  const calls = () => readFileSync(log, 'utf8').trim().split('\n')
  const apiKey = 'test'
  assert.equal(await bridge.prewarm(apiKey), true)
  assert.equal(await bridge.prewarm(apiKey), true)
  assert.deepEqual(calls(), ['initialize', 'session/new'])
  const body = { messages: [{ role: 'user', content: 'hello' }] }
  const first = bridge.handle(body, { apiKey })
  const busy = await bridge.handle(body, { apiKey, scope: 'other' })
  assert.equal(busy.status, 503)
  assert.equal(busy.headers.get('retry-after'), '2')
  assert.equal((await first).status, 200)
  assert.deepEqual(calls(), ['initialize', 'session/new', 'session/prompt'])
  const withTools = await bridge.handle({ ...body, tools: [{ name: 'lookup' }] }, { apiKey })
  assert.equal(withTools.status, 200)
  assert.deepEqual(calls().slice(3), ['initialize', 'session/new', 'session/prompt'])
  bridge.reap(Date.now() + bridge.keepMs + 1)
  assert.equal(bridge.convs.size, 0)
  assert.equal(await bridge.prewarm(apiKey), true)
  bridge.reap(Date.now() + bridge.idleMs + 1)
  assert.equal(bridge.spare, null)
})
