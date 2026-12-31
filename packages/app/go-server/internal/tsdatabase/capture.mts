import { createDatabaseManager, loadMigrations, loadSeeds, type DatabaseConnection } from '@nocobase/db';
import sqlite from '@nocobase/db-sqlite';
import { readFileSync } from 'node:fs';
import { access, readFile, readdir } from 'node:fs/promises';
import { basename, extname, join } from 'node:path';
import { isDeepStrictEqual } from 'node:util';
import type { Knex } from 'knex';
import ts from 'typescript6';
import { readTaskManifest, resolveTaskChecksum } from '../../../../libs/db/src/migration/manifest.js';

import { createMigrationContext } from '../../../../libs/db/src/migration/internal/context.js';

class LiveLookup extends Error {
  constructor(readonly collection: string) { super(`Live collection lookup required for ${collection}`); }
}

class RuntimeDate {
  constructor(readonly now: string) {}

  toPostgres() {
    const at = new Date();
    const local = new Date(at.getTime() - at.getTimezoneOffset() * 60000).toISOString();
    if (this.now === 'date') return local.slice(0, 10);
    if (this.now === 'time') return local.slice(11, -1);
    return local.slice(0, -1);
  }
}
type Scalar = string | number | boolean | null | RuntimeDate;
type TaskIdentity = { name: string; checksum: string };
type Statement = { sql: string; parameters: readonly Scalar[]; requireRow?: boolean };
type Step = { unless?: Statement; exec: Statement[] };
type Metadata = { name: string; document: string; revision: number };
const metadataTable = '__nocobase_collection_metadata';
const root = process.argv[2];
const kinds = process.argv.slice(3);
const pg = kinds.at(-1) === '--postgres';
if (pg) kinds.pop();
const stock = kinds[0] === '--stock' ? kinds.splice(0, 2)[1] : undefined;
const liveStock = new Set(stock && kinds[0] === '--live' ? kinds.splice(0, 2)[1].split(',') : []);
const named = kinds[0] === '--named' ? JSON.parse(kinds.splice(0, 2)[1]) : undefined;
if (named && !pg) throw new Error('Named database tasks require PostgreSQL');
if (stock && !pg) throw new Error('Stock migration capture requires PostgreSQL');
const { name: packageName } = named ? { name: named.packageName } : stock ? { name: '@nocobase/app-template-default' }
  : JSON.parse(await readFile(join(root, 'package.json'), 'utf8'));
const migrationDir = join(root, 'database', 'migrations');
const seedDir = join(root, 'database', 'seeds');
const dialect = pg ? 'postgres' : 'sqlite';
const sales = packageName === '@nocobase/app-plugin-authorization-example';
const templatePrint = packageName === '@nocobase/app-plugin-template-print-example';
const workflow = ['@nocobase/app-plugin-lifecycle-example', '@nocobase/app-plugin-office-flows-example'].includes(packageName);
if (workflow) console.info = console.error;
const salesMigration = '202609220003_nullable_order_delivery_reference';
const salesSeed = '202609220002_sales_permissions';
const orders = 'authorizationExampleOrders';
const deliveryReference = 'deliveryReference';
if ((sales || workflow) && !pg) throw new Error(`${packageName} database tasks require PostgreSQL packaging`);
const config = pg ? JSON.parse(readFileSync(0, 'utf8')) : undefined;
const include = (kind: string) => kinds.length === 0 || kinds.includes(kind);

