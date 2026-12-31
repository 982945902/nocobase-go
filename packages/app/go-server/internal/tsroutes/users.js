import { createServiceToken } from '@nocobase/service-provider';
import { ApiError, installUsers, protectedRuleGuard } from 'nocobase-tsroutes:bridge';
import { AuthorizationDeniedError } from '@nocobase/authorization/core';
import { userAccounts, userRepository } from 'nocobase-tsroutes:users_accounts';
import { userRoles, userRolesQuery } from 'nocobase-tsroutes:users_roles';
import { invitationQuery, invitationMailer } from 'nocobase-tsroutes:users_invitations';
import { preferenceQuery } from 'nocobase-tsroutes:users_preferences';
let registerDepartments;
import { userScopeServiceToken } from './tokens.js';
export const loggingToken = createServiceToken('users.logging');
export const userAdministrationServiceToken = createServiceToken('users.accounts');
export const scopedApiKeysToken = createServiceToken('users.scopedKeys');
export const repositoryIdempotencyToken = createServiceToken('users.receipts');
export function createNotificationMailer() { return invitationMailer; }
const pending = new Map(), callbacks = new Map(), deferred = new WeakMap();
const policies = new WeakMap(), audits = new WeakMap(), subjects = new Map();
let active, authentication, authorization, unregister;
export function userCall(method, payload = {}) {
  const result = __nocobaseHost('users.' + method, payload);
  if (Object.hasOwn(result, 'error')) throw new Error('Users host rejected ' + method);
  const { problem, data } = result.value;
  if (problem) {
    if (problem.domain === 'authorization') throw new AuthorizationDeniedError({ effect: 'deny', reasons: [{ code: problem.reason, message: problem.message }] });
    throw new ApiError({ ...problem, httpStatus: problem.code });
  }
  return data;
}
function policyKey(policy) {
  if (!policy) return '';
  const key = policies.get(policy);
  if (key) return key;
  if (policy.read === true) return '';
  throw new Error('Unknown user policy');
}
const connection = {
  dialect: 'postgres',
  rolesQuery: userRolesQuery(userCall),
  preferencesQuery: preferenceQuery(userCall),
  invitationQuery: invitationQuery(userCall),
  repository(name) {
    if (name !== 'user') throw new Error('Unsupported Users repository');
    return userRepository(userCall, policyKey);
  },
  async transaction(run) { return run(connection); },
  afterCommit(run) {
    const owner = active();
    let list = deferred.get(owner);
    if (!list) {
      const id = userCall('callbacks');
      list = [];
      deferred.set(owner, list);
      callbacks.set(id, list);
    }
    list.push(run);
  },
};
const database = {
  connection: () => connection,
  async transaction(run) {
    const value = await run(connection);
    if (userCall('delivery')) userCall('sent');
    return value;
  },
};
export async function lockUserForAdministration(db, userId) {
  if (db !== connection) throw new Error('Unexpected user lock connection');
  userCall('accounts.lock', { userId });
}
export async function executeIdempotentMutation(options) {
  if (options.connection !== connection) throw new Error('Invalid receipt connection');
  await options.authorize();
  const id = userCall('begin', { input: options.input });
  const result = await new Promise((resolve, reject) => pending.set(id, { output: active(), resolve, reject }));
  if (result.replayed) {
    await options.authorizeReplay(result.saved);
    return { replayed: true, data: result.saved };
  }
  const data = await options.execute(connection);
  userCall('result', { value: data ?? null });
  return { replayed: false, data };
}
const scoped = new WeakSet();
export function every(first, second) {
  if (first === authentication && second === authorization) {
    const guard = protectedRuleGuard(async (ctx, next) => {
      if (!ctx.var.authz || !ctx.var.auth?.user.id) throw new Error('Missing user identity');
      await next();
    });
    scoped.add(guard);
    return guard;
  }
  return async (ctx, next) => first(ctx, () => second(ctx, next));
}
export function apiRateLimitMiddleware({ max, windowMs }) {
  if (max !== 60 || windowMs !== 60000) throw new Error('Unexpected invitation IP limit');
  return async (ctx, next) => {
    if (!userCall('limit')) throw new Error('Missing invitation admission');
    await next();
  };
}
export function auditRecordKey(response, ...keys) { return keys.reduce((v, key) => v?.[key], response); }
export function describeAudit(spec) {
  const guard = async (ctx, next) => {
    if (!audits.has(guard)) throw new Error('Unknown users audit');
    await next();
  };
  audits.set(guard, spec);
  return guard;
}
const directories = {};
for (const method of ['departmentsOf', 'departmentsById', 'membersOf', 'leadersOf', 'superiorsOf']) {
  directories[method] = async (ids, { includeDescendants, levels, type } = {}) => {
    const result = userCall('directory.' + method, { ids, includeDescendants, levels, type });
    if (method === 'departmentsById' || method === 'departmentsOf') {
      const toDepartment = row => ({ id: row.ID, name: row.Name, ancestorIds: row.AncestorIDs ?? [], assignmentId: row.AssignmentID, isPrimary: row.IsPrimary, isLeader: row.IsLeader });
      for (const [id, row] of Object.entries(result)) result[id] = method === 'departmentsOf' ? (row ?? []).map(toDepartment) : toDepartment(row);
    } else if (method === 'superiorsOf') {
      for (const [id, row] of Object.entries(result)) result[id] = { levels: row.Levels ?? [], fallback: row.Fallback };
    }
    return result;
  };
}
installUsers({
  database, scoped,
  authenticate(base, marker) {
    authentication = marker;
    return { ...base, optional() { return async (ctx, next) => {
      if (!userCall('optional')) throw new Error('Invalid optional user session');
      await next();
    }; }, isScopedSession(auth) { return !!auth.credential; } };
  },
  authorization(base, marker) {
    authorization = marker;
    return { ...base, permissionSets: userRoles(userCall, connection), subjects: { ...base.subjects,
      add(name, source) {
        if (name !== 'user' || subjects.has(name)) throw new Error('Invalid Users subject registration');
        subjects.set(name, source);
        return () => subjects.delete(name);
      },
    } };
  },
  context(base) {
    return Object.create(base, {
      identity: { get: () => userCall('identity') },
      can: { value: async input => (Array.isArray(input) ? input : [input]).some(check => userCall('can', check)) },
      policy: { value: async check => {
        const all = userCall('policy', check);
        const policy = Object.freeze({ read: all ? true : { scope: false }, create: false, update: false, delete: false });
        policies.set(policy, check.action);
        return policy;
      } },
    });
  },
  register(container, current) {
    active = current;
    container.instance(userAdministrationServiceToken, userAccounts(userCall, connection, policyKey));
    container.instance(repositoryIdempotencyToken, { required: true, principal: () => userCall('principal') });
    container.instance(loggingToken, { getLogger: () => globalThis.console });
  },
  boot(container, departments) {
    if (departments) unregister = registerDepartments(directories, container.resolve(userScopeServiceToken));
  },
  shutdown() { unregister?.(); unregister = undefined; },
  audit(guards) {
    const guard = guards?.find(g => audits.has(g));
    if (!guard) return;
    const spec = audits.get(guard);
    if (!spec) return { disabled: true };
    const { collection, key } = spec.target({ req: { param: name => name } });
    return { operationName: spec.operationName, resource: spec.resource, collection, key, redact: spec.redact };
  },
  resume(result) {
    const entry = pending.get(result.id);
    if (!entry) throw new Error('Invalid users continuation');
    pending.delete(result.id);
    if (result.failed) entry.reject(new Error('User receipt unavailable'));
    else entry.resolve(result);
    return entry.output;
  },
  async complete({ id, committed }) {
    const list = callbacks.get(id);
    if (!list) throw new Error('Invalid user callbacks');
    callbacks.delete(id);
    if (committed) for (const run of list) await run();
    return true;
  },
});

