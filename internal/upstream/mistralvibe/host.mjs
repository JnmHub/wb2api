// Host for magpie-community/plugins@425b12bda4e549a400c5ad72b30c1c36724ba925.
import http from 'node:http'
import { Readable } from 'node:stream'
import { pipeline } from 'node:stream/promises'
import { randomUUID } from 'node:crypto'
import { handle, principalOf, MistralVibePlugin } from './plugin/index.mjs'
import { readUsage } from './plugin/usage.mjs'
import { startSignIn } from './plugin/signin.mjs'
import { chatBody, chatStream, validateImages } from './openai.mjs'

const secret = randomUUID()
const attempts = new Map()
const accounts = new Map()
async function pluginFor(key) {
  const id = principalOf(key)
  if (!accounts.has(id)) accounts.set(id, await import(`./plugin/index.mjs?account=${id}`))
  return accounts.get(id)
}
process.once('exit', () => { for (const plugin of accounts.values()) plugin.closeBridge() })

function cancelLogin(state) {
  attempts.get(state)?.controller.abort()
  attempts.delete(state)
}
let installing
async function ensureCLI() {
  const { auth } = await MistralVibePlugin()
  if (await auth.cli.installed()) return
  installing ??= auth.cli.install().finally(() => { installing = undefined })
  await installing
}
const server = http.createServer(async (req, res) => {
  if (req.method !== 'POST' || req.headers.authorization !== `Bearer ${secret}`) {
    res.writeHead(403).end(); return
  }
  const abort = new AbortController()
  res.on('close', () => abort.abort())
  const json = (value) => res.writeHead(200, { 'Content-Type': 'application/json' }).end(JSON.stringify(value))
  try {
    const chunks = []
    for await (const chunk of req) chunks.push(chunk)
    const body = JSON.parse(Buffer.concat(chunks).toString('utf8'))
    const key = req.headers['x-vibe-key'] || ''
    switch (req.url) {
    case '/install': await ensureCLI(); return json({ok:true})
    case '/prewarm': {
      await ensureCLI()
      if (abort.signal.aborted) return
      const plugin = await pluginFor(key)
      return json({ready:await plugin.prewarm(key)})
    }
    case '/start': {
      await ensureCLI()
      const controller = new AbortController()
      const login = await startSignIn({signal:controller.signal})
      if (abort.signal.aborted) return
      const state = randomUUID()
      const attempt = {controller, result:{status:'pending'}}
      attempts.set(state, attempt)
      const timer = setTimeout(() => cancelLogin(state), 35*60_000); timer.unref()
      login.wait().then(key => { attempt.result = {status:'ok', key} }, error => {
        attempt.result = {status:'error', message:error.message}
      })
      return json({state, authUrl:login.url, realm:'mistral-vibe', platform:'ACP'})
    }
    case '/poll': return json(attempts.get(body.state)?.result || {status:'expired'})
    case '/cancel': cancelLogin(body.state); return json({ok:true})
    case '/models': {
      const plugin = await pluginFor(key)
      return json(Object.values(await plugin.listModels(key, {signal:abort.signal, refresh:body?.refresh === true})))
    }
    case '/usage': return json(await readUsage(key, {signal:AbortSignal.any([abort.signal, AbortSignal.timeout(35_000)])}))
    case '/messages': case '/count_tokens': case '/chat': break
    default: res.writeHead(404).end(); return
    }
    const chat = req.url === '/chat'
    let payload
    try {
      payload = chat ? chatBody(body) : body
      if (req.url !== '/count_tokens') validateImages(payload.messages)
    } catch (error) {
      res.writeHead(400, {'Content-Type':'application/json', 'X-Should-Retry':'false'})
      return res.end(JSON.stringify({type:'error', error:{type:'invalid_request_error', message:error.message}}))
    }
    const url = 'vibe://local/v1/messages' + (req.url === '/count_tokens' ? '/count_tokens' : '')
    // Restored accounts can receive traffic while the startup install runs.
    if (req.url !== '/count_tokens' && key) await ensureCLI()
    if (abort.signal.aborted) return
    const serve = req.url === '/count_tokens' ? handle : (await pluginFor(key)).handle
    const answer = await serve(url, {body:JSON.stringify(payload), headers:req.headers, signal:abort.signal}, key)
    res.writeHead(answer.status, Object.fromEntries(answer.headers))
    res.flushHeaders()
    await pipeline(chat && answer.ok ? Readable.from(chatStream(answer, payload.model)) : Readable.fromWeb(answer.body), res)
  } catch (e) {
    if (!res.headersSent) res.writeHead(502, {'Content-Type':'application/json'}).end(JSON.stringify({error:{message:String(e.message || e)}}))
    else res.destroy()
  }
})
server.listen(0, '127.0.0.1', () => console.log(JSON.stringify({port:server.address().port, secret})))
process.stdin.resume()
process.stdin.on('end', () => process.exit(0))