if (typeof packageName !== 'string' || !packageName.trim()) throw new Error('Invalid plugin package name');
for (const kind of kinds) {
  if (kind !== 'migrations' && kind !== 'seeds') throw new Error(`Unsupported database task kind ${kind}`);
}
const [migrations, seeds] = await Promise.all([
  named ? loadMigrations({ sources: named.migrations }) : !stock && include('migrations') ? loadMigrations(await sourceDirectory(migrationDir)) : [],
  named ? loadSeeds({ sources: named.seeds }) : !stock && include('seeds') ? loadSeeds(await sourceDirectory(seedDir)) : [],
]);
const [legacyMigrations, legacySeeds] = await Promise.all([
  !named && !stock && include('migrations') ? legacyChecksums('migrations', migrations) : new Map<string, string>(),
  !named && !stock && include('seeds') ? legacyChecksums('seeds', seeds) : new Map<string, string>(),
]);
const driver = pg ? (await import('@nocobase/db-postgres')).default(config) : sqlite();
const openDatabase = () => createDatabaseManager({ connections: { default: driver } });
const database = openDatabase();
try {
  const connection = database.connection();
  await connection.connect();
  const knex = await connection.client<Knex>();
  const metadataDDL = pg
    ? `CREATE TABLE ${metadataTable} (name varchar(191) PRIMARY KEY, document text NOT NULL, revision bigint NOT NULL,
        created_at timestamptz NOT NULL, updated_at timestamptz NOT NULL)`
    : (await knex('sqlite_schema').select('sql').where({ name: metadataTable }).first()).sql;
  const bootstrap = statement(metadataDDL.replace(/^CREATE TABLE /i, 'CREATE TABLE IF NOT EXISTS '));
  const readMetadata = async (client = knex): Promise<Map<string, Metadata>> => {
    const rows = client(metadataTable).select('name', 'document', 'revision');
    if (stock) rows.orderByRaw('name COLLATE "C"');
    return new Map((await rows).map((row: Metadata) => [row.name, row]));
  };
  const packagedMigrations = [];
  for (const task of migrations) {
    const { up, down, shouldRun, irreversible, transaction } = task.migration;
    if (!pg && (shouldRun || transaction === false)) {
      throw new Error(`${task.name}: conditional or nontransactional migrations are unsupported`);
    }
    const definition = {
      ...identity(task, legacyMigrations.get(task.name)), irreversible,
      conditional: shouldRun ? basename(task.filePath) : undefined,
      nonTransactional: transaction === false || undefined,
    };
    if (workflow) {
      const workflowUp = await captureWorkflow(up, task.name);
      const workflowDown = down ? await captureWorkflow(down, task.name) : undefined;
      if (down) await captureWorkflow(up, task.name);
      packagedMigrations.push({
        ...definition,
        runtime: 'workflow', workflowUp, workflowDown,
      });
      continue;
    }
    const liveDown = sales && task.name === salesMigration;
    const initial = await readMetadata();
    let upAction: Step[];
    try {
      upAction = await captureMigration(up, task.name, liveDown);
    } catch (error) {
      if (!(error instanceof LiveLookup) || !shouldRun || !irreversible || down) throw error;
      packagedMigrations.push({ ...definition, runtime: 'index', collection: error.collection });
      continue;
    }
    const upMetadata = await readMetadata();
    const downAction = down ? await captureMigration(down, task.name, liveDown, liveDown) : undefined;
    if (down) {
      if (!liveDown && !sameMetadata(initial, await readMetadata())) throw new Error(`${task.name}: down must restore collection metadata`);
      await captureMigration(up, task.name, liveDown);
      if (!liveDown && !sameMetadata(upMetadata, await readMetadata())) throw new Error(`${task.name}: up produced different collection metadata after rollback`);
    }
    packagedMigrations.push({
      ...definition,
      up: upAction,
      down: downAction,
      runtime: liveDown ? 'down' : undefined,
    });
  }
  const packagedSeeds = [];
  for (const task of seeds) {
    if (!pg && task.seed.transaction === false) throw new Error(`${task.name}: nontransactional seeds are unsupported`);
    const definition = {
      ...identity(task, legacySeeds.get(task.name)), sample: task.seed.sample,
      nonTransactional: task.seed.transaction === false || undefined,
    };
    if (sales && task.name === salesSeed) {
      packagedSeeds.push({ ...definition, runtime: 'seed' });
      continue;
    }
    if (workflow) {
      packagedSeeds.push({ ...definition, runtime: 'workflow' });
      continue;
    }
    const mode = await validateSeed(task.filePath);
    const actions = await captureSeed(task.name, task.seed.run, connection, knex, mode);
    // A seed-only plugin relies on schema supplied by the deployment.
    if (migrations.length > 0) {
      for (const { unless, exec } of actions) {
        if (unless && await replay(unless)) continue;
        for (const sql of exec) await replay(sql);
      }
    }
    packagedSeeds.push({
      ...definition,
      up: actions,
    });
  }
  const plan = { version: 1, dialect, packageName, migrations: packagedMigrations, seeds: packagedSeeds };
  if (named) {
    const conditions = Object.fromEntries(migrations.filter(task => task.migration.shouldRun).map(task => [task.name, task.filePath]));
    process.stdout.write(JSON.stringify({ plan, conditions }));
  } else {
    process.stdout.write(JSON.stringify(stock ? await captureStock(stock) : plan));
  }

  async function captureStock(catalogPath: string) {
    const catalog: { migrations: { name: string; package: string; checksum: string }[] } =
      JSON.parse(await readFile(catalogPath, 'utf8'));
    const plans = new Map<string, {
      version: number;
      dialect: string;
      packageName: string;
      migrations: (TaskIdentity & { irreversible?: boolean; up?: Step[]; down?: Step[] })[];
    }>();
    const sources = new Map<string, Awaited<ReturnType<typeof loadMigrations>>>();
    const counts = new Map<string, number>();
    const count = (status: string) => counts.set(status, (counts.get(status) ?? 0) + 1);
    const rollback = new Error('discard stock capture transaction');
    await replay(bootstrap);
    let prior = await schemaState(knex);
    for (const entry of catalog.migrations) {
      const packageName = entry.package;
      if (!sources.has(packageName)) {
        const folder = packageName.replace(/^@nocobase\//, '');
        const directory = folder === 'app-template-default'
          ? join(root, 'templates', folder, 'database', 'main', 'migrations')
          : join(root, 'plugins', folder, 'database', 'migrations');
        sources.set(packageName, await loadMigrations({ directory, packageName, extensions: ['.ts'] }));
        plans.set(packageName, { version: 1, dialect, packageName, migrations: [] });
      }
      const task = sources.get(packageName)!.find(({ name }) => name === entry.name);
      if (!task || task.checksum !== entry.checksum) throw new Error(`Stock migration source does not match the catalog: ${packageName}/${entry.name}`);
      const { up, down, irreversible, shouldRun, transaction } = task.migration;
      const definition = { ...identity(task), irreversible };
      plans.get(packageName)!.migrations.push(definition);
      if (shouldRun) throw new Error('conditional stock migration requires a live predicate: ' + entry.name);
      // Build each predecessor with the original callback, including data-dependent tasks.
      const advance = (tx: DatabaseConnection) => tx.notifySchemaChange(() => up({
        ...createMigrationContext(tx), parameters: task.parameters, configuration: task.configuration,
      }));
      if (transaction === false) await advance(connection);
      else await connection.transaction(advance, { collectionCache: 'isolated' });
      const baseline = await schemaState(knex);
      if (irreversible || !down) {
        count(irreversible ? 'explicitly irreversible' : 'no upstream down');
      } else {
        const live = transaction === false || liveStock.has(task.name);
        let pair: { up: Step[]; down: Step[] } | { runtime: string; workflowUp: Record<string, Step[]>; workflowDown: Record<string, Step[]> } | undefined;
        try {
          await connection.transaction(async tx => {
            const client = await tx.client<Knex>();
            const workflowUp = {}, workflowDown = {};
            const backward = live ? await captureLiveStock(down, task.name, tx, workflowDown) : await captureMigration(down, task.name, false, false, tx);
            const rolledBack = await schemaState(client);
            checkSchema(task.name, 'down', prior, rolledBack);
            const forward = live ? await captureLiveStock(up, task.name, tx, workflowUp) : await captureMigration(up, task.name, false, false, tx);
            checkSchema(task.name, 'up', baseline, await schemaState(client));
            const conn = await client.client.acquireConnection();
            for (const [steps, expected] of [[backward, rolledBack], [forward, baseline]] as const) {
              for (const step of steps) {
                step.exec.shift();
                for (const {sql, parameters, requireRow} of step.exec) {
                  const result = await conn.query(sql, parameters);
                  if (requireRow && result.rowCount !== 1) throw new Error('stock patch did not apply');
                }
              }
              checkSchema(task.name, 'replay', expected, await schemaState(client));
            }
            pair = live ? { runtime: transaction === false ? 'stock-autocommit' : 'stock', workflowUp, workflowDown } : { up: forward, down: backward };
            if (transaction === false) Object.assign(definition, { nonTransactional: true });
            throw rollback;
          }, { collectionCache: 'isolated' });
        } catch (error) {
          if (error === rollback && pair) {
            Object.assign(definition, pair);
            count('captured');
          } else if (error instanceof Error && /unsupported operation|unsupported postgres schema operation|produced no supported/i.test(error.message)) {
            count(error.message.split('unsupported operation').at(-1)!.slice(0,60));
          } else throw error;
        }
      }
      prior = baseline;
    }
    for (const [status, total] of counts) console.error(`${total} ${status}`);
    return [...plans.values()];
  }

  async function replay({ sql, parameters }: Statement) {
    if (!pg) return (await knex.raw(sql, [...parameters])).length;
    // Knex query events already contain PostgreSQL's numbered parameters.
    const client = await knex.client.acquireConnection();
    try {
      const result = await client.query(sql, parameters);
      return result.rows.length;
    } finally {
      await knex.client.releaseConnection(client);
    }
  }

  async function captureWorkflow(run: typeof migrations[number]['migration']['up'], taskName: string) {
    const operations: Record<string, Step[]> = {};
    async function schemaOperation(op: 'createCollection' | 'alterCollection' | 'dropCollection', name: string, run: () => Promise<unknown>) {
      const key = `${op}:${name}`;
      if (Object.hasOwn(operations, key)) throw new Error(`${taskName}: repeated schema operation ${key}`);
      const before = (await readMetadata()).get(name);
      const statements: Statement[] = [];
      const record = (query: { sql: string; bindings?: readonly unknown[] }) => {
        if (/^(?:create (?:unique )?(?:index|table)|alter table|drop (?:index|table)) /i.test(query.sql)) {
          statements.push(statement(query.sql, query.bindings));
        }
      };
      knex.on('query', record);
      try { await run(); } finally { knex.off('query', record); }
      if (!statements.length) throw new Error(`${taskName}: no generated DDL for ${key}`);
      const after = (await readMetadata()).get(name);
      if (!before && after) {
        statements.push(statement(`INSERT INTO ${metadataTable} (name, document, revision, created_at, updated_at)
          VALUES ($1, $2, $3, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`, [name, after.document, after.revision]));
      } else if (before && !after) {
        statements.push(statement(`DELETE FROM ${metadataTable} WHERE name = $1`, [name]));
      } else if (before && after && !sameRow(before, after)) {
        const initial = JSON.parse(before.document);
        const changed = JSON.parse(after.document);
        const { fields: oldFields = {}, relations: oldRelations = {}, ...oldDocument } = initial;
        const { fields: newFields = {}, relations: newRelations = {}, ...newDocument } = changed;
        if (!isDeepStrictEqual(oldDocument, newDocument) || !isDeepStrictEqual(oldRelations, newRelations)) {
          throw new Error(`${taskName}: unsupported metadata alteration for ${name}`);
        }
        const patch = Object.fromEntries(Object.entries(newFields).filter(([key, value]) => !isDeepStrictEqual(value, oldFields[key])));
        const removed = Object.keys(oldFields).filter(key => !Object.hasOwn(newFields, key));
        statements.push({ ...statement(`UPDATE ${metadataTable}
          SET document = jsonb_set(document::jsonb, '{fields}',
            (COALESCE(document::jsonb -> 'fields', '{}'::jsonb) - ARRAY(SELECT jsonb_array_elements_text($1::jsonb))) || $2::jsonb)::text,
            revision = revision + 1, updated_at = CURRENT_TIMESTAMP
          WHERE name = $3`, [JSON.stringify(removed), JSON.stringify(patch), name]), requireRow: true });
      }
      operations[key] = [{ exec: [bootstrap, ...statements] }];
    }
    const builder = restricted({
      createCollection: (...args: Parameters<typeof connection.builder.createCollection>) => schemaOperation('createCollection', args[0], () => connection.builder.createCollection(...args)),
      alterCollection: (...args: Parameters<typeof connection.builder.alterCollection>) => schemaOperation('alterCollection', args[0], () => connection.builder.alterCollection(...args)),
      dropCollection: (...args: Parameters<typeof connection.builder.dropCollection>) => schemaOperation('dropCollection', args[0], () => connection.builder.dropCollection(...args)),
      hasCollection: connection.builder.hasCollection.bind(connection.builder),
      getCollection: connection.builder.getCollection.bind(connection.builder),
      dropConstraint: async (...args: Parameters<typeof connection.builder.dropConstraint>) => {
        await connection.builder.dropConstraint(...args);
        operations[`dropConstraint:${args[0]}`] = [];
      },
    }, `${taskName} migration builder`);
    // An empty build database exercises the schema paths. All data operations
    // run solely through the transaction host in the packaged task.
    const read = restricted({
      findOne: async () => undefined,
      findMany: async () => [],
      createOne: async () => undefined,
      updateMany: async () => undefined,
      exists: async () => false,
    }, `${taskName} build repository`);
    const query = restricted({
      selectFrom: (table: string) => connection.query.selectFrom(table),
      updateTable: (table: string) => connection.query.updateTable(table),
    }, `${taskName} build query`);
    await run(restricted({
      builder, repository: () => read, query,
    }, `${taskName} migration context`) as unknown as Parameters<typeof run>[0]);
    return operations;
  }

  // Keep schema operations separate so the original callback can interleave them with live queries.
  async function captureLiveStock(run: typeof migrations[number]['migration']['up'], name: string, tx: DatabaseConnection, operations: Record<string, Step[]>) {
    const steps: Step[] = [];
    function capture(op: 'alterCollection' | 'createCollection' | 'dropCollection' | 'dropIndex' | 'alterField' | 'dropField') {
      return async (table: string, ...args: unknown[]) => {
        const base = `${op}:${table}` + (op === 'dropIndex' || op === 'alterField' || op === 'dropField' ? `:${args[0]}` : '');
        let key = base;
        for (let i = 2; Object.hasOwn(operations, key); i++) key = `${base}:${i}`;
        const part = await captureMigration(async ({ builder }) => {
          // PostgreSQL stores this unique index as a constraint. DROP INDEX fails with 2BP01.
          if (name === '202612190001_scheduler_governor' && op === 'alterCollection' && table === 'scheduleDefinitions') {
            const change = args[0] as (collection: unknown) => void;
            await builder.alterCollection(table, collection => change(new Proxy(collection, {
              get(target, prop, receiver) {
                if (prop !== 'dropIndex') return Reflect.get(target, prop, receiver);
                return (index: string) => index === 'schedule_definitions_scope_job_unique'
                  ? target.dropConstraint(index) : target.dropIndex(index);
              },
            })));
            return;
          }
          await Reflect.apply(builder[op], builder, [table, ...args]);
        }, name, false, false, tx);
        operations[key] = part;
        steps.push(...part);
      };
    }
    const builder = restricted({
      alterCollection: capture('alterCollection'), createCollection: capture('createCollection'),
      dropCollection: capture('dropCollection'), dropIndex: capture('dropIndex'), alterField: capture('alterField'),
      dropField: capture('dropField'), getCollection: tx.builder.getCollection.bind(tx.builder),
      hasCollection: tx.builder.hasCollection.bind(tx.builder),
    }, `${name} live builder`);
    await run(restricted({ builder, query: tx.query, repository: createMigrationContext(tx).repository, connection: { client: () => tx.client() } }, `${name} live context`) as unknown as Parameters<typeof run>[0]);
    return steps;
  }

  async function captureMigration(
    run: typeof migrations[number]['migration']['up'], name: string, nullable = false, withLookup = false, deployed?: DatabaseConnection,
  ): Promise<Step[]> {
    const client = deployed ? await deployed.client<Knex>() : knex;
    const before = await readMetadata(client);
    const statements: Statement[] = [];
    const creates: Parameters<typeof connection.builder.createCollections>[0][number][] = [];
    const operations = deployed ? {
      createCollection: deployed.builder.createCollection.bind(deployed.builder),
      createCollections: deployed.builder.createCollections.bind(deployed.builder),
      dropCollection: deployed.builder.dropCollection.bind(deployed.builder),
      dropConstraint: deployed.builder.dropConstraint.bind(deployed.builder),
      alterCollection: deployed.builder.alterCollection.bind(deployed.builder),
      alterField: deployed.builder.alterField.bind(deployed.builder),
      dropField: deployed.builder.dropField.bind(deployed.builder),
      addIndex: deployed.builder.addIndex.bind(deployed.builder),
      dropIndex: deployed.builder.dropIndex.bind(deployed.builder),
    } : nullable ? {
      alterCollection: async (...args: Parameters<typeof connection.builder.alterCollection>) => {
        if (args[0] !== orders) throw new Error(`${name}: unexpected schema change for ${args[0]}`);
        return connection.builder.alterCollection(...args);
      },
    } : {
      createCollection: templatePrint
        ? async (name: string, definition: Parameters<typeof connection.builder.createCollection>[1]) => {
          creates.push({ name, definition });
        }
        : connection.builder.createCollection.bind(connection.builder),
      createCollections: connection.builder.createCollections.bind(connection.builder),
      dropCollection: connection.builder.dropCollection.bind(connection.builder),
      getCollection: async (collection: string) => {
        if (statements.length) throw new Error(`${name}: cannot defer a lookup after captured DDL`);
        throw new LiveLookup(collection);
      },
    };
    const builder = restricted(operations, `${name} migration builder`);
    const record = (query: { sql: string; bindings?: readonly unknown[] }) => {
      const allowed = deployed
        ? /^(?:alter table .* (?:add (?:column |constraint )?|drop (?:column |constraint )|alter column )|create (?:unique )?(?:index|table) |drop (?:index|table) )/i.test(query.sql)
        : nullable
        ? /^alter table "authorization_example_orders" alter column "delivery_reference" (?:(?:drop|set) not null|drop default|type varchar\(255\) using \("delivery_reference"::varchar\(255\)\))$/i.test(query.sql)
        : /^(?:create (?:unique )?(?:index|table)|drop (?:index|table)) /i.test(query.sql) || pg && /^alter table .* add constraint /i.test(query.sql);
      if (allowed) statements.push(statement(query.sql, query.bindings));
      else if (/^(?:alter|rename|truncate|create|drop) /i.test(query.sql)) {
        throw new Error(`${name}: unsupported ${dialect} schema operation ${query.sql}`);
      }
    };
    client.on('query', record);
    try {
      const info = restricted({ dialect: connection.dialect, ...(deployed && {
        capabilities: deployed.capabilities,
        client: async () => ({ raw: async (sql: string) => {
          if (sql === "SET LOCAL TIME ZONE 'UTC'") statements.push(statement(sql));
          else if (sql !== 'SHOW TIME ZONE') throw new Error(`${name}: unsupported operation on stock database client`);
          return client.raw(sql);
        } }),
      }) }, `${name} migration connection`);
      const capabilities = { builder, connection: info, ...(withLookup && { query: connection.query }) };
      await run(restricted(capabilities, `${name} migration context`) as Parameters<typeof run>[0]);
      // Both ends of the invoice relation must be visible to the metadata validator.
      if (creates.length) await connection.builder.createCollections(creates);
    } finally {
      client.off('query', record);
    }
    if (statements.length === 0) throw new Error(`${name}: migration callback produced no supported ${dialect} DDL`);
    const after = await readMetadata(client);
    for (const [name, row] of before) {
      if (!after.has(name)) {
        if (nullable) throw new Error(`Unexpected deletion of collection metadata for ${name}`);
        const remove = statement(`DELETE FROM ${metadataTable} WHERE name = ${pg ? '$1' : '?'}`, [name]);
        if (deployed) remove.requireRow = true;
        statements.push(remove);
      } else if (!sameRow(row, after.get(name)!)) {
        if (!deployed && (!nullable || name !== orders)) throw new Error(`Unsupported modification of existing collection metadata for ${name}`);
        const patch = deployed ? stockFieldPatch(row, after.get(name)!) : captureFieldPatch(row, after.get(name)!);
        if (patch) statements.push(patch);
      }
    }
    for (const [name, row] of after) {
      if (before.has(name)) continue;
      if (nullable) throw new Error(`Unexpected addition of collection metadata for ${name}`);
      const now = pg ? 'CURRENT_TIMESTAMP' : "CAST(unixepoch('subsec') * 1000 AS INTEGER)";
      const bindings = pg ? '$1, $2, $3' : '?, ?, ?';
      statements.push(statement(`INSERT INTO ${metadataTable} (name, document, revision, created_at, updated_at) VALUES (${bindings}, ${now}, ${now})`, [name, row.document, row.revision]));
    }
    return [{ exec: [bootstrap, ...statements] }];
  }
} finally {
  await database.destroy();
}

interface SchemaRow { kind: string; owner: string; key: string; value: string }

function checkSchema(name: string, phase: string, expected: SchemaRow[], actual: SchemaRow[]) {
  if (isDeepStrictEqual(expected, actual)) return;
  const index = expected.findIndex((row, i) => {
    const next = actual[i];
    if (isDeepStrictEqual(row, next)) return false;
    // alterCollection materializes an empty relations map; dropField can omit it again.
    if (phase !== 'down' || row.kind !== 'collection' || next?.kind !== row.kind || row.owner !== next.owner || row.key !== next.key) return true;
    return !isDeepStrictEqual({ relations: {}, ...JSON.parse(row.value) }, { relations: {}, ...JSON.parse(next.value) });
  });
  if (index < 0 && expected.length === actual.length) return;
  const row = index < 0 ? actual[expected.length] : expected[index];
  let detail = row.key;
  if (row.kind === 'collection' && actual[index]?.owner === row.owner) {
    const before = JSON.parse(row.value), after = JSON.parse(actual[index].value);
    detail = [...new Set([...Object.keys(before), ...Object.keys(after)])].filter(key => !isDeepStrictEqual(before[key], after[key])).join(',');
  }
  console.error(`${name}: ${phase} differs at ${row.kind} ${row.owner} ${detail}`);
  throw new Error(`unsupported operation: ${phase} drift`);
}

async function schemaState(client: Knex) {
  return (await client.raw(`SELECT 'column' AS kind, c.relname AS owner, a.attname AS key,
      json_build_array(format_type(a.atttypid, a.atttypmod), a.attnotnull, pg_get_expr(d.adbin,d.adrelid))::text AS value
    FROM pg_class c JOIN pg_attribute a ON a.attrelid=c.oid
    LEFT JOIN pg_attrdef d ON d.adrelid=c.oid AND d.adnum=a.attnum
    WHERE c.relnamespace=current_schema()::regnamespace AND c.relkind='r' AND a.attnum>0 AND NOT a.attisdropped
    UNION ALL SELECT 'index',tablename,indexname,indexdef FROM pg_indexes WHERE schemaname=current_schema()
    UNION ALL SELECT 'constraint',conrelid::regclass::text,conname,pg_get_constraintdef(oid) FROM pg_constraint WHERE connamespace=current_schema()::regnamespace
    UNION ALL SELECT 'collection',name,'',document::jsonb::text FROM ${metadataTable}
    ORDER BY 1,2,3`)).rows;
}

function stockFieldPatch(before: Metadata, after: Metadata): Statement | undefined {
  const { fields: original, optimisticLock: oldLock, ...oldDocument } = JSON.parse(before.document);
  const { fields: updated, optimisticLock: newLock, ...newDocument } = JSON.parse(after.document);
  const relationsAdded = !Object.hasOwn(oldDocument, 'relations') && isDeepStrictEqual(newDocument.relations, {});
  const relationsRemoved = !Object.hasOwn(newDocument, 'relations') && isDeepStrictEqual(oldDocument.relations, {});
  if (relationsAdded) oldDocument.relations = {};
  if (relationsRemoved) delete oldDocument.relations;
  if (!isDeepStrictEqual(oldDocument, newDocument)) {
    const keys = [...new Set([...Object.keys(oldDocument), ...Object.keys(newDocument)])].filter(key => !isDeepStrictEqual(oldDocument[key], newDocument[key]));
    throw new Error(`unsupported operation: ${before.name} metadata change: ${keys.join(',')}`);
  }
  const removed = Object.keys(original).filter(key => !Object.hasOwn(updated, key));
  const added = Object.fromEntries(Object.entries(updated).filter(([key]) => !Object.hasOwn(original, key)));
  const changed = Object.keys(updated).filter(key => Object.hasOwn(original, key) && !isDeepStrictEqual(original[key], updated[key]));
  const lockChanged = !isDeepStrictEqual(oldLock, newLock);
  if (!removed.length && !Object.keys(added).length && !lockChanged && !changed.length && !relationsAdded && !relationsRemoved) return;
  const parameters: Scalar[] = [before.name, JSON.stringify(removed), JSON.stringify(added)];
  let document = 'document::jsonb', guard = '';
  if (lockChanged) {
    document = newLock === undefined ? `(document::jsonb - 'optimisticLock')` : `jsonb_set(document::jsonb, '{optimisticLock}', $5::jsonb)`;
    guard = ` AND (document::jsonb->'optimisticLock') IS NOT DISTINCT FROM $4::jsonb`;
    parameters.push(JSON.stringify(oldLock) ?? null);
    if (newLock !== undefined) parameters.push(JSON.stringify(newLock));
  }
  if (relationsAdded) document = `('{"relations":{}}'::jsonb || ${document})`;
  if (relationsRemoved) document = `(CASE WHEN document::jsonb->'relations' = '{}'::jsonb THEN ${document} - 'relations' ELSE ${document} END)`;
  let fieldPatch = '$3::jsonb';
  if (changed.length) {
    const previous = parameters.push(JSON.stringify(Object.fromEntries(changed.map(key => [key, original[key]]))));
    const next = parameters.push(JSON.stringify(Object.fromEntries(changed.map(key => [key, updated[key]]))));
    guard += ` AND NOT EXISTS (SELECT 1 FROM jsonb_each($${previous}::jsonb) AS old WHERE document::jsonb->'fields'->old.key IS DISTINCT FROM old.value)`;
    fieldPatch += ` || $${next}::jsonb`;
  }
  return {
    ...statement(`UPDATE ${metadataTable} SET document=jsonb_set(${document}, '{fields}',
      ((document::jsonb->'fields') - ARRAY(SELECT jsonb_array_elements_text($2::jsonb))) || ${fieldPatch})::text,
      revision=revision+1, updated_at=CURRENT_TIMESTAMP WHERE name=$1 AND jsonb_typeof(document::jsonb->'fields')='object'
      AND NOT EXISTS (SELECT 1 FROM jsonb_array_elements_text($2::jsonb) AS removed(key) WHERE document::jsonb->'fields'->key IS NULL)
      AND NOT EXISTS (SELECT 1 FROM jsonb_object_keys($3::jsonb) AS added(key) WHERE document::jsonb->'fields'->key IS NOT NULL)${guard}`,
      parameters),
    requireRow: true,
  };
}

function captureFieldPatch(before: Metadata, after: Metadata): Statement | undefined {
  const initial = JSON.parse(before.document);
  const changed = JSON.parse(after.document);
  const oldField = initial.fields[deliveryReference];
  const newField = changed.fields[deliveryReference];
  const patch: Record<string, unknown> = {};
  const removed: string[] = [];
  for (const key of new Set([...Object.keys(oldField), ...Object.keys(newField)])) {
    if (isDeepStrictEqual(oldField[key], newField[key])) continue;
    if (key !== 'nullable' && key !== 'length') throw new Error(`Unsupported delivery reference metadata change: ${key}`);
    if (Object.hasOwn(newField, key)) patch[key] = newField[key];
    else removed.push(key);
  }
  initial.fields[deliveryReference] = newField;
  if (!isDeepStrictEqual(initial, changed)) throw new Error(`Unsupported modification of existing collection metadata for ${before.name}`);
  const path = `'{fields,${deliveryReference}}'`;
  const field = `document::jsonb #> ${path}`;
  const target = removed.reduce((result, key) => `${result} - '${key}'`, field);
  return {
    ...statement(`UPDATE ${metadataTable}
      SET document = jsonb_set(document::jsonb, ${path}, ((${target}) || $1::jsonb), false)::text,
          revision = revision + 1, updated_at = CURRENT_TIMESTAMP
      WHERE name = $2 AND ${field} ->> 'type' = 'string'`, [JSON.stringify(patch), before.name]),
    requireRow: true,
  };
}

function identity(task: TaskIdentity & { packageName?: string }, legacyChecksum?: string) {
  return { name: task.name, checksum: task.checksum, legacyChecksum, packageName: named ? task.packageName : undefined };
}

async function legacyChecksums(kind: string, tasks: readonly TaskIdentity[]) {
  const directory = join(root, 'dist', 'database', kind);
  const checksums = new Map<string, string>();
  const manifest = await readTaskManifest(directory);
  if (!manifest) return checksums;
  const sources = new Map(tasks.map((task) => [task.name, task.checksum]));
  for (const file of manifest.keys()) {
    const path = join(directory, file);
    const name = basename(file, extname(file));
    const { checksum, legacyChecksum } = resolveTaskChecksum(path, await readFile(path, 'utf8'), manifest);
    if (!legacyChecksum || checksum !== sources.get(name) || checksums.has(name)) {
      throw new Error(`${path}: compiled database task does not match its source`);
    }
    checksums.set(name, legacyChecksum);
  }
  if (checksums.size !== sources.size) throw new Error(`${directory}: missing compiled database tasks`);
  return checksums;
}

async function sourceDirectory(directory: string) {
  try {
    await access(directory);
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code !== 'ENOENT' || kinds.length > 0) throw error;
    return { directory, packageName, extensions: ['.ts'] };
  }
  for (const entry of await readdir(directory, { withFileTypes: true })) {
    if (!entry.isFile() || entry.name.startsWith('.') || entry.name.endsWith('.md')) continue;
    if (!entry.name.endsWith('.ts') || entry.name.endsWith('.d.ts')) throw new Error(`Unsupported database task ${join(directory, entry.name)}`);
  }
  return { directory, packageName, extensions: ['.ts'] };
}

