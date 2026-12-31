import { createServer } from 'node:http';
import { mkdirSync, readFileSync } from 'node:fs';
import { join } from 'node:path';
import { homedir } from 'node:os';
import { delivery } from './delivery.mjs';
import { createQueue } from './queue.mjs';
const root = join(homedir(), '.nocobase', 'feedback-loop');
mkdirSync(root, { recursive: true, mode: 0o700 });
const { current, develop } = delivery(root);
const origin = 'http://127.0.0.1:43128';
const allowed = new Set([origin, process.env.FEEDBACK_ORIGIN].filter(Boolean));
const types = new Map([
  ['/', 'text/html'],
  ['/app.js', 'text/javascript'],
  ['/style.css', 'text/css'],
  ['/customer-feedback.js', 'text/javascript'],
]);
let queue;
createServer(async (req, res) => {
  const remote = req.headers.origin;
  if (req.headers.host !== origin.slice(7) || (remote && !allowed.has(remote)))
    return res.writeHead(403).end();
  if (remote) res.setHeader('Access-Control-Allow-Origin', remote);
  res.setHeader('Cache-Control', 'no-store');
  res.setHeader('X-Content-Type-Options', 'nosniff');
  res.setHeader(
    'Content-Security-Policy',
    "default-src 'self'; style-src 'self' 'unsafe-inline'; object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'; worker-src 'none'",
  );
  const path = req.url;
  try {
    if (req.method === 'GET' && types.has(path)) {
      const file =
        path === '/customer-feedback.js'
          ? new URL(
              '../../packages/templates/app-template-default/public/customer-feedback.js',
              import.meta.url,
            )
          : join(current(), path === '/' ? 'index.html' : path.slice(1));
      res.setHeader('Content-Type', types.get(path) + '; charset=utf-8');
      return res.end(readFileSync(file));
    }
    if (path !== '/tickets') return res.writeHead(404).end();
    res.setHeader('Content-Type', 'application/json');
    if (req.method === 'OPTIONS')
      return res
        .writeHead(204, {
          'Access-Control-Allow-Headers': 'Content-Type',
          'Access-Control-Allow-Methods': 'GET, POST',
        })
        .end();
    if (req.method === 'GET') return res.end(JSON.stringify(queue.list()));
    if (
      req.method !== 'POST' ||
      !allowed.has(remote) ||
      req.headers['content-type'] !== 'application/json'
    )
      return res.writeHead(403).end();
    let data = '';
    req.setEncoding('utf8');
    for await (const chunk of req) {
      data += chunk;
      if (data.length > 5000) return res.writeHead(413).end();
    }
    const title = JSON.parse(data)?.title;
    if (typeof title !== 'string' || !title.trim() || title.length > 1000)
      return res.writeHead(400).end('{}');
    if (
      queue
        .list()
        .some((t) => ['queued', 'developing', 'testing'].includes(t.status))
    )
      return res
        .writeHead(409)
        .end(JSON.stringify({ error: '请等待当前需求完成' }));
    res.writeHead(202).end(JSON.stringify(queue.submit(title)));
  } catch (e) {
    res.writeHead(e instanceof SyntaxError ? 400 : 500).end('{}');
  }
}).listen(43128, '127.0.0.1', () => {
  queue = createQueue(join(root, 'tickets.sqlite'), develop);
  console.log(origin);
});
