import { resolve } from './path.mjs';

const application = Symbol.for('@nocobase/app-cli.application');
const runtimes = new Map();
let pendingLifecycle = [];

export function setCommandRoot(root) {
  if (root) globalThis[application] = { location: { kind: 'deployment', root } };
}

function call(method, payload = {}) {
  if (typeof globalThis.__nocobaseHost !== 'function') {
    throw new Error('This command has no deployment application context.');
  }
  const response = globalThis.__nocobaseHost(method, payload);
  if (response.error !== undefined) throw new Error(response.error);
  return response.value;
}

async function lifecycle(method, scope) {
  if (!call(method, { scope })) return;
  return new Promise((resolve, reject) => pendingLifecycle.push({ resolve, reject }));
}

export function resumeLifecycle(errors) {
  const pending = pendingLifecycle;
  pendingLifecycle = [];
  if (pending.length !== errors.length) throw new Error('Invalid CLI lifecycle response.');
  pending.forEach(({ resolve, reject }, index) => {
    const error = errors[index];
    if (error) reject(new Error(error));
    else resolve();
  });
}

function freeze(value) {
  if (value !== null && typeof value === 'object') {
    Object.values(value).forEach(freeze);
    Object.freeze(value);
  }
  return value;
}

function configAccessor(values) {
  freeze(values);
  return Object.freeze({
    get(path) {
      let value = values;
      for (const key of path.split('.')) {
        if (value === null || typeof value !== 'object' || !Object.hasOwn(value, key)) return undefined;
        value = value[key];
      }
      return value;
    },
    raw: () => values,
  });
}

function appPaths(paths) {
  return Object.freeze({
    ...paths,
    root: (relative = '') => resolve(paths.rootDir, relative),
    server: (relative = '') => resolve(paths.serverDir, relative),
    database: (relative = '') => resolve(paths.databaseDir, relative),
    client: (relative = '') => resolve(paths.clientDir, relative),
    config: (relative = '') => resolve(paths.configDir, relative),
    storage: (relative = '') => resolve(paths.storageDir, relative),
  });
}

function createApp(runtime) {
  const state = runtimes.get(runtime);
  if (!state || state.app) throw new Error('The CLI application runtime is unavailable.');
  const { scope, services } = state;
  call('cli.app.create', { scope });
  const instances = new Map();
  const allowed = new Set(services);
  let registered = false;
  let stopped = false;
  let startup;
  let shutdown;
  const has = (token) => registered && !stopped && allowed.has(token?.name);
  const container = Object.freeze({
    has,
    resolve(token) {
      const service = token?.name;
      if (!has(token)) throw new Error(`Service "${service}" is not registered.`);
      if (!instances.has(service)) {
        const methods = call('cli.service.resolve', { scope, service });
        const instance = Object.create(null);
        for (const method of methods ?? []) {
          instance[method] = (...args) => call('cli.service.call', { scope, service, method, args });
        }
        instances.set(service, Object.freeze(instance));
      }
      return instances.get(service);
    },
    resolveIfCreated: (token) => has(token) ? instances.get(token.name) : undefined,
  });
  const app = Object.freeze({
    appName: runtime.appName,
    publicBasePath: runtime.publicBasePath,
    configurationFile: runtime.scope.configPath,
    paths: runtime.paths,
    config: runtime.config,
    container,
    registerProviders() {
      call('cli.app.registerProviders', { scope });
      registered = true;
    },
    start() {
      if (stopped) return Promise.reject(new Error('The CLI application is unavailable.'));
      return startup ??= lifecycle('cli.app.start', scope).then(() => { registered = true; });
    },
    shutdown() {
      return shutdown ??= (async () => {
        stopped = true;
        instances.clear();
        if (startup) await startup.catch(() => undefined);
        await lifecycle('cli.app.shutdown', scope);
      })();
    },
  });
  state.app = runtime.app = app;
  return app;
}

export function createDefaultCommandContext({ rootDir }) {
  return {
    rootDir,
    createApp,
    async loadRuntime(options) {
      if (options?.env !== undefined || options?.prepareDatabaseDrivers === true) {
        throw new Error('CLI application runtime overrides are unavailable.');
      }
      const metadata = call('cli.runtime.load');
      const { scope, appName, publicBasePath, internalBasePath, configurationFile, services } = metadata;
      const paths = appPaths(metadata.paths);
      const env = freeze(metadata.env);
      const runtime = {
        appName, publicBasePath, env, paths, config: configAccessor(metadata.config),
        mode: 'standalone',
        routing: Object.freeze({ name: appName, publicBasePath, internalBasePath }),
        scope: Object.freeze({
          mode: 'standalone', id: appName, appName, basePath: publicBasePath,
          rootDir: paths.rootDir, dataDir: paths.storageDir, clientDir: paths.clientDir,
          configPath: configurationFile || undefined, paths, env,
          async destroy() {
            if (runtimes.delete(runtime)) await lifecycle('cli.runtime.destroy', scope);
          },
        }),
      };
      runtimes.set(runtime, { scope, services });
      return runtime;
    },
  };
}

export async function closeOpenRuntimes(warn) {
  if (!runtimes.size) return;
  warn('The command left the application open; wrap it in withApp().');
  for (const [runtime, state] of runtimes) {
    try {
      try {
        await state.app?.shutdown();
      } finally {
        await runtime.scope.destroy();
      }
    } catch (error) {
      warn(`Closing the application failed: ${error.message}`);
    }
  }
}
