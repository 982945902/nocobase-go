import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { openDesk } from './tickets.mjs';
test('repairs enforce revision, acceptance, return, reopen and persisted history', async (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'desk-')),
    file = join(dir, 'test.sqlite');
  let desk = await openDesk(file);
  t.after(async () => {
    await desk.close();
    rmSync(dir, { recursive: true });
  });
  const input = {
    title: '投影仪',
    location: 'A',
    reporter: '王',
    priority: '普通',
  };
  await assert.rejects(desk.save({ ...input, title: ' ' }), /必填/);
  const { id } = await desk.save(input);
  const act = (revision, status) =>
    desk.save({ id, status, revision, note: '记录' });
  await assert.rejects(act(1, '已关闭'), /跳过/);
  await act(1, '处理中');
  await assert.rejects(act(1, '处理中'), /刷新/);
  await act(2, '待验收');
  await act(3, '处理中');
  await act(4, '待验收');
  await act(5, '已关闭');
  await desk.close();
  desk = await openDesk(file);
  assert.equal((await desk.list()).tickets[0].status, '已关闭');
  await act(6, '处理中');
  const { tickets, events } = await desk.list();
  assert.equal(tickets[0].revision, 7);
  assert.equal(events.length, 7);
  assert.equal(tickets[0].status, '处理中');
});
