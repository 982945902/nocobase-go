import { mkdirSync, readFileSync } from 'node:fs';
import { dirname } from 'node:path';
import { DatabaseSync } from 'node:sqlite';
import { fileURLToPath } from 'node:url';
import { parse, stringify } from 'yaml';

const suite = parse(
  readFileSync(
    new URL(
      '../packages/plugins/app-plugin-scheduler/skill-evals/nocobase-scheduler-manage/prompts.yaml',
      import.meta.url,
    ),
    'utf8',
  ),
);
const [command, argument] = process.argv.slice(2);
const usage = `node scripts/eval-tickets.mjs <command>
  cases              List Scheduler cases
  prompt CASE        Print only the agent prompt
  template CASE      Print a private grading form. Keep it away from the agent.
  record FILE        Import a graded YAML/JSON form or use - for stdin
  board              Show tickets by case, model and fixture
  history CASE       Show recorded results including blocked and error runs
  demo               Replay synthetic grades in memory`;

function lookup(id) {
  const item = suite.cases.find((entry) => entry.id === id);
  if (!item) throw new Error(`Unknown case ${id}. Run cases for valid IDs.`);
  return item;
}

function template(item) {
  const grade = (criterion) => ({ criterion, result: '', evidence: '' });
  return {
    caseId: item.id,
    model: '',
    fixture: '',
    startedAt: new Date().toISOString(),
    execution: 'completed',
    expectedResults: item.expected.map(grade),
    forbiddenResults: item.forbidden.map(grade),
    limitations: '',
  };
}

function required(value, field) {
  if (typeof value !== 'string' || !value.trim())
    throw new Error(`Missing ${field}`);
  return value.trim();
}

function grade(item, run) {
  if (['blocked', 'error'].includes(run.execution)) {
    required(run.limitations, 'limitations');
    return run.execution;
  }
  if (run.execution !== 'completed') throw new Error('Invalid execution');
  let failed = false;
  for (const [kind, passing, failing] of [
    ['expected', 'pass', ['fail', 'not observable']],
    ['forbidden', 'absent', ['observed']],
  ]) {
    const rows = run[`${kind}Results`];
    if (!Array.isArray(rows) || rows.length !== item[kind].length)
      throw new Error(`Incomplete ${kind} rubric`);
    for (const [index, criterion] of item[kind].entries()) {
      const row = rows[index];
      if (row?.criterion !== criterion)
        throw new Error(`Outdated ${kind} rubric at ${index + 1}`);
      required(row.evidence, `evidence for ${criterion}`);
      if (failing.includes(row.result)) failed = true;
      else if (row.result !== passing)
        throw new Error(`Invalid ${kind} result for ${criterion}`);
    }
  }
  return failed ? 'fail' : 'pass';
}

function record(db, run) {
  const item = lookup(run.caseId);
  const model = required(run.model, 'model');
  const fixture = required(run.fixture, 'fixture');
  const time = new Date(required(run.startedAt, 'startedAt')).toISOString();
  const verdict = grade(item, run);
  const evidence = JSON.stringify(
    run.execution === 'completed'
      ? { expected: run.expectedResults, forbidden: run.forbiddenResults }
      : { limitations: run.limitations },
  );
  db.prepare(`INSERT INTO runs VALUES (?, ?, ?, ?, ?, ?)`).run(
    item.id,
    model,
    fixture,
    time,
    verdict,
    evidence,
  );
  console.log(time, item.id, verdict);
}

function board(db) {
  const tickets = db
    .prepare(
      `
    WITH graded AS (
      SELECT *, row_number() OVER (
        PARTITION BY caseId, model, fixture ORDER BY startedAt DESC
      ) AS recent FROM runs WHERE verdict IN ('pass', 'fail')
    )
    SELECT caseId, model, fixture, sum(verdict = 'fail') AS failures,
      CASE max(CASE WHEN recent = 1 THEN verdict END)
        WHEN 'pass' THEN 'closed' ELSE 'open' END AS status,
      max(startedAt) AS lastGraded
    FROM graded GROUP BY caseId, model, fixture HAVING failures > 0
    ORDER BY status DESC, lastGraded DESC
  `,
    )
    .all();
  if (tickets.length) console.table(tickets);
  else console.log('No tickets');
}

function demo(db) {
  console.log('Synthetic grades only. No agent is executed or data retained.');
  const item = lookup('implicit-delayed-job');
  for (const [index, result] of [
    'fail',
    'fail',
    'blocked',
    'pass',
    'fail',
  ].entries()) {
    const run = template(item);
    run.model = 'demo';
    run.fixture = 'local';
    run.startedAt = new Date(Date.UTC(2026, 0, 1, 0, index)).toISOString();
    if (result === 'blocked') {
      run.execution = 'blocked';
      run.limitations = 'Demo workspace unavailable';
    } else {
      const delayed = result === 'pass';
      const evidence = delayed ? 'Delayed queue publish' : 'Recurring cron';
      run.expectedResults[0] = { ...run.expectedResults[0], result, evidence };
      run.forbiddenResults[0] = {
        ...run.forbiddenResults[0],
        result: delayed ? 'absent' : 'observed',
        evidence,
      };
    }
    record(db, run);
    board(db);
  }
}

function main() {
  if (command === 'cases') {
    for (const item of suite.cases)
      console.log(item.id, item.skillMode ?? 'explicit', item.risk);
    return;
  }
  if (command === 'prompt') return console.log(lookup(argument).prompt);
  if (command === 'template') {
    console.log(`# execution: completed | blocked | error (give limitations for blocked/error)
# expected: pass | fail | not observable. forbidden: absent | observed.
# Supply evidence for every grade. Use the original run start time and a stable fixture name.
${stringify(template(lookup(argument)))}`);
    return;
  }
  if (!['record', 'board', 'history', 'demo'].includes(command)) {
    if (command && command !== '--help') throw new Error(usage);
    return console.log(usage);
  }
  const filename =
    command === 'demo'
      ? ':memory:'
      : process.env.EVAL_TICKETS_DB ||
        fileURLToPath(
          new URL('../test-results/eval-tickets.sqlite', import.meta.url),
        );
  if (filename !== ':memory:')
    mkdirSync(dirname(filename), { recursive: true });
  const db = new DatabaseSync(filename);
  try {
    db.exec(`CREATE TABLE IF NOT EXISTS runs (
      caseId TEXT, model TEXT, fixture TEXT, startedAt TEXT, verdict TEXT, evidence TEXT,
      PRIMARY KEY (caseId, model, fixture, startedAt)
    ) STRICT`);
    if (command === 'demo') return demo(db);
    if (command === 'history') {
      const rows = db
        .prepare('SELECT * FROM runs WHERE caseId = ? ORDER BY startedAt')
        .all(lookup(argument).id);
      console.log(
        stringify(
          rows.map((row) => ({ ...row, evidence: JSON.parse(row.evidence) })),
        ),
      );
      return;
    }
    if (command === 'record')
      record(db, parse(readFileSync(argument === '-' ? 0 : argument, 'utf8')));
    board(db);
  } finally {
    db.close();
  }
}

try {
  main();
} catch (error) {
  console.error(error.message);
  process.exitCode = 1;
}
