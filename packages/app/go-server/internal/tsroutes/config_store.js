import { createServiceToken } from '@nocobase/service-provider';
import { configStoreRegistryToken, configStoreToken, configNotifierToken,
  createConfigStoreRegistry, createConfigNotifierRegistry } from '@nocobase/app-server/config';
import { ApiError, installConfiguration } from 'nocobase-tsroutes:bridge';

export const driveManagerToken = createServiceToken('@nocobase/app-server/drive');

export function describeAudit(options) {
  if (options !== false) throw new Error('Only store-managed configuration audit is supported');
  return async (ctx, next) => {
    if (ctx.req.method !== 'PATCH' || !ctx.req.path.endsWith('/config/appearance')) throw new Error('Expected configuration update');
    await next();
  };
}

function call(method, payload = {}) {
  const result = __nocobaseHost('config.' + method, payload);
  if ('error' in result) throw new Error('Configuration store unavailable');
  if (result.value.error) throw new ApiError(result.value.error);
  return result.value;
}

function binary(key, data = null) {
  const result = __nocobaseHost('runtime.binary', key, data);
  if ('error' in result) throw new Error('Configuration asset unavailable');
  return result.value;
}

installConfiguration((container, settings) => {
  const registry = createConfigStoreRegistry();
  container.instance(configStoreRegistryToken, registry);
  const runtime = settings.config ?? {};
  const manifest = { sections: Object.fromEntries(Object.entries(settings.sections ?? {})
    .map(([section, writable]) => [section, { writable, readonly: [] }])) };
  let snapshot, hooks, notifier;
  function refresh() { snapshot = call('snapshot'); }
  const downloads = new WeakSet();
  let file;
  const disk = Object.freeze({
    async put(key, bytes) {
      if (bytes.byteOffset !== 0 || bytes.byteLength !== bytes.buffer.byteLength) throw new Error('Invalid asset buffer');
      binary(key, bytes.buffer);
    },
    async exists(key) {
      const bytes = binary(key);
      file = bytes && { key, bytes };
      return file != null;
    },
    async getBytes(key) {
      if (!file || file.key !== key) throw new Error('Invalid asset key');
      const { bytes } = file;
      file = undefined;
      downloads.add(bytes);
      return bytes;
    },
  });
  if (settings.uploads) container.instance(driveManagerToken, { use: () => disk });
  return {
    config: {
      manifest: () => manifest,
      status: () => ({ store: { name: settings.enabled ? 'database' : 'none' }, revision: snapshot?.revision,
        pendingRestart: [], pendingRestartAll: [], errors: [] }),
      revisions: () => ({ store: snapshot.revision, deployment: runtime.deployment, env: runtime.env }),
      items: () => snapshot.items,
      isStored: path => snapshot.items.some(item => item.path === path && item.stored),
      setRuntimeHooks(value) { hooks = value; },
      async reload() { refresh(); await hooks?.afterReload(); },
      async update(changes, options) {
        const result = call('update', { changes, ...options });
        snapshot = result.snapshot;
        await hooks?.afterUpdate({ revision: snapshot.revision, changed: result.changed });
        return { takesEffect: result.takesEffect, hint: result.hint };
      },
    },
    select(config, appName) {
      if (!settings.enabled) return;
      const store = registry.create('database', { config, settings: runtime });
      container.instance(configStoreToken, store);
      notifier = createConfigNotifierRegistry().create(runtime.notifier?.adapter ?? 'inProcess', {
        namespace: appName + ':config', config: runtime,
      });
      container.instance(configNotifierToken, notifier);
    },
    async shutdown() { await notifier?.shutdown(); },
    refresh,
    request: () => binary('request'),
    isDownload: bytes => downloads.delete(bytes),
  };
});
