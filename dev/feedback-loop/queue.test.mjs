import assert from 'node:assert/strict';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { setImmediate } from 'node:timers/promises';
import { createQueue } from './queue.mjs';

test('validates titles and develops tickets serially in submission order', async (t) => {
  const first = Promise.withResolvers();
  const started = [];
  const queue = createQueue(':memory:', async (ticket, setStatus) => {
    assert.equal(ticket.status, 'developing');
    assert.equal(queue.list().find(({ id }) => id === ticket.id).status, 'developing');
    started.push(ticket.title);
    setStatus('testing');
    if (ticket.id === 1) await first.promise;
    if (ticket.id === 2) throw new Error('tests failed');
    return `deployed ${ticket.title}`;
  });
  t.after(() => queue.close());

  for (const title of [null, 42, '', ' \t\n']) {
    assert.throws(() => queue.submit(title), TypeError);
  }
  assert.deepEqual(queue.submit('  First  '), { id: 1, title: 'First', status: 'queued', detail: '' });
  queue.submit('Second');
  queue.submit('Third');
  await setImmediate();
  assert.deepEqual(started, ['First']);
  assert.deepEqual(queue.list().map(({ status }) => status), ['testing', 'queued', 'queued']);

  first.resolve();
  await setImmediate();
  assert.deepEqual(started, ['First', 'Second', 'Third']);
  assert.deepEqual(queue.list(), [
    { id: 1, title: 'First', status: 'deployed', detail: 'deployed First' },
    { id: 2, title: 'Second', status: 'failed', detail: 'tests failed' },
    { id: 3, title: 'Third', status: 'deployed', detail: 'deployed Third' },
  ]);
});

for (const interruptedStatus of ['developing', 'testing']) {
  test(`restarts tickets interrupted during ${interruptedStatus} and preserves completed tickets`, async (t) => {
    const dir = mkdtempSync(join(tmpdir(), 'feedback-queue-'));
    t.after(() => rmSync(dir, { recursive: true, force: true }));
    const file = join(dir, 'tickets.db');
    const interrupted = Promise.withResolvers();
    const original = createQueue(file, async (ticket, setStatus) => {
      if (ticket.id === 1) return 'original detail';
      if (interruptedStatus === 'testing') setStatus('testing');
      await interrupted.promise;
      setStatus('testing');
      return 'stale detail';
    });
    t.after(() => original.close());
    original.submit('Completed');
    original.submit('Interrupted');
    original.submit('Waiting');
    await setImmediate();
    assert.deepEqual(original.list().map(({ status }) => status), ['deployed', interruptedStatus, 'queued']);
    original.close();

    const resumed = [];
    const reopened = createQueue(file, async (ticket) => {
      resumed.push(ticket.id);
      return `recovered ${ticket.id}`;
    });
    t.after(() => reopened.close());
    assert.deepEqual(reopened.list().map(({ status }) => status), ['deployed', 'queued', 'queued']);
    interrupted.resolve();
    await setImmediate();
    assert.deepEqual(resumed, [2, 3]);
    assert.deepEqual(reopened.list().map(({ status, detail }) => [status, detail]), [
      ['deployed', 'original detail'],
      ['deployed', 'recovered 2'],
      ['deployed', 'recovered 3'],
    ]);
    assert.equal(reopened.submit('New').id, 4);
  });
}
