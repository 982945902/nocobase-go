import { createServiceToken } from '@nocobase/service-provider';
import { every as combine } from 'hono/combine';
import { ApiError, deferRead, installAPIKeys, protectedRuleGuard } from 'nocobase-tsroutes:bridge';
import { keySettings, refreshKeySettings } from 'nocobase-tsroutes:key-settings';
import { idleConnection, disableIfIdle, deliverNotices } from 'nocobase-tsroutes:key-idle';

function call(method, payload) {
  const result = __nocobaseHost('apiKeys.' + method, payload);
  if (result.error !== undefined) throw Error('API key host operation failed');
  return result.value;
}
export function operation(op, input) {
  const result = call('operation', { op, input });
  if (result.error) {
    const { code: httpStatus, ...error } = result.error;
    throw new ApiError({ ...error, httpStatus });
  }
  return result.data;
}
export const authorizationOptions = deferRead;
export const every = (...handlers) => protectedRuleGuard(combine(...handlers));
const audit = new WeakMap();
export function describeAudit(options) {
  const guard = async (_ctx, next) => { await next(); };
  if (options) audit.set(guard, options);
  return guard;
}
export function auditRecordKey(value, ...path) {
  for (const name of path) value = value?.[name];
  return typeof value === 'string' ? value : undefined;
}
export const notificationServiceToken = createServiceToken('apiKeys.notifications');
export const notificationUserLocalesToken = createServiceToken('apiKeys.locales');

export class MemberKeys {
  list(input) { return operation('members.list', input); }
  revoke() { return operation('members.revoke'); }
}
export class SystemApiKeys {
  list(input) { return operation('system.list', input); }
  get() { return operation('system.get'); }
  events() { return operation('system.events'); }
  create(_user, input) { return operation('system.create', input); }
  update(_id, _user, input) { return operation('system.update', input); }
  remove() { return operation('system.remove'); }
  enable() { return operation('system.enable'); }
  disable() { return operation('system.disable'); }
  rotate() { return operation('system.rotate'); }
  setPermissions(_id, _user, permissions) { return operation('system.setPermissions', { permissions }); }
  disableIfIdle(...args) { return disableIfIdle(...args); }
  deliverNotices(...args) { return deliverNotices(...args); }
}

function connection() {
  const { query } = idleConnection();
  return { query: {
    selectFrom(table) {
      if (table !== 'apikey') return query.selectFrom(table);
      const filters = new Map();
      const selection = {
        select(...args) { return query.selectFrom(table).select(...args); },
        selectAll() { return this; },
        where(key, operator, value) {
          if (operator !== '=' || !['id','referenceId','configId'].includes(key)) throw Error('Invalid API key filter');
          filters.set(key, value);
          return this;
        },
        orderBy(key, direction) {
          if (!(key === 'id' && direction === 'asc' || key === 'createdAt' && direction === 'desc')) throw Error('Unsupported API key ordering');
          return this;
        },
        execute() {
          if (filters.get('configId') !== 'default' || !filters.get('referenceId')) throw Error('Missing API key owner');
          return operation('rows').filter(row => [...filters].every(([k,v]) => row[k] === v));
        },
        executeTakeFirst() { return this.execute()[0]; },
      };
      return selection;
    },
    updateTable(table) { return query.updateTable(table); },
  } };
}

let job, sweeping = false;
const jobs = {
  getScheduleExecutor(scope) {
    if (scope !== '@nocobase/app-plugin-api-keys') throw Error('Unexpected schedule scope');
    return {
      addJob(definition) {
        if (job || definition.name !== 'idle') throw Error('Unexpected API key job');
        job = definition;
      },
      setup() {
        const { execute, ...descriptor } = job;
        call('register', { scope, ...descriptor });
      },
      shutdown() { job = undefined; },
    };
  },
};

export function heldScopes(entries, scopeKey) {
  const result = new Map();
  for (const { resource, actions } of entries) for (const { action, scopes, policy } of actions) {
    if (!policy?.scopes) continue;
    const held = new Map();
    for (const [scope, raw] of Object.entries(policy.scopes)) {
      held.set(scope, { keys: new Set(scopes?.[scope]), values: [{ raw, selection: raw }] });
    }
    result.set(scopeKey(resource, action), held);
  }
  return result;
}
const objectSources = new Map(), templates = new Map();
installAPIKeys({
  keySettings, refreshKeySettings, jobs, database: { connection },
  authentication: { required(options) {
    if (options?.scopedKeys !== true) throw Error('Scoped key authentication required');
    return async (ctx, next) => {
      if (!ctx.get('auth')?.user?.id) throw Error('Authentication required');
      await next();
    };
  } },
  authorization(base, authz) {
    return { resources: base.resources, subjects: base.subjects,
      resourceTypes: {
        action: (resource, name) => base.resources.getAction(resource.id, name),
        list() {
          const types = new Map();
          for (const item of operation('grantable')) {
            const type = item.resource.type;
            if (!types.has(type)) types.set(type, { type, items: new Map() });
            types.get(type).items.set(item.resource.id, item);
          }
          return [...types.values()];
        },
        has(type) { return this.list().some(entry => entry.type === type); },
        get(type) { return this.list().find(entry => entry.type === type); },
      },
      credentials: { templates: { list: () => [...templates.values()] }, objectSources: { get: key => objectSources.get(key), list: () => [...objectSources.keys()] } },
      for(identity) {
        if (identity.principal.id !== authz.identity.principal.id) throw Error('Invalid credential owner');
        return { can: check => authz.can(check), snapshot: () => operation('snapshot') };
      },
      middleware: () => async (ctx, next) => {
        if (ctx.get('authz')?.identity.principal.id !== ctx.get('auth').user.id) throw Error('Invalid key principal');
        await next();
      },
    };
  },
  register(container) {
    container.instance(notificationServiceToken, { send: input => call('remind', input) });
  },
  audit(guards) {
    for (const guard of guards ?? []) {
      const options = audit.get(guard);
      if (!options) continue;
      const target = options.target({ req: { param: key => ':' + key } });
      return { resource: options.resource, operationName: options.operationName, collection: target.collection, key: target.key };
    }
  },
  async sweep() {
    if (sweeping || !job) throw Error('Idle sweep not available');
    sweeping = true;
    try { return await job.execute(); } finally { sweeping = false; }
  },
});