function statement(sql: string, parameters: readonly unknown[] = []): Statement {
  const values = parameters.map((value) => {
    if (value instanceof RuntimeDate) return value;
    if (typeof value === 'boolean') return pg ? value : Number(value);
    if (value === null || typeof value === 'string' || typeof value === 'number' && Number.isFinite(value)) return value;
    throw new Error(`Unsupported binding type ${typeof value} for ${sql}`);
  });
  return { sql, parameters: values };
}

function sameRow(a: Metadata, b: Metadata) {
  return a.document === b.document && a.revision === b.revision;
}

function sameMetadata(a: Map<string, Metadata>, b: Map<string, Metadata>) {
  return a.size === b.size && [...a].every(([name, row]) => b.has(name) && sameRow(row, b.get(name)!));
}

function restricted<T extends object>(target: T, label: string): T {
  return new Proxy(target, {
    get(object, key, receiver) {
      if (!Object.hasOwn(object, key)) throw new Error(`${label}: unsupported operation ${String(key)}`);
      return Reflect.get(object, key, receiver);
    },
  });
}

type SeedMode = 'oneShot' | 'perInsert' | 'earlyReturn';

async function captureSeed(
  name: string,
  run: typeof seeds[number]['seed']['run'],
  connection: DatabaseConnection,
  knex: Knex,
  mode: SeedMode,
): Promise<Step[]> {
  const adapter = connection.query;
  const oneShot = mode === 'oneShot';
  let pending: { table: string; guard: Statement } | undefined;
  const steps: Step[] = [];
  const query = restricted({
    selectFrom(table: string) {
      if (oneShot) throw new Error(`${name}: one-shot seeds cannot read from the database`);
      let select = adapter.selectFrom(table);
      let hasWhere = false;
      const builder = restricted({
        select(field: string) { select = select.select(field); return builder; },
        selectAll() { select = select.selectAll(); return builder; },
        where(field: string, operator: string, value: Scalar) {
          if (operator !== '=' || value === null) throw new Error(`${name}: unsupported seed predicate`);
          hasWhere = true;
          select = select.where(field, '=', value);
          return builder;
        },
        async executeTakeFirst() {
          if (!hasWhere || pending) throw new Error(`${name}: expected an identity lookup before each insert`);
          const { sql, parameters } = select.limit(1).compile();
          pending = { table, guard: statement(pg ? knex.client.positionBindings(sql) : sql, parameters) };
          return undefined;
        },
      }, `${name} seed lookup`);
      return builder;
    },
    insertInto(table: string) {
      return restricted({
        values(input: Record<string, unknown> | Record<string, unknown>[]) {
          const records = Array.isArray(input) ? input : [input];
          if (!records.length || records.some((record) => !record || !Object.keys(record).length)) {
            throw new Error(`${name}: expected seed records`);
          }
          return restricted({
            async execute() {
              if (!oneShot && (!pending || (mode === 'perInsert' || steps.length === 0) && table !== pending.table)) {
                throw new Error(`${name}: expected a matching identity lookup for ${table}`);
              }
              if (mode !== 'perInsert') {
                for (const record of records) {
                  for (const [field, value] of Object.entries(record)) {
                    if (value instanceof Date) {
                      const definition = await connection.collections.get(table);
                      const type = definition?.fields?.find((item) => item.name === field)?.type;
                      if (definition && !type) throw new Error(`${name}: unknown temporal field ${table}.${field}`);
                      record[field] = runtimeDate(knex, type ?? 'datetime');
                    }
                  }
                }
              }
              const insert = adapter.insertInto(table).values(input);
              const sql = await captureInsert(knex, () => insert.execute());
              if (mode === 'earlyReturn' && steps.length) {
                steps[0].exec.push(sql);
              } else {
                steps.push({ unless: pending?.guard, exec: [sql] });
              }
              if (mode !== 'earlyReturn') pending = undefined;
            },
          }, `${name} seed insert`);
        },
      }, `${name} seed values`);
    },
  }, `${name} seed query`);
  await run(restricted({ query }, `${name} seed context`) as unknown as Parameters<typeof run>[0]);
  if (mode === 'perInsert' && pending || steps.length === 0 || oneShot && steps.length !== 1) {
    throw new Error(`${name}: incomplete seed operations`);
  }
  return steps;
}

