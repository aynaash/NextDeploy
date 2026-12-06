// naive-fetcher: an "image proxy" with NO checks. This is the bug. Demo only.
import http from 'node:http'

http.createServer(async (req, res) => {
  const url = new URL(req.url, 'http://x').searchParams.get('url')
  const upstream = await fetch(url).catch((err) => ({ ok: false, err }))
  if (!upstream.ok) return res.writeHead(502).end(String(upstream.err ?? upstream.status))
  res.writeHead(200, { 'content-type': upstream.headers.get('content-type') ?? 'application/octet-stream' })
  res.end(Buffer.from(await upstream.arrayBuffer()))
}).listen(3000, '127.0.0.1', () => console.log('naive image proxy on http://127.0.0.1:3000 (localhost only)'))
