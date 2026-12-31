import { AppConfigRevisionConflictError } from '@nocobase/app-server/config';
import { ApiError } from 'nocobase-tsroutes:bridge';

function valueAt(values, key) {
  for (const part of key.split('.')) {
    if (values == null || !Object.hasOwn(values, part)) return undefined;
    values = values[part];
  }
  return values;
}

export function schedulerSettings(settings) {
  const { jobs, defaults, overrides, environment, store } = settings;
  const conflicts = new WeakMap();
  let scheduler = settings.scheduler;
  let snapshot = { revision: '0', items: [], store: {} };

  function call(method, payload = {}) {
    const result = __nocobaseHost(`scheduler.settings.${method}`, payload);
    if ('error' in result) throw new Error('Scheduler configuration unavailable');
    return checked(result.value);
  }

  function checked(value) {
    if (!value.error) return value;
    const { code: httpStatus, ...problem } = value.error;
    const error = new ApiError({ ...problem, httpStatus });
    if (problem.reason !== 'CONFIG_REVISION_CONFLICT') throw error;
    const conflict = new AppConfigRevisionConflictError(problem.metadata.current);
    conflicts.set(conflict, error);
    throw conflict;
  }

  function accept(current) {
    snapshot = current;
    scheduler = { ...settings.scheduler };
    for (const item of snapshot.items) {
      if (Object.hasOwn(item, 'value')) scheduler[item.path.slice('scheduler.'.length)] = item.value;
    }
  }

  function refresh(snapshot) {
    accept(snapshot === undefined ? call('read') : checked(snapshot));
  }

  return {
    config: {
      get(key) {
        if (typeof key !== 'string') return undefined;
        return valueAt({ scheduler, jobs }, key);
      },
      layers: () => ({ defaults, overrides, store: snapshot.store }),
      environmentVariableMappings: () => environment,
      loadedEnvironmentVariables: () => Object.keys(environment),
      items: () => snapshot.items,
      provenance: key => snapshot.items.find(item => item.path === key),
      isStored: key => snapshot.items.some(item => item.path === key && item.stored),
      status: () => ({ store, revision: snapshot.revision, pendingRestart: [], pendingRestartAll: [], errors: [] }),
      revisions: () => ({ store: snapshot.revision }),
      async update(changes, { expectedRevision }) {
        const { snapshot: current, ...result } = call('update', { changes, expectedRevision });
        accept(current);
        return result;
      },
      async reload() { refresh(); },
      async toApiError(error) { return conflicts.get(error); },
    },
    paths: {
      rootDir: settings.paths.rootDir,
      storage: name => name ? `${settings.paths.storage}/${name}` : settings.paths.storage,
    },
    refresh,
  };
}