function runtimeDate(knex: Knex, type: string) {
  if (pg) {
    switch (type) {
      case 'datetime': return knex.raw('?::text::timestamp', [new RuntimeDate(type)]);
      case 'datetimeTz': return knex.raw('CURRENT_TIMESTAMP(3)');
      case 'date': return knex.raw('?::text::date', [new RuntimeDate(type)]);
      case 'time': return knex.raw('?::text::time', [new RuntimeDate(type)]);
      default: throw new Error(`new Date() requires a temporal field, got ${type}`);
    }
  }
  // Match the upstream SQLite temporal encodings. A datetime is a local wall-clock value.
  switch (type) {
    case 'datetime': return knex.raw("strftime('%Y-%m-%dT%H:%M:%f', 'now', 'localtime')");
    case 'datetimeTz': return knex.raw("strftime('%Y-%m-%dT%H:%M:%fZ', 'now')");
    case 'date': return knex.raw("date('now', 'localtime')");
    case 'time': return knex.raw("strftime('%H:%M:%f', 'now', 'localtime')");
    default: throw new Error(`new Date() requires a temporal field, got ${type}`);
  }
}

// Execute the upstream insert builder up to the driver boundary so field encoders
// produce the same bindings as the original seed. Replay the result with its guard.
async function captureInsert(knex: Knex, execute: () => Promise<unknown>): Promise<Statement> {
  const intercepted = new Error('Seed insert captured');
  let captured: Statement | undefined;
  const record = (query: { sql: string; bindings?: readonly unknown[] }) => {
    if (!/^insert into /i.test(query.sql)) return;
    captured = statement(query.sql, query.bindings);
    throw intercepted;
  };
  knex.on('query', record);
  try {
    await execute();
  } catch (error) {
    if (error !== intercepted || !captured) throw error;
    return captured;
  } finally {
    knex.off('query', record);
  }
  throw new Error(`Seed insert did not generate a ${dialect} INSERT`);
}

