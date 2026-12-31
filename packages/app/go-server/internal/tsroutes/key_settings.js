import { AppConfigRevisionConflictError } from '@nocobase/app-server/config';
import { ApiError } from 'nocobase-tsroutes:bridge';

let snapshot = { revision: '0', storeEnabled: false, items: [] };
const conflicts = new WeakMap();

function call(method, payload = {}) {
  const { value, error } = __nocobaseHost(`apiKeys.settings.${method}`, payload);
  if (error !== undefined) throw new Error('API key configuration unavailable');
  if (!value.error) return value;
  const { code: httpStatus, ...problem } = value.error;
  const apiError = new ApiError({ ...problem, httpStatus });
  if (problem.reason !== 'CONFIG_REVISION_CONFLICT') throw apiError;
  const conflict = new AppConfigRevisionConflictError(problem.metadata.current);
  conflicts.set(conflict, apiError);
  throw conflict;
}

export function refreshKeySettings() {
  snapshot = call('read');
}

function provenance(path) {
  return snapshot.items.find(item => item.path === path);
}

export function keySettings(base) {
  return {
    ...base,
    get(path) {
      if (path !== 'apiKeys') {
        const item = provenance(path);
        return item ? item.value : base.get(path);
      }
      const section = { ...base.get('apiKeys') };
      for (const item of snapshot.items) {
        section[item.path.slice('apiKeys.'.length)] = item.value;
      }
      return section;
    },
    items: () => snapshot.items,
    provenance: path => provenance(path) ?? base.provenance?.(path),
    isStored: path => provenance(path)?.stored ?? false,
    layers() {
      const defaults = {}, file = {}, store = {};
      for (const item of snapshot.items) {
        const field = item.path.slice('apiKeys.'.length);
        const target = item.baseSource.source === 'deployment' ? file : defaults;
        target[field] = item.baseValue;
        if (item.stored) store[field] = item.storeValue;
      }
      return { defaults: { apiKeys: defaults }, file: { apiKeys: file }, store: { apiKeys: store } };
    },
    status: () => ({ store: { name: snapshot.storeEnabled ? 'database' : 'none' } }),
    revisions: () => ({ store: snapshot.revision }),
    async update(changes, { expectedRevision }) {
      const { snapshot: current, ...result } = call('update', { changes, expectedRevision });
      snapshot = current;
      return result;
    },
    async reload() { refreshKeySettings(); },
    async toApiError(error) { return conflicts.get(error) ?? base.toApiError?.(error); },
  };
}
