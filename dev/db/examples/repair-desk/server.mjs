import { createServer } from 'node:http';
import { readFileSync, mkdirSync } from 'node:fs';
import { join } from 'node:path';
import { homedir } from 'node:os';
import { openDesk, TicketError } from './tickets.mjs';
const dir = join(homedir(), '.nocobase', 'repair-desk');
mkdirSync(dir, { recursive: true });
const desk = await openDesk(join(dir, 'tickets.sqlite'));
const port = 43127;
const origin = 'http://127.0.0.1:' + port;
const html = readFileSync(new URL('./index.html', import.meta.url));
createServer(async (req, res) => {
  res.setHeader('Cache-Control', 'no-store');
  res.setHeader('X-Frame-Options', 'DENY');
  if (req.headers.host !== '127.0.0.1:' + port) {
    res.writeHead(403).end();
    return;
  }
  if (req.url === '/' && req.method === 'GET') {
    res
      .writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' })
      .end(html);
    return;
  }
  res.setHeader('Content-Type', 'application/json');
  try {
    if (req.url === '/tickets' && req.method === 'GET')
      return res.end(JSON.stringify(await desk.list()));
    if (
      req.url === '/tickets' &&
      req.method === 'POST' &&
      req.headers.origin === origin &&
      req.headers['content-type'] === 'application/json'
    ) {
      let data = '';
      req.setEncoding('utf8');
      for await (const chunk of req) {
        data += chunk;
        if (data.length > 8192) throw new TicketError('内容过长');
      }
      let input;
      try {
        input = JSON.parse(data);
      } catch {
        throw new TicketError('无效请求');
      }
      if (!input || typeof input !== 'object' || Array.isArray(input))
        throw new TicketError('无效请求');
      return res.end(JSON.stringify(await desk.save(input)));
    }
    res.writeHead(404).end('{}');
  } catch (error) {
    const invalid = error instanceof TicketError;
    if (!invalid) console.error(error);
    res
      .writeHead(invalid ? 400 : 500)
      .end(
        JSON.stringify({ error: invalid ? error.message : '保存或读取失败' }),
      );
  }
}).listen(port, '127.0.0.1', () => console.log(origin));
