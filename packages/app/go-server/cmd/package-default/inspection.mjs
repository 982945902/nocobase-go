import { randomBytes } from 'node:crypto';
import { mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join as inspectionPath } from 'node:path';
import { withAppInstance } from './node_modules/@nocobase/app-cli/dist/command/lifecycle.js';
import { createDefaultCommandContext } from './node_modules/@nocobase/app-cli/dist/default-context.js';
import { planAppDatabaseTasks, resolveDatabaseConfig } from './node_modules/@nocobase/app-server/dist/database/index.js';

async function withPostgresInspection(connection, use) {
  const storageDir = await mkdtemp(inspectionPath(tmpdir(), 'nocobase-inspection-'));
  try {
    const context = createDefaultCommandContext({ rootDir: process.cwd(), storageDir });
    let originalDatabase;
    return await withAppInstance({
      loadRuntime: () => context.loadRuntime({ prepareDatabaseDrivers: false }),
      async createApp(runtime) {
        const database = runtime.config.get('database');
        const name = database.default;
        const source = database.connections[name];
        if (!source) throw new Error('PostgreSQL inspection requires a default connection');
        originalDatabase = database;
        const secondary = Object.entries(database.connections).filter(([key]) => key !== name);
        const isolated = secondary.map(([key, definition], index) => [key, {
          ...connection, dialect: 'postgres', schema: `inspection_${index}`, schemaManagement: definition.schemaManagement,
          migrations: { autoRun: false }, seeds: { autoRun: false },
        }]);
        const logging = runtime.config.get('logging');
        const quiet = { transport: undefined, level: 'error', file: { enabled: false } };
        runtime.config.overrideRuntimeValues({
          database: await resolveDatabaseConfig({
            default: name,
            migrations: { ...database.migrations, autoRun: true },
            seeds: { ...database.seeds, autoRun: true },
            connections: { ...Object.fromEntries(isolated), [name]: {
              ...connection, dialect: 'postgres', schemaManagement: source.schemaManagement,
              migrations: { ...source.migrations, autoRun: true },
              seeds: { ...source.seeds, autoRun: true },
            } },
          }),
          logging: {
            ...logging, ...quiet, console: { ...logging?.console, enabled: true },
            loggers: Object.fromEntries(Object.entries(logging?.loggers ?? {}).map(([key, logger]) => [key, { ...logger, ...quiet }])),
          },
          queue: {}, jobs: {}, 'realtime.broker': { adapter: 'inMemory' },
          ...(runtime.config.get('auth') ? { 'auth.secret': randomBytes(32).toString('hex') } : {}),
        });
        return context.createApp(runtime);
      },
    }, async (app, runtime) => {
      await app.start();
      return use(app, runtime, originalDatabase);
    });
  } finally {
    await rm(storageDir, { recursive: true, force: true });
  }
}
