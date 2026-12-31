import { createServiceToken } from '@nocobase/service-provider';
import { loggingToken } from '@nocobase/app-server/logging';
import { installFiles } from 'nocobase-tsroutes:bridge';

export const driveManagerToken = createServiceToken('@nocobase/app-server/drive');
const pending = new Map();
const deadlines = new WeakMap();
let output;

// The host enforces the deadline while the VM is suspended for disk I/O.
export function setTimeout(callback, ms) {
  if (ms !== 15000) throw new Error('Unexpected storage check deadline');
  const key = output();
  deadlines.set(key, callback);
  return key;
}
export function clearTimeout(key) { deadlines.delete(key); }

function call(method, args) {
  const result = __nocobaseHost('file.' + method, args);
  if (Object.hasOwn(result, 'error')) throw new Error('Storage operation unavailable');
  return result.value;
}
function request(step, args) {
  return new Promise((resolve, reject) => {
    const id = call(step, args);
    pending.set(id, { output: output(), resolve, reject });
  });
}
function resume(replies) {
  let result;
  for (const { id, error, value, cancel } of replies) {
    const item = pending.get(id);
    if (cancel && !item) continue;
    if (!item || (result && item.output !== result)) throw new Error('Invalid storage continuation');
    pending.delete(id);
    result = item.output;
    if (error === 'TimeoutError') deadlines.get(result)?.();
    if (cancel || error) item.reject(Object.assign(new Error('Storage request failed'), { code: error }));
    else item.resolve(value);
  }
  return result ?? {};
}

export function describeAudit(spec) {
  if (spec.action !== 'file:checkDisk' || spec.resource !== 'file' || spec.captureBody !== false) throw new Error('Invalid storage audit');
  return async (context, next) => {
    const target = spec.target(context);
    if (target.collection !== 'drive.disks' || target.key !== context.req.param('disk')) throw new Error('Invalid storage target');
    await next();
  };
}

function create(container, settings, current) {
  output = current;
  const selections = new Map();
  container.instance(loggingToken, { getLogger: () => globalThis.console });
  container.instance(driveManagerToken, {
    limits: Object.fromEntries((settings.loaded ?? []).map(name => [name, {}])),
    use(name) {
      call('open', { name });
      const action = (step, key) => request('probe', { step, key });
      return {
        put(key, text) {
          if (text !== 'nocobase-ok\n') throw new Error('Invalid probe');
          return action('put', key);
        },
        get: key => action('get', key),
        getUrl: key => action('getUrl', key),
        getSignedUrl: key => action('getSignedUrl', key),
        delete: key => action('delete', key),
      };
    },
  });
  return {
    paths: { rootDir: settings.rootDir },
    get: key => selections.get(key),
    provenance: key => settings.provenance?.[key],
    database: {
      repository(collection, connection) {
        return { groupBy({ by, aggregate }) {
          const stats = aggregate({ count: () => 'count', sum: name => 'sum:' + name });
          if (by.length !== 1 || by[0] !== 'disk' || stats.files !== 'count' || stats.bytes !== 'sum:size') throw new Error('Unknown storage aggregate');
          return request('groups', { collection, connection });
        } };
      },
    },
    register(entry) {
      if (!settings.drive) return;
      const manager = container.resolve(entry.serverFileRepositoryManagerToken);
      const { usages, selected } = call('usages', {});
      for (const [path, disk] of Object.entries(selected)) selections.set(path, disk);
      for (const usage of usages) manager.registerUsage(usage);
    },
    resume,
  };
}
installFiles(create);
