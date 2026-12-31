// Invoked only by TestPostgresBackupInterop with test-owned databases and paths.
import { dirname } from 'node:path';
import { pathToFileURL } from 'node:url';

const [entry, operation, host, username, database, schema, root, archive,
  pgDump, pgRestore, psql, packageName, name, checksum] = process.argv.slice(2);
const migrationSchema = schema || 'public';
const connection = {
  name: 'main', dialect: 'postgres', schemaManagement: 'managed',
  host, username, database, schema: schema || undefined,
  async readMigrations(reader) {
    const history = [];
    const table = { schema: migrationSchema, name: '__nocobase_migrations' };
    for await (const row of reader.readRows(table, ['package_name', 'name', 'checksum'])) {
      history.push({ packageName: row.package_name, name: row.name, checksum: row.checksum });
    }
    return history;
  },
  async readMigrationCatalog() {
    return [{ packageName, name, checksum }];
  },
  async *readFileReferences(reader) {
    for await (const row of reader.readRows({ schema: migrationSchema, name: 'items' }, ['disk', 'key'])) {
      yield { disk: row.disk, key: row.key };
    }
  },
};

let failure = 4; // Load the original entry point.
try {
  const original = await import(pathToFileURL(entry).href);
  const target = {
    appName: 'pg-interop', appVersion: '1.0.0', connections: [connection],
    disks: [{ name: 'local', driver: 'fs', root }], keyFingerprints: [],
    tools: { pgDump, pgRestore, psql },
    async withStoppedApp(operation) {
      await original.assertBackupDatabasesIdle([connection]);
      return operation();
    },
  };
  const tmpDir = dirname(archive);
  if (operation === 'create') {
    failure = 1;
    await original.createBackup(target, { output: archive, online: false, tmpDir });
  } else if (operation === 'restore') {
    failure = 2;
    if (!(await original.verifyBackup(archive, { target, tmpDir })).ok) process.exit(2);
    failure = 3;
    const result = await original.restoreBackup(archive, target, { tmpDir });
    if (result.connections[0]?.status !== 'restored' || result.disks[0]?.status !== 'restored' || result.missingFiles.length) {
      process.exitCode = 3;
    }
  } else {
    process.exitCode = 4;
  }
} catch {
  process.exitCode = failure;
}
