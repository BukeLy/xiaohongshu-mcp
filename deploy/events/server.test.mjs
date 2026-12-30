import { test } from 'node:test'
import assert from 'node:assert/strict'
import { createHmac } from 'node:crypto'
import { once } from 'node:events'
import { deliveryServer } from './server.mjs'

test('只转发验证请求和私信事件元数据，不转发授权头', async (t) => {
  const cfg = { DELIVERY_TOKEN: 'a'.repeat(64) }
  const origin = 'https://connectors.api.openai.com/example'
  const ts = Math.floor(Date.now() / 1000)
  const signature = (id, msg) =>
    'v1,' +
    createHmac('sha256', Buffer.alloc(32, 2))
      .update(id + '.' + ts + '.')
      .update(msg)
      .digest('base64')
  const check = { type: 'verification', challenge: 'test-challenge-12345' }
  const now = Date.now()
  const event = {
    eventId: 'evt_' + 'e'.repeat(64),
    name: 'message.received',
    timestamp: new Date(now).toISOString(),
    cursor: null,
    data: { user_id: 'b'.repeat(24), last_message_ms: now },
  }
  const requests = []
  const server = deliveryServer(cfg, async (url, req) => {
    requests.push({ url, ...req })
    return requests.length === 1
      ? Response.json({ challenge: check.challenge })
      : new Response(null, { status: 204 })
  })
  server.listen(0, '127.0.0.1')
  await once(server, 'listening')
  t.after(() => server.close())
  async function post(msg, extra = {}) {
    let body = JSON.stringify(msg)
    const id = msg.eventId || 'verify_' + 'v'.repeat(26)
    return fetch('http://127.0.0.1:' + server.address().port + '/deliver', {
      method: 'POST',
      body,
      headers: {
        authorization: 'Bearer ' + cfg.DELIVERY_TOKEN,
        'content-type': 'application/json',
        'x-mcp-callback': origin,
        'webhook-id': id,
        'webhook-timestamp': String(ts),
        'webhook-signature': signature(id, body),
        'x-mcp-subscription-id': 'sub_' + '0'.repeat(64),
        ...extra,
      },
    })
  }
  assert.equal((await post(check, { authorization: 'Bearer other' })).status, 401)
  assert.equal(
    (await post(check, { 'x-mcp-callback': 'https://connectors.api.openai.com.example.com/' })).status,
    400,
  )
  assert.equal((await post({ ...event, data: { ...event.data, user_id: 'other' } })).status, 403)
  assert.equal((await post({ ...event, data: { ...event.data, content: 'private' } })).status, 403)
  assert.equal((await post(event, { 'webhook-timestamp': '0' })).status, 400)
  assert.equal((await post(event, { 'webhook-signature': 'invalid' })).status, 400)
  assert.equal(requests.length, 0)
  assert.deepEqual(await (await post(check)).json(), { challenge: check.challenge })
  assert.equal((await post(event)).status, 204)
  assert.equal(requests.length, 2)
  for (const [i, req] of requests.entries()) {
    assert.equal(req.url, origin)
    assert.equal(req.redirect, 'manual')
    assert.equal(req.headers.authorization, undefined)
    assert.equal(req.headers['x-mcp-callback'], undefined)
    assert.equal(req.body.toString(), JSON.stringify([check, event][i]))
    assert.equal(req.headers['webhook-signature'], signature(req.headers['webhook-id'], req.body))
  }
})
