import { createServer } from 'node:http'
import { timingSafeEqual } from 'node:crypto'
import { pathToFileURL } from 'node:url'

const origin = 'https://connectors.api.openai.com'
const signatureNames = ['webhook-id', 'webhook-timestamp', 'webhook-signature', 'x-mcp-subscription-id']

// 只接受指定账号服务签好的请求，固定目的域名，禁止重定向。
export function deliveryServer({ DELIVERY_TOKEN }, send = fetch) {
  if (!/^[0-9a-f]{64}$/.test(DELIVERY_TOKEN)) {
    throw Error('missing credentials')
  }
  const token = Buffer.from('Bearer ' + DELIVERY_TOKEN)
  return createServer({ requestTimeout: 10000, headersTimeout: 5000 }, async (req, res) => {
    const finish = (status, result) => {
      res.writeHead(status, { 'cache-control': 'no-store', 'content-type': 'application/json' })
      res.end(result && JSON.stringify(result))
    }
    if (req.method === 'GET' && req.url === '/health') return finish(200, { ok: true })
    if (req.method !== 'POST' || req.url !== '/deliver') return finish(404)
    const auth = Buffer.from(req.headers.authorization ?? '')
    if (auth.length !== token.length || !timingSafeEqual(token, auth)) return finish(401)
    let body
    let event
    try {
      let size = 0
      const chunks = []
      for await (const chunk of req) {
        size += chunk.length
        if (size > 2048) return finish(413)
        chunks.push(chunk)
      }
      body = Buffer.concat(chunks)
      event = JSON.parse(body)
    } catch {
      return finish(400)
    }
    const verify = event?.type === 'verification'
    if (verify) {
      if (
        typeof event.challenge !== 'string' ||
        !/^[A-Za-z0-9_-]{16,128}$/.test(event.challenge) ||
        Object.keys(event).length !== 2
      )
        return finish(400)
    } else if (
      event?.name !== 'message.received' ||
      typeof event?.data?.user_id !== 'string' ||
      !/^[0-9a-f]{24}$/.test(event.data.user_id) ||
      !Number.isSafeInteger(event.data.last_message_ms) ||
      Object.keys(event.data).length !== 2 ||
      typeof event.eventId !== 'string' ||
      !/^evt_[a-f0-9]{64}$/.test(event.eventId) ||
      event.cursor !== null ||
      Object.keys(event).length !== 5 ||
      typeof event.timestamp !== 'string' ||
      Date.parse(event.timestamp) !== event.data.last_message_ms
    )
      return finish(403)
    const url = req.headers['x-mcp-callback'] ?? ''
    if (!url.startsWith(origin + '/') || url.length > 3072 || url.includes('#')) return finish(400)
    const headers = { 'content-type': 'application/json' }
    for (const name of signatureNames) {
      if (!req.headers[name]) return finish(400)
      headers[name] = req.headers[name]
    }
    const stamp = headers['webhook-timestamp']
    if (!/^\d+$/.test(stamp) || Math.abs(Date.now() / 1000 - Number(stamp)) > 180) return finish(400)
    if (!/^sub_[0-9a-f]{64}$/.test(headers['x-mcp-subscription-id'])) return finish(400)
    if (!/^v1,[A-Za-z0-9+/]{43}=( v1,[A-Za-z0-9+/]{43}=)?$/.test(headers['webhook-signature']))
      return finish(400)
    if (verify && !/^verify_[A-Za-z0-9_-]{16,128}$/.test(headers['webhook-id'])) return finish(400)
    if (!verify && headers['webhook-id'] !== event.eventId) return finish(400)
    try {
      const r = await send(url, {
        method: 'POST',
        headers,
        body,
        redirect: 'manual',
        signal: AbortSignal.timeout(7000),
      })
      console.info(
        JSON.stringify({
          operation: verify ? 'verify' : 'event',
          status: r.status,
          json: r.headers.get('content-type')?.includes('json'),
        }),
      )
      if (r.status >= 300 && r.status < 400) return finish(502)
      if (!verify || !r.ok) {
        await r.body?.cancel()
        return finish(r.status)
      }
      const echo = await r.json()
      if (typeof echo?.challenge !== 'string') return finish(502)
      return finish(200, { challenge: echo.challenge })
    } catch {
      return finish(502)
    }
  })
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  deliveryServer(process.env).listen(8080, '0.0.0.0')
}
