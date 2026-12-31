import { installExplorer } from 'nocobase-tsroutes:bridge';
import { loggingToken } from '@nocobase/app-server/logging';
import { CollectionRegistry } from 'nocobase-tsroutes:db-registry';
import { BaseSchemaInspector } from 'nocobase-tsroutes:db-inspector';
import { PostgresSchemaInspector } from 'nocobase-tsroutes:db-postgres';
// The host enforces the query deadline while the isolate is suspended.
const deadlines = new WeakMap();
let currentOutput;
export function setTimeout(callback, delay) {
  const key = currentOutput();
  deadlines.set(key, { callback, delay });
  return key;
}
export function clearTimeout(key) { deadlines.delete(key); }

class Inspector extends BaseSchemaInspector {
  constructor(name, dialect, read) {
    super(name, dialect);
    this.read = read;
  }
  async inspectCollection({ tableName }) {
    return (await this.read({ kind: 'physical', table: tableName })) ?? undefined;
  }
  inspectCollectionSummaries({ tableNamePrefixes }, after, limit) {
    return this.read({ kind: 'list', prefixes: tableNamePrefixes, after, limit });
  }
}

class PostgresInspector extends PostgresSchemaInspector {
  constructor(name, read) {
    super({ connectionName: name, resolveClient: async () => read });
    this.read = read;
  }
  async findCollection(read, { tableName }) {
    return (await read({ kind: 'physical', table: tableName })) ?? undefined;
  }
  inspectCollectionSummaries({ tableNamePrefixes }, after, limit) {
    return this.read({ kind: 'list', prefixes: tableNamePrefixes, after, limit });
  }
}

const pending = new Map();
function resume({ id, error, value, cancel }) {
  const task = pending.get(id);
  if (!task && cancel) return {};
  if (!task) throw new Error('Unknown inspection');
  pending.delete(id);
  if (error === 'timeout') deadlines.get(task.output)?.callback();
  if (error || cancel) task.reject(Object.assign(new Error('Schema read failed'), { code: error }));
  else task.resolve(value);
  return task.output;
}

function database(config, output) {
  currentOutput = output;
  globalThis.structuredClone ??= value => JSON.parse(JSON.stringify(value));
  return { connection(name) {
    const options = config.connections[name];
    if (!options) throw new Error('Unknown database');
    const read = request => new Promise((resolve, reject) => {
      const result = __nocobaseHost('explorer.read', { connection: name, timeout: deadlines.get(output()).delay, ...request });
      if (Object.hasOwn(result, 'error')) throw new Error('Inspection unavailable');
      pending.set(result.value, { resolve, reject, output: output() });
    });
    let metadata;
    const metadataStore = {
      initialize() { return metadata ??= read({ kind: 'metadata' }); },
      async list({ cursor = 0, limit }) {
        const { items } = await this.initialize();
        const start = Number(cursor), end = start + limit;
        return { items: items.slice(start, end), nextCursor: end < items.length ? String(end) : undefined };
      },
      async get(key) {
        const { stored } = await this.initialize();
        if (stored?.document.name === key) return stored;
      },
    };
    const collections = new CollectionRegistry({ metadataStore, naming: options.naming,
      inspector: options.dialect === 'postgres' ? new PostgresInspector(name, read) : new Inspector(name, options.dialect, read),
      transactional: true });
    return { collections, collectionMetadata: metadataStore };
  } };
}
const logging = { getLogger: () => ({
  warn({ event, code, cause, connection }, message) {
    console.warn(message, event, code, cause, connection);
  },
}) };
installExplorer({ database, resume, loggingToken, logging });
