// Run from the Go module with an Oracle-enabled Default template deployment.
// Create an empty reference account in a private Oracle Free 23 PDB. Grant
// CREATE SESSION, CREATE TABLE, CREATE SEQUENCE, CREATE TRIGGER, CREATE VIEW,
// and quota on USERS. Recreate the reference account before another capture.
// The private connection file supplies username, password, serviceName and port.
// The Oracle listener must be on 127.0.0.1.
// node internal/stockoracle/cmd/generate/main.mjs /path/to/dist/cli/index.js /path/to/reference.json
import { spawnSync } from 'node:child_process';
import { mkdtemp, readFile, realpath, rename, rm, writeFile } from 'node:fs/promises';
import { createRequire } from 'node:module';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const here = new URL('.', import.meta.url);
const packageDir = fileURLToPath(new URL('../../', here));
const referenceDir = join(packageDir, 'reference');
const json = async (path) => JSON.parse(await readFile(path, 'utf8'));

async function main() {
  if (process.argv.length !== 4) throw new Error('Expected the Default dist CLI path and a private local Oracle connection file');
  const cli = resolve(process.argv[2]);
  const deployment = dirname(dirname(cli));
  const app = await json(join(deployment, 'package.json'));
  const catalog = await json(join(packageDir, '../stockdb/baseline.json'));
  if (app.name !== '@nocobase/app-template-default' || app.version !== catalog.appVersion) {
    throw new Error(`Expected a built Default template at ${catalog.appVersion}`);
  }
  const { username, password, port, serviceName } = await json(process.argv[3]);
  if (typeof username !== 'string' || !username || typeof password !== 'string' || !password ||
      !Number.isInteger(port) || port < 1 || port > 65535 || typeof serviceName !== 'string' || !/^[A-Za-z0-9_.-]+$/.test(serviceName)) {
    throw new Error('Invalid local reference connection settings');
  }
  const host = '127.0.0.1';
  if (!app.dependencies?.['@nocobase/db-oracle']) throw new Error('Build the Default deployment with its upstream Oracle driver enabled');
  const driverManifest = await realpath(join(deployment, 'node_modules/@nocobase/db-oracle/package.json'));
  const oracle = createRequire(driverManifest)('oracledb');
  const work = await mkdtemp(join(tmpdir(), 'stockoracle-generate-'));
  try {
    const db = await oracle.getConnection({ user: username, password, connectString: `${host}:${port}/${serviceName}` });
    try {
      const read = async (sql) => (await db.execute(sql, [], {
        outFormat: oracle.OUT_FORMAT_OBJECT,
        fetchTypeHandler: ({ dbType }) => dbType === oracle.DB_TYPE_CLOB ? { type: oracle.STRING } : undefined,
      })).rows;
      const [account] = await read(`SELECT oracle_maintained FROM user_users`);
      const [objects] = await read(`SELECT COUNT(*) AS count FROM user_objects`);
      if (account.ORACLE_MAINTAINED !== 'N' || objects.COUNT !== 0) {
        throw new Error('Reference must be a fresh Oracle application user with no schema objects');
      }
      const capture = join(work, 'ddl.jsonl');
      const config = join(work, 'config.yml');
      // JSON is a subset of YAML. Keep the fixture credentials out of argv.
      await writeFile(config, JSON.stringify({ database: { default: 'main', connections: {
        main: { dialect: 'oracle', schemaManagement: 'managed', host, port, serviceName, username, password },
      } } }), { mode: 0o600 });
      const result = spawnSync(process.execPath, ['--preserve-symlinks', '--import', new URL('capture.mjs', here).href, cli,
        'db', 'apply', '--no-collections', '--json'], {
        cwd: work,
        stdio: 'inherit',
        env: {
          PATH: process.env.PATH,
          APP_CONFIG_FILE: config,
          APP_STORAGE_DIR: join(work, 'storage'),
          STOCKORACLE_DRIVER: driverManifest,
          STOCKORACLE_CAPTURE: capture,
        },
      });
      if (result.error) throw result.error;
      if (result.status !== 0) throw new Error('The original Default CLI failed to apply the Oracle schema');

      const statements = (await readFile(capture, 'utf8')).trimEnd().split('\n').map((line) => JSON.parse(line));
      const inventory = await readFile(join(referenceDir, 'objects.sql'), 'utf8');
      const { rows: objectsAfter } = await db.execute(inventory);
      const schema = objectsAfter.map(([type, name, table, status]) => {
        if (status !== 'VALID') throw new Error(`Oracle reference has an invalid ${type}: ${name}`);
        return { type, name, table: table ?? '', sql: '' };
      });
      const migrations = await read(`SELECT "id", "package_name" AS "package", "name", "batch", "checksum"
        FROM "__nocobase_migrations" ORDER BY "id"`);
      const collections = await read(`SELECT "name", "document", "revision"
        FROM "__nocobase_collection_metadata" ORDER BY "name"`);
      const [{ revision: configRevision }] = await read(`SELECT "revision" FROM "config_meta" WHERE "id" = 'store'`);
      const taskByName = new Map(catalog.migrations.map((entry) => [entry.name, entry]));
      if (migrations.length !== taskByName.size || migrations.some((entry) => {
        const expected = taskByName.get(entry.name);
        return !expected || expected.package !== entry.package || expected.checksum !== entry.checksum || entry.batch !== 1;
      })) throw new Error('Oracle migration history differs from the upstream Default template catalog');
      if (!schema.length || !statements.length || !collections.length || configRevision !== 0 || collections.some(
        ({ name, document, revision }) => JSON.parse(document).name !== name || revision < 1,
      )) throw new Error('Incomplete Oracle stock schema or metadata');
      const output = { version: catalog.version, appVersion: app.version, schema, migrations, collections, configRevision, statements };
      const outputDir = await mkdtemp(join(referenceDir, '.stockoracle-baseline-'));
      try {
        const candidate = join(outputDir, 'baseline.json');
        await writeFile(candidate, JSON.stringify(output, null, 2) + '\n');
        await rename(candidate, join(referenceDir, 'baseline.json'));
      } finally {
        await rm(outputDir, { recursive: true, force: true });
      }
    } finally {
      await db.close();
    }
  } finally {
    await rm(work, { recursive: true, force: true });
  }
}

await main();
