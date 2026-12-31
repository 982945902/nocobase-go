import { actionAccess, dataScopeTarget } from '@nocobase/authorization/core';
import { queryInterface } from '@nocobase/db';
import { authorizationToken, installRuleHost, protectedRuleGuard } from 'nocobase-tsroutes:bridge';
import { AuthorizationInputError, toAuthorizationApiError } from './extension/http.js';
import { validateDataScopeRule as validate } from './extension/rule-validation.js';

export { authorizationToken };
export { DatabaseConnectionHandle } from './stores/connection.js';
export { AUTHORIZATION_ERROR_DOMAIN, assertRuleKeyAvailable, rethrowRuleConflict } from './extension/http.js';
export { parse } from './extension/parsing.js';
export * from './extension/schemas.js';
export const AUTHORIZATION_API_TAGS = ['Authorization'];

function call(op, input = {}) {
  const result = __nocobaseHost('rules.' + op, input);
  if (Object.hasOwn(result, 'error')) throw new Error(result.error);
  return result.value;
}

function execute(spec) {
  if (Array.isArray(spec.values)) {
    for (const values of spec.values) execute({ ...spec, values });
    return { insertedCount: spec.values.length };
  }
  if (typeof spec.values?.actions === 'string') {
    spec = { ...spec, values: { ...spec.values, actions: JSON.parse(spec.values.actions) } };
  }
  return call('query', spec);
}
const connection = Object.freeze({ query: queryInterface(execute) });

installRuleHost((entry, name, base) => {
  const key = name.slice('@nocobase/app-plugin-authz-'.length).replace(/-([a-z])/g, (_, c) => c.toUpperCase());
  const plugin = entry[key]();
  const api = plugin.authorizationApi[key];
  let resource, placement, constraint;
  plugin.setup({
    connection,
    constraints: { add: value => { constraint = value; } },
    resources: { define: value => { resource = value; } },
    ui: { place: (ref, location) => { placement = { ref, location }; } },
  });
  if (!api || constraint !== api || resource?.id !== 'authorization.' + key || placement?.ref.id !== resource.id || placement.location.section !== 'authorization') {
    throw new Error('Invalid authorization rule registration: ' + name);
  }
  return Object.freeze({ ...base, ...plugin.authorizationApi, resource,
    subjects: { get: type => type === 'user' && key === 'sharingRules' ? { filterShareable: ids => call('people', { ids }) } : undefined },
  });
});

export function requireRuleAccess(container, id, action) {
  const resource = container.resolve(authorizationToken).resource;
  if (id !== resource.id || !Object.hasOwn(resource.actions, action)) throw new Error('Invalid settings grant');
  return protectedRuleGuard(async (context, next) => {
    await context.var.authz.require(actionAccess(id, action));
    await next();
  });
}
export function settingsRouteError(translate) {
  return error => { throw translate?.(error) ?? toAuthorizationApiError(error) ?? error; };
}

let submission;
export function settingsSubmission() {
  return async (context, next) => {
    if (submission) throw new Error('Nested settings submission');
    submission = context;
    try { return await next(); } finally { submission = undefined; }
  };
}
export async function submitSettingsMutation(input, run, authorizeReplay) {
  if (!submission) throw new Error('Missing settings submission');
  const receipt = call('begin', input);
  if (receipt.replay) {
    await authorizeReplay();
    return receipt.data;
  }
  const transaction = Object.freeze({ ...connection, transaction: callback => callback(transaction) });
  const result = await run(transaction);
  call('result', { result });
  return result;
}

const projections = new WeakMap();
export function validateDataScopeRule(host, rule) {
  const model = call('model', rule.resource);
  const actions = Object.entries(model.actions).map(([name, scopes]) => {
    const slots = (scopes ?? []).filter(s => s.Operation !== 'create');
    return { name,
      dataScopes: slots.map(s => ({ key: s.Key, options: s.RecordAccess })),
      grants: slots.map(s => ({ resource: { type: 'database.collection', id: s.Collection }, actions: [{ scopeKey: s.Key }] })),
    };
  });
  const composite = actions.length ? { name: rule.resource.id, actions } : undefined;
  const selectors = new Set(['allRecords','users.self','users.myDepartment','users.nonProtected','recordsIOwn','recordsICreated','customFilter', ...model.selectors ?? []]);
  validate({
    resources: { projection: () => composite },
    compositeResources: { list: () => composite ? [composite] : [] },
    database: { collections: { list: () => model.collections.map(name => ({ name })), has: name => model.collections.includes(name) } },
    recordAccess: { get: key => selectors.has(key) ? { key, collections: key.startsWith('users.') ? ['user'] : ['*'] } : undefined },
  }, rule);
  projections.set(rule.actions, actions);
}
export async function validateRuleFields(host, rule) {
  for (const [index, { action, scopeKey, selection }] of rule.actions.entries()) {
    if (selection.type !== 'recordAccess') continue;
    const collection = scopeKey === undefined ? rule.resource.id : dataScopeTarget(projections.get(rule.actions).find(a => a.name === action), scopeKey).id;
    const problem = call('fields', { collection, key: selection.key, params: selection.params });
    if (problem) throw new AuthorizationInputError(problem, 'actions.' + index + '.selection.key');
  }
}
export function authorizationOptions() { return call('options'); }
export function ruleRecords(host, name, page) { return call('records', page); }
export function subjectDirectory() {
  return { list: options => call('subjects', options), resolve: ids => call('subjects', { ids }).items };
}
export function auditRecordKey(response, ...path) { return path.reduce((value, key) => value?.[key], response); }
export function describeAudit(options) {
  return async (context, next) => {
    const action = { POST: 'create', PATCH: 'update', DELETE: 'delete' }[context.req.method];
    if (submission !== context || options.action !== action || !context.req.path.split('/').includes(options.resource.slice('resource:authorization.'.length))) throw new Error('Invalid audit binding');
    await next();
  };
}