// A one-shot seed is a single literal insert. Conditional seeds can guard each insert
// individually or return early to guard an entire sequence of literal inserts.
async function validateSeed(file: string): Promise<SeedMode> {
  const source = ts.createSourceFile(file, await readFile(file, 'utf8'), ts.ScriptTarget.Latest, true);
  const allowed = new Set<ts.Node>();
  const lookupVariables = new Map<string, Set<ts.Node>>();
  const error = () => new Error(`${file}: expected a literal one-shot insert or inserts guarded by a negated executeTakeFirst()`);
  const unwrap = (node: ts.Expression): ts.Expression => ts.isParenthesizedExpression(node) ? unwrap(node.expression) : node;
  const awaited = (node: ts.Expression, method: string) => {
    node = unwrap(node);
    if (!ts.isAwaitExpression(node)) return undefined;
    const call = unwrap(node.expression);
    return ts.isCallExpression(call) && ts.isPropertyAccessExpression(call.expression) && call.expression.name.text === method ? call : undefined;
  };
  let mode: SeedMode = 'perInsert';
  let earlyReturn: ts.IfStatement | undefined;
  const literalInsert = (statement: ts.Statement) => {
    const execute = ts.isExpressionStatement(statement) ? awaited(statement.expression, 'execute') : undefined;
    return execute && isLiteralInsert(execute) ? execute : undefined;
  };
  function findRun(node: ts.Node) {
    if (ts.isMethodDeclaration(node) && ts.isIdentifier(node.name) && node.name.text === 'run' && node.body) {
      const statements = node.body.statements;
      if (statements.length === 1) {
        const insert = literalInsert(statements[0]);
        if (insert) {
          if (mode !== 'perInsert') throw error();
          mode = 'oneShot';
          allowed.add(insert);
        }
      } else if (statements.length >= 3) {
        const [declaration, guard, ...writes] = statements;
        if (ts.isVariableStatement(declaration) && declaration.declarationList.flags & ts.NodeFlags.Const &&
            declaration.declarationList.declarations.length === 1 && ts.isIfStatement(guard) && !guard.elseStatement &&
            ts.isReturnStatement(guard.thenStatement) && !guard.thenStatement.expression) {
          const { name, initializer } = declaration.declarationList.declarations[0];
          const operand = unwrap(guard.expression);
          const lookup = initializer && awaited(initializer, 'executeTakeFirst');
          const inserts = writes.map(literalInsert);
          if (lookup && ts.isIdentifier(name) && ts.isIdentifier(operand) && name.text === operand.text &&
              inserts.every((insert) => insert !== undefined)) {
            if (mode !== 'perInsert') throw error();
            mode = 'earlyReturn';
            earlyReturn = guard;
            lookupVariables.set(name.text, new Set([name, operand]));
            allowed.add(lookup);
            for (const insert of inserts) allowed.add(insert!);
          }
        }
      }
    }
    ts.forEachChild(node, findRun);
  }
  findRun(source);
  function markGuards(node: ts.Node) {
    if (ts.isIfStatement(node) && node !== earlyReturn) {
      const condition = unwrap(node.expression);
      if (node.elseStatement || !ts.isPrefixUnaryExpression(condition) || condition.operator !== ts.SyntaxKind.ExclamationToken) throw error();
      const operand = unwrap(condition.operand);
      let lookup = awaited(operand, 'executeTakeFirst');
      if (ts.isIdentifier(operand) && ts.isBlock(node.parent)) {
        const preceding = node.parent.statements[node.parent.statements.indexOf(node) - 1];
        if (preceding && ts.isVariableStatement(preceding) && preceding.declarationList.flags & ts.NodeFlags.Const &&
            preceding.declarationList.declarations.length === 1) {
          const { name, initializer } = preceding.declarationList.declarations[0];
          if (ts.isIdentifier(name) && name.text === operand.text && initializer) {
            lookup = awaited(initializer, 'executeTakeFirst');
            const references = lookupVariables.get(name.text) ?? new Set();
            references.add(name).add(operand);
            lookupVariables.set(name.text, references);
          }
        }
      }
      const body = ts.isBlock(node.thenStatement) && node.thenStatement.statements.length === 1 ? node.thenStatement.statements[0] : node.thenStatement;
      const insert = ts.isExpressionStatement(body) ? awaited(body.expression, 'execute') : undefined;
      if (!lookup || !insert) throw error();
      allowed.add(lookup);
      allowed.add(insert);
    }
    ts.forEachChild(node, markGuards);
  }
  markGuards(source);
  function checkCalls(node: ts.Node) {
    if (ts.isIdentifier(node)) {
      const references = lookupVariables.get(node.text);
      if (references && !references.has(node)) throw error();
    }
    if (ts.isCallExpression(node) && ts.isPropertyAccessExpression(node.expression) &&
        ['executeTakeFirst', 'execute'].includes(node.expression.name.text) && !allowed.has(node)) throw error();
    ts.forEachChild(node, checkCalls);
  }
  checkCalls(source);
  return mode;
}

