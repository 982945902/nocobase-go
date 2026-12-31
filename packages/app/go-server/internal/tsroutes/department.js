import { createServiceToken } from '@nocobase/service-provider';
import { installDepartment, protectedRuleGuard } from 'nocobase-tsroutes:bridge';
import { departmentQuery } from 'nocobase-tsroutes:department-query';
import { departmentDirectory, departmentPeople } from 'nocobase-tsroutes:department-directory';
import { departmentQueryServiceToken } from './tokens.js';
import { setPrimaryDepartment, setPrimaryDepartmentToken, userScopeServiceToken } from '@nocobase/app-plugin-users/server';

export const userAdministrationServiceToken = createServiceToken('department.users');
export const beforeUserRemovalToken = createServiceToken('department.beforeRemoval');
export const concurrencyServiceToken = createServiceToken('department.concurrency');
const pending = new Map(), scopes = new Map(), audits = new WeakMap();
let output, runDirectory, authMarker, authzMarker;
function call(method, input = {}) {
  const result = __nocobaseHost('department.' + method, input);
  if (Object.hasOwn(result, 'error')) throw new Error('Department operation failed: ' + method);
  return result.value;
}
export const departmentIntl = { Collator: class {
  constructor(locale) { this.compare = (a, b) => call('compare', { locale, a, b }); }
} };
export { clone };
function clone(value, seen = new Map()) {
  if (value === null || typeof value !== 'object') return value;
  if (seen.has(value)) return seen.get(value);
  const copy = value instanceof Map ? new Map() : value instanceof Set ? new Set() : value instanceof Date ? new Date(value) : Array.isArray(value) ? [] : {};
  seen.set(value, copy);
  if (value instanceof Map) for (const [k, v] of value) copy.set(clone(k, seen), clone(v, seen));
  else if (value instanceof Set) for (const v of value) copy.add(clone(v, seen));
  else for (const k of Object.keys(value)) Object.defineProperty(copy, k, { value: clone(value[k], seen), enumerable: true, writable: true, configurable: true });
  return copy;
}
const connection = {
  ...departmentQuery(call),
  collections: { get: name => call('collection', { name }) },
  async transaction(run) {
    call('begin');
    const result = await run(connection);
    call('complete');
    return result;
  },
};
const accounts = {
  withConnection(db) {
    if (db !== connection) throw new Error('Invalid department account connection');
    return accounts;
  },
  async list(options, policy) {
    if (policy?.read !== true) throw new Error('Missing account policy');
    return call('accounts', options);
  },
};
const concurrency = { getManager() { return { createSynchronous(name) {
  if (name !== 'department:directory') throw new Error('Invalid department lock');
  return { async tryRun(run, timeout) {
    if (timeout !== 10000) throw new Error('Invalid department lock duration');
    const id = call('lock');
    await new Promise((resolve, reject) => pending.set(id, { output: output(), resolve, reject }));
    return { acquired: true, value: await run() };
  } };
} }; } };

export function every(first, second) {
  if (first === authMarker && second === authzMarker) {
    return protectedRuleGuard(async (ctx, next) => {
      if (!ctx.var.auth?.user?.id || !ctx.var.authz) throw new Error('Missing department identity');
      await next();
    });
  }
  return async (ctx, next) => first(ctx, () => second(ctx, next));
}
export function auditRecordKey(response, ...keys) {
  return keys.reduce((value, key) => value?.[key], response);
}
export function describeAudit(options) {
  const guard = async (ctx, next) => {
    if (!audits.has(guard)) throw new Error('Missing department audit');
    await next();
  };
  audits.set(guard, options);
  return guard;
}
installDepartment({
  database: { connection: () => connection },
  register(container, active, auth, authz) {

    output = active;
    authMarker = auth;
    authzMarker = authz;
    container.instance(beforeUserRemovalToken, new Set());
    container.instance(userAdministrationServiceToken, accounts);
    container.instance(setPrimaryDepartmentToken, setPrimaryDepartment);
    container.instance(userScopeServiceToken, departmentPeople(container));
    container.instance(concurrencyServiceToken, concurrency);
    runDirectory = departmentDirectory(container, departmentQueryServiceToken);
  },
  authorization(base) {
    return {
      ...base,
      recordAccess: { define(scope) {
        if (!['department.myDepartment', 'department.myDepartmentAndBelow'].includes(scope.key) || scopes.has(scope.key)) throw new Error('Invalid department scope');
        scopes.set(scope.key, scope);
      } },
      permissionSets: { withTransaction(db) {
        if (db !== connection) throw new Error('Invalid department change connection');
        return { async notifyAssignmentsChanged(subject) { call('notify', subject); } };
      } },
    };
  },
  audit(guards) {
    const spec = guards?.map(g => audits.get(g)).find(Boolean);
    if (!spec) return;
    const { operationName, resource, action } = spec;
    const { collection, key } = spec.target({ req: { param: name => name } });
    return { operationName, resource, action, collection, key };
  },
  async resolve(input) {
    if (!input.key) return runDirectory(input);
    const filter = await scopes.get(input.key).resolve({ principal: { type: 'user', id: input.user }, collection: input.collection });
    if (filter === false) return [];
    if (filter.kind !== 'condition' || filter.operator !== '$in' || filter.path.length !== 1 || filter.path[0] !== 'departmentId') throw new Error('Invalid department filter');
    return filter.value;
  },
  resume({ id, failed }) {
    const item = pending.get(id);
    if (!item) throw new Error('Expired department lock');
    pending.delete(id);
    if (failed) item.reject(new Error('Department transaction aborted'));
    else item.resolve();
    return item.output;
  },
});