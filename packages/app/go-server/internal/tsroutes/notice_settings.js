import { isDeepStrictEqual } from 'node:util';
import { AppConfigRevisionConflictError } from '@nocobase/app-server/config';
import { ApiError } from 'nocobase-tsroutes:bridge';

const owned = new Set(['notification', 'mailers', 'push', 'auth', 'users', 'jobs']);

function at(value, path) {
  for (const segment of path.split('.')) {
    if (value == null || !Object.hasOwn(value, segment)) return undefined;
    value = value[segment];
  }
  return value;
}

function problem(error) {
  if (error instanceof ApiError) return error;
  const payload = error?.error ?? error;
  if (!payload?.status || !payload?.reason || !payload?.message) return undefined;
  const { code: httpStatus, ...options } = payload;
  return new ApiError({ ...options, httpStatus });
}

export function notificationSettings(call, base) {
  const subscriptions = new Map();
  let snapshot = {
    settings: { notification: { channels: {} } },
    items: [], groups: [], revision: '0', storeType: 'none',
    layers: { defaults: {}, file: {}, env: {}, store: {} },
  };
  let entries = new Map();
  let manifest = { sections: {} };
  let namespaces = new Set();
  let invocationBaseline = snapshot.settings;

  function invoke(method, value = {}) {
    try {
      return call('config.' + method, value);
    } catch (error) {
      throw problem(error) ?? error;
    }
  }

  function accept(current) {
    snapshot = current;
    entries = new Map(current.items.map(item => [item.path, item]));
    manifest = {
      sections: {
        notification: {
          writable: ['retry.maxAttempts', 'retry.intervalMs', 'rateLimits.*.max', 'rateLimits.*.windowMs'],
          readonly: [],
        },
        ...(current.pushInstalled ? { push: { writable: ['privateKey', 'contact'], readonly: [] } } : {}),
      },
    };
  }

  function refresh() {
    const previous = snapshot.settings;
    accept(invoke('read'));
    if (namespaces.size === 0) invocationBaseline = previous;
    for (const name of owned) {
      if (!isDeepStrictEqual(invocationBaseline[name], snapshot.settings[name])) namespaces.add(name);
      else namespaces.delete(name);
    }
  }

  async function notify() {
    const previous = invocationBaseline;
    const current = snapshot.settings;
    const changedNamespaces = [...namespaces];
    namespaces = new Set();
    invocationBaseline = current;
    await Promise.all(changedNamespaces.flatMap(namespace =>
      [...(subscriptions.get(namespace) ?? [])].map(listener =>
        listener({ previous: previous[namespace], current: current[namespace] }),
      ),
    ));
    return { changedNamespaces };
  }

  function get(path) {
    if (typeof path !== 'string') return undefined;
    if (path === 'config.store.type') return snapshot.storeType;
    if (path === 'config.store') return { ...base.get(path), type: snapshot.storeType };
    if (path === 'config') return { ...base.get(path), store: get('config.store') };
    const head = path.split('.')[0];
    return owned.has(head) ? at(snapshot.settings, path) : base.get(path);
  }

  function raw() {
    const settings = { ...base.raw() };
    for (const name of owned) delete settings[name];
    Object.assign(settings, snapshot.settings);
    settings.config = get('config');
    return settings;
  }

  return {
    refresh,
    get,
    raw,
    desired: raw,
    items: () => snapshot.items,
    manifest: () => manifest,
    namedEntries: () => snapshot.groups,
    provenance(path) {
      const describe = ({ source, sourceName, variable }) => ({ source, ...(sourceName && { sourceName }), ...(variable && { variable }) });
      const item = entries.get(path);
      if (path === undefined) return Object.fromEntries(snapshot.items.map(item => [item.path, describe(item)]));
      return item && describe(item);
    },
    isSensitive: path => entries.get(path)?.secret === true,
    isStored(path) {
      return entries.get(path)?.stored === true || snapshot.items.some(item => item.stored && item.path.startsWith(path + '.'));
    },
    layers() {
      const { defaults, file, env, store } = snapshot.layers;
      // Both views expose only safe values. The host resolves new secret markers after the real TS planner runs.
      return { defaults, file, deployment: [{ name: 'deployment', kind: 'file', values: file }], overrides: env, env, store };
    },
    revisions: () => ({ store: snapshot.revision }),
    status: () => ({
      revision: snapshot.revision,
      store: { name: snapshot.storeType, shared: snapshot.storeType === 'database' },
      pendingRestart: [], pendingRestartAll: [], errors: [], warnings: [],
    }),
    mergeDefaults(values) {
      if (typeof base.mergeDefaults === 'function') base.mergeDefaults(values);
    },
    subscribe(namespace, listener) {
      const listeners = subscriptions.get(namespace) ?? new Set();
      listeners.add(listener);
      subscriptions.set(namespace, listeners);
      return () => {
        listeners.delete(listener);
        if (!listeners.size) subscriptions.delete(namespace);
      };
    },
    async reload() {
      refresh();
      return notify();
    },
    async update(changes, { expectedRevision }) {
      const { snapshot: current, ...result } = invoke('update', { changes, expectedRevision });
      accept(current);
      for (const name of owned) {
        if (!isDeepStrictEqual(invocationBaseline[name], snapshot.settings[name])) namespaces.add(name);
        else namespaces.delete(name);
      }
      await notify();
      return result;
    },
    async toApiError(error) {
      if (error instanceof AppConfigRevisionConflictError) {
        return new ApiError({
          status: 'ABORTED', reason: 'CONFIG_REVISION_CONFLICT', domain: 'config', httpStatus: 409,
          message: 'The configuration store revision changed. Read it and retry.',
          metadata: { current: error.current },
        });
      }
      const api = problem(error);
      return api?.domain === 'config' ? api : undefined;
    },
  };
}
