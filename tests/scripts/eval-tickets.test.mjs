import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { existsSync, mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { parse } from 'yaml';

const script = fileURLToPath(
  new URL('../../scripts/eval-tickets.mjs', import.meta.url),
);
const id = 'implicit-delayed-job';

function cli(t) {
  const directory = mkdtempSync(join(tmpdir(), 'eval-tickets-'));
  t.after(() => rmSync(directory, { recursive: true, force: true }));
  const db = join(directory, 'test.sqlite');
  function invoke(args, input, status = 0) {
    const result = spawnSync(process.execPath, [script, ...args], {
      encoding: 'utf8',
      env: { ...process.env, EVAL_TICKETS_DB: db },
      input: JSON.stringify(input),
    });
    assert.equal(result.status, status, result.stderr);
    return status ? result.stderr : result.stdout;
  }
  const form = parse(invoke(['template', id]));
  form.model = 'agent';
  form.fixture = 'local';
  for (const row of form.expectedResults)
    Object.assign(row, { result: 'pass', evidence: 'Delayed queue publish' });
  for (const row of form.forbiddenResults)
    Object.assign(row, { result: 'absent', evidence: 'No schedule created' });
  function record(minute, changes = {}, status = 0) {
    return invoke(
      ['record', '-'],
      {
        ...form,
        startedAt: new Date(Date.UTC(2026, 0, 1, 0, minute)).toISOString(),
        ...changes,
      },
      status,
    );
  }
  return { db, invoke, form, record };
}

test('prompt excludes the rubric and demo cannot seed real tickets', (t) => {
  const { db, invoke } = cli(t);
  const source = new URL(
    '../../packages/plugins/app-plugin-scheduler/skill-evals/nocobase-scheduler-manage/prompts.yaml',
    import.meta.url,
  );
  const suite = parse(readFileSync(source, 'utf8'));
  assert.equal(
    invoke(['prompt', id]).trim(),
    suite.cases.find((item) => item.id === id).prompt,
  );
  assert.match(invoke(['demo']), /open[\s\S]*closed[\s\S]*open/);
  assert.equal(existsSync(db), false);
});

test('failed grades merge, late reports respect run order and regressions reopen', (t) => {
  const { record, form, invoke } = cli(t);
  const failure = {
    forbiddenResults: [
      {
        ...form.forbiddenResults[0],
        result: 'observed',
        evidence: 'Cron registered',
      },
    ],
  };
  assert.match(record(0), /No tickets/);
  assert.match(record(1, failure), /open/);
  const merged = record(2, failure);
  assert.equal(merged.match(/open/g)?.length, 1);
  assert.match(merged, /\b2\b.*open/);
  assert.match(
    record(3, { execution: 'blocked', limitations: 'Missing fixture' }),
    /open/,
  );
  assert.match(record(5), /closed/);
  assert.match(record(4, failure), /closed/);
  assert.match(
    record(6, { execution: 'error', limitations: 'Timeout' }),
    /closed/,
  );
  assert.match(record(7, failure), /open/);
  assert.match(record(8, { model: 'other' }), /open/);
  assert.match(record(9, { fixture: 'other' }), /open/);
  assert.match(record(7, failure, 1), /UNIQUE/);
  const history = parse(invoke(['history', id]));
  assert.deepEqual(
    history.map((run) => run.verdict),
    [
      'pass',
      'fail',
      'fail',
      'blocked',
      'fail',
      'pass',
      'error',
      'fail',
      'pass',
      'pass',
    ],
  );
  assert.equal(history[1].evidence.forbidden[0].evidence, 'Cron registered');
});

test('incomplete grades never close tickets', (t) => {
  const { record, form, invoke } = cli(t);
  const expected = form.expectedResults[0];
  assert.match(
    record(0, { expectedResults: [{ ...expected, result: 'not observable' }] }),
    /open/,
  );
  assert.match(record(1, { expectedResults: [] }, 1), /Incomplete/);
  assert.match(
    record(2, { expectedResults: [{ ...expected, evidence: ' ' }] }, 1),
    /Missing evidence/,
  );
  assert.match(
    record(3, { expectedResults: [{ ...expected, criterion: 'old' }] }, 1),
    /Outdated/,
  );
  assert.match(invoke(['board']), /open/);
});