function isLiteralInsert(execute: ts.CallExpression): boolean {
  const values = (execute.expression as ts.PropertyAccessExpression).expression;
  if (!ts.isCallExpression(values) || !ts.isPropertyAccessExpression(values.expression) || values.expression.name.text !== 'values') return false;
  const insert = values.expression.expression;
  if (!ts.isCallExpression(insert) || !ts.isPropertyAccessExpression(insert.expression) || insert.expression.name.text !== 'insertInto' ||
      !ts.isIdentifier(insert.expression.expression) || insert.expression.expression.text !== 'query' ||
      insert.arguments.length !== 1 || !ts.isStringLiteral(insert.arguments[0]) || execute.arguments.length !== 0 || values.arguments.length !== 1) return false;
  const input = values.arguments[0];
  const records = ts.isArrayLiteralExpression(input) ? input.elements : [input];
  return records.length > 0 && records.every((record) => ts.isObjectLiteralExpression(record) && record.properties.length > 0 && record.properties.every((property) => {
    if (!ts.isPropertyAssignment(property) || !ts.isIdentifier(property.name) && !ts.isStringLiteral(property.name)) return false;
    const value = property.initializer;
    return ts.isStringLiteral(value) || ts.isNumericLiteral(value) ||
      ts.isPrefixUnaryExpression(value) && value.operator === ts.SyntaxKind.MinusToken && ts.isNumericLiteral(value.operand) ||
      value.kind === ts.SyntaxKind.NullKeyword || value.kind === ts.SyntaxKind.TrueKeyword || value.kind === ts.SyntaxKind.FalseKeyword ||
      ts.isNewExpression(value) && ts.isIdentifier(value.expression) && value.expression.text === 'Date' && value.arguments?.length === 0;
  }));
}
