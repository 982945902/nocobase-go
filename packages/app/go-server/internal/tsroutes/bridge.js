import { Config } from '@nocobase/config';
import { defineServerPlugin as normalizePlugin } from 'nocobase-tsroutes:definition';
import { Hono as UpstreamHono } from 'hono';
import { HonoRequest } from 'hono/request';
import { checkOptionalParameter } from 'hono/utils/url';
import { decode, encode } from 'nocobase-tsroutes:binary';
import { convertSchema } from 'nocobase-tsroutes:schema';
import { ServiceContainer, ServiceProviderRegistry, createServiceToken } from '@nocobase/service-provider';
import { dispatchQueue, queueService, queueServiceToken } from 'nocobase-tsroutes:queue';
import { dispatchCallback, installTimers, randomUUID, realtimeService, realtimeServiceToken } from 'nocobase-tsroutes:realtime';
import { dispatchJob, jobExecutorService, jobExecutorServiceToken, installJobTimers } from '@nocobase/jobs';
import { databaseManager, databaseManagerToken, RepositoryError, installRepositoryInput, installPolicyDatabase } from '@nocobase/db';
import { brokerDatabase, brokerStore, brokerOperation, brokerIDs, idGeneratorToken, storesRegistered, deliver, messageBroker, messageBrokerServiceToken, subscriptions, callExport } from 'nocobase-tsroutes:broker';

export const agentsToken = createServiceToken('@nocobase/app-plugin-agents/agents');
let agentSubjects;
export function installAgentSubjects(registry) { agentSubjects = registry; }

export const sampleDataToken = createServiceToken('@nocobase/app-server/sample-data');
export const sampleDataRecordName = name => `sample-data:${name}`;
const samples = new Map();
const sampleData = Object.freeze({
  register(registration) {
    const { name, packageName, run } = registration;
    if (samples.has(name)) fail(`Sample data "${name}" is already registered.`);
    if (typeof name !== 'string' || !name.trim() || typeof packageName !== 'string' || !packageName.trim() || typeof run !== 'function') {
      fail('Sample data requires a name, package name and run function');
    }
    samples.set(name, registration);
  },
  registrations: () => [...samples.values()],
});

async function runSample(name) {
  const registration = samples.get(name);
  if (!registration) fail(`Unknown sample data "${name}"`);
  await registration.run();
  return null;
}

const pluginDefinition = Symbol('server plugin');
const routeDefinition = Symbol('route contribution');
export const authenticationToken = createServiceToken('authentication');
export const signInMethodsToken = createServiceToken('@nocobase/app/authentication/sign-in-methods');
let signInMethods, authenticatorTypes;
export function installAuthenticatorTypes(adapter) {
  authenticatorTypes = adapter;
}
export function installSignInMethods(registry) { signInMethods = registry; }

function methodText(value) {
  if (value === undefined) return;
  const { ns, key, defaultValue } = value;
  if ([ns, key, defaultValue].some(part => typeof part !== 'string')) fail('Invalid sign-in method text');
  return { ns, key, defaultValue };
}

function signInView(mode) {
  if (!signInMethods) return { methods: [], hidden: [] };
  const hidden = [...signInMethods.hiddenProviders()];
  if (mode === 'hidden') return { hidden };
  const methods = signInMethods.list().map(method => {
    const { id, title, description, config, authenticatorType, signInEntry, entryTitle, detailsPath } = method;
    if (mode === 'boot') return { id };
    const { status, configPath, entryLabel } = method.describe();
    if (status !== 'enabled' && status !== 'notConfigured') fail('Invalid sign-in method status');
    let label;
    if (entryLabel) {
      const labels = entryLabel.labels;
      if (entryLabel.label !== undefined && typeof entryLabel.label !== 'string' || labels !== undefined &&
          (!labels || typeof labels !== 'object' || Array.isArray(labels) || Object.values(labels).some(v => typeof v !== 'string'))) {
        fail('Invalid sign-in entry label');
      }
      label = { label: entryLabel.label, labels: labels && Object.fromEntries(Object.entries(labels)) };
    }
    return { id, title: methodText(title), description: methodText(description), config, authenticatorType,
      signInEntry, entryTitle: methodText(entryTitle), detailsPath, status, configPath, entryLabel: label };
  });
  return { methods, hidden };
}
const requiresAuthentication = () => fail('authentication must run in Go');
const requiresScopedKeys = () => fail('credential checks must run in Go');
let notice;
export function installNotice(adapter) { notice = adapter; requireServiceHost(); }
let department;
export function installDepartment(adapter) { department = adapter; requireServiceHost(); }
let organization;
export function installOrganization(adapter) { organization = adapter; requireServiceHost(); }
let demoDataset;
export function installDemoDataset(adapter) { demoDataset = adapter; requireServiceHost(); }
let roleSubmission;
function roleWrite(op, request = {}) {
  if (!roleSubmission) fail('missing permission set submission');
  const data = authorize('definition', { op, ...request });
  if (data?.problem) throw new ApiError(data.problem);
  return data;
}
export function roleSettingsSubmission() {
  return async (context, next) => {
    if (roleSubmission) fail('nested permission set submission');
    roleSubmission = { context, events: [] };
    try { return await next(); } finally { roleSubmission = undefined; }
  };
}
export async function submitRoleMutation(input, run, authorizeReplay) {
  const receipt = roleWrite('begin', { input });
  if (receipt.replay) {
    await authorizeReplay();
    return receipt.data;
  }
  const { events } = roleSubmission;
  const transaction = Object.freeze({ afterCommit(callback) { events.push(callback); } });
  roleSubmission.transaction = transaction;
  const result = await run(transaction);
  // Callbacks stage invalidations; only the host can publish them, after the receipt commits.
  for (const stage of events) await stage();
  return result;
}
export function validateRoleGrants() {
  roleWrite('validate');
}
let initializeRoleUser;
function addRoleUserInitializer(initialize) {
  if (!roleAdministration || initializeRoleUser || typeof initialize !== 'function') fail('invalid role user initializer');
  initializeRoleUser = initialize;
  return () => { initializeRoleUser = undefined; };
}
const initialRoles = new WeakMap();
async function initializeMember({ id, key }) {
  const connection = Object.freeze({});
  const state = { key };
  initialRoles.set(connection, state);
  try {
    await initializeRoleUser({ id, kind: 'person' }, connection);
    if (!state.assignment) fail('missing initial permission set');
    return state.assignment;
  } finally {
    initialRoles.delete(connection);
  }
}
let roleAdministration = false;
export function installRoleAdministration(denied, permissionSetsPlugin) {
  requireServiceHost();
  Denied = denied;
  roleAdministration = true;
  const initialSets = permissionSetsPlugin({ store: {
    withTransaction(connection) {
      const state = initialRoles.get(connection);
      if (!state) fail('invalid user creation transaction');
      return {
        get: key => key === state.key ? { key } : undefined,
        assign(item) {
          if (state.assignment) fail('duplicate initial permission set');
          state.assignment = item;
          return item;
        },
      };
    },
  } }).authorizationApi.permissionSets;
  function write(op, request = {}) {
    const data = authorize('assignment', { op, ...request });
    if (data?.problem) throw new ApiError(data.problem);
    return data;
  }
  function assignmentAPI() {
    const { key, protection } = write('open');
    const plugin = permissionSetsPlugin({ store: {
      get: key => write('get', { key }),
      assign: item => write('assign', { item }),
      listAssignments: key => write('assignments', { key }),
      revoke: id => write('revoke', { id }),
    } });
    const api = plugin.authorizationApi.permissionSets;
    if (protection) api.protect({ ...protection, keys: [key] });
    plugin.setup({ subjects: { filterActive(subjects) {
      const active = new Set(write('active'));
      return subjects.filter(subject => subject.type === 'user' && active.has(subject.id));
    } } });
    plugin.grants.onChange(subject => write('changed', { subject }));
    return api;
  }
  function definitionAPI(key) {
    if (!roleSubmission.api) {
      const store = {
        withTransaction(transaction) {
          if (!transaction || transaction !== roleSubmission.transaction) fail('wrong role transaction');
          return store;
        },
        get: key => roleWrite('get', { key }) ?? undefined,
        listAssignments: key => roleWrite('assignments', { key }),
        create: set => roleWrite('create', { key: set.key }),
        update: key => roleWrite('update', { key }),
        delete: key => roleWrite('delete', { key }),
      };
      const plugin = permissionSetsPlugin({ store });
      plugin.grants.onChange(subject => roleWrite('changed', { subject }));
      roleSubmission.api = plugin.authorizationApi.permissionSets;
    }
    const api = roleSubmission.api;
    if (key !== undefined && !api.protection(key)) {
      const protection = roleWrite('protection', { key });
      if (protection) api.protect({ ...protection, keys: [key] });
    }
    return api;
  }
  function registry(type) {
    function getAction(id, name) {
      const dataScopes = roleWrite('action', { check: { resource: { type, id }, action: name } });
      if (!dataScopes) return undefined;
      const grants = dataScopes.map(({ key, collection }) => ({ resource: { type: 'database.collection', id: collection }, actions: [{ scopeKey: key }] }));
      return { name, dataScopes, grants };
    }
    return Object.freeze({ getAction, normalizePolicy(id, name, policy) {
      const scopes = policy?.scopes;
      if (!scopes || !Object.hasOwn(scopes, id)) return policy;
      const slots = getAction(id, name)?.dataScopes;
      if (slots?.length !== 1 || slots[0].key === id) return policy;
      const values = { ...scopes, [slots[0].key]: scopes[id] };
      delete values[id];
      return { ...policy, scopes: values };
    } });
  }
  function inspect(op, input) {
    return authorize('inspect', { op, ...input });
  }
  function resolveKey(id) {
    const credential = inspect('key', { id });
    if (!credential) return undefined;
    const { holder, keyId, personless, permissions } = credential;
    const keyScope = {
      keyId, personless,
      permissions: permissions?.map(({ resource, actions }) => ({ resource, actions: actions.map(entry => entry.action) })),
      policy(resource, action) {
        return permissions?.find(entry => entry.resource === resource)?.actions.find(entry => entry.action === action)?.policy;
      },
    };
    return { holder, credential, identity: { principal: holder, keyScope } };
  }
  const placements = new Map();
  const inspector = Object.freeze({
    section: (type, id) => placements.get(type)?.get(id),
    identities: Object.freeze({ get: type => type === 'apiKey' ? resolveKey : undefined }),
    storedGrants: () => inspect('issues'),
    reached: ({ resource, action, scope, ids }) => inspect('records', { check: { resource, action }, scope, ids }),
  });
  const resourceTypes = Object.freeze({ list() {
    placements.clear();
    const groups = new Map();
    for (const item of inspect('resources')) {
      if (!groups.has(item.type)) groups.set(item.type, []);
      groups.get(item.type).push(item);
      if (!placements.has(item.type)) placements.set(item.type, new Map());
      placements.get(item.type).set(item.id, item.section);
    }
    return Array.from(groups, ([type, items]) => ({ type, items: { list: () => items } }));
  } });
  return Object.freeze({
    inspector, resourceTypes,
    for() { return { authorize: check => inspect('authorize', { check }) }; },
    resources: registry('resource'),
    compositeResources: registry('composite'),
    recordAccess: Object.freeze({ get: key => roleWrite('selector', { key }) ?? undefined }),
    middleware: authorization.middleware,
    options({ roleEditor = false } = {}) { return authorize('options', { roleEditor }); },
    permissionSets: Object.freeze({
      list: () => authorize('sets', { op: 'list' }),
      getEffective: ({ principal, subjects }) => subjects ? inspect('sets') : authorize('sets', { op: 'list', type: principal.type, id: principal.id }),
      get: key => authorize('sets', { op: 'get', key }),
      listAssignments: key => key === undefined
        ? Object.entries(inspect('sources')).flatMap(([permissionSet, holders]) => holders.map(subject => ({ permissionSet, subject })))
        : authorize('sets', { op: 'assignments', key }),
      protection: key => roleSubmission ? definitionAPI(key).protection(key) : authorize('sets', { op: 'protection', key }) ?? undefined,
      assertWritable: (key, action) => (roleSubmission ? definitionAPI(key) : assignmentAPI()).assertWritable(key, action),
      withTransaction: transaction => (initialRoles.has(transaction) ? initialSets : definitionAPI()).withTransaction(transaction),
      assign: input => assignmentAPI().assign(input),
      revoke: id => assignmentAPI().revoke(id),
    }),
    subjects: Object.freeze({
      resolveFor: subject => inspect('subjects', { subject }),
      get(type) {
        if (!authorize('sets', { op: 'directory', type })) return undefined;
        const selection = {
          type: 'collection',
          list: ({ search, page, pageSize }) => authorize('sets', { op: 'subjects', type, search, page, pageSize }),
          resolve: ids => authorize('sets', { op: 'resolve', type, ids }),
        };
        return { administration: { selection } };
      },
    }),
  });
}
export function auditRecordKey(response, ...keys) {
  return keys.reduce((value, key) => value?.[key], response);
}
const gateways = new WeakMap();
const probeAudit = new WeakMap();
export function getClientAddress(context) { return gateways.get(context)?.clientAddress; }
export function isApiExecutionResultObserved(context) {
  const gateway = gateways.get(context);
  return Boolean(gateway?.observed && gateway.audit);
}
export function describeAudit(spec) {
  if (spec?.resource === 'approvalFlows') {
    const operation = spec.action.slice('approvalFlows.'.length);
    if (!['settings', 'deleteFlow', 'deleteVersion'].includes(operation) || spec.action !== 'approvalFlows.' + operation) fail('Unsupported approval audit operation');
    return async (context, next) => {
      const target = spec.target(context);
      const version = operation === 'deleteVersion';
      const key = context.req.param('key') + (version ? '/v' + context.req.param('versionNo') : '');
      if (context.req.method !== (operation === 'settings' ? 'PATCH' : 'DELETE') || !approvalOperations.has(context) || spec.operationName.key !== 'audit.operations.' + operation || target.collection !== (version ? 'approvalFlowVersions' : 'approvalFlows') || target.key !== key) fail('Invalid approval audit declaration');
      await next();
    };
  }
  if (typeof spec === 'function') {
    return async (context, next) => {
      const gateway = gateways.get(context);
      if (!gateway || gateway.audit !== undefined) fail('Unexpected protocol audit');
      gateway.audit = spec(context) || null;
      await next();
    };
  }
  if (spec?.resource === 'authenticator' && spec.action === 'authentication:testAuthenticator' && spec.captureBody === false) {
    const guard = async (context, next) => {
      const target = spec.target(context);
      if (!probeAdmissions.has(activeOutput) || context.req.method !== 'POST' || target.collection !== 'authenticator' || target.key !== context.req.param('name')) fail('Invalid authenticator test audit');
      await next();
    };
    probeAudit.set(guard, spec.operationName);
    return guard;
  }
  if (spec === false && !roleAdministration) {
    return async (context, next) => {
      const { method, path } = context.req;
      if (!(method === 'PATCH' && path.endsWith('/authentication/settings') ||
            method === 'POST' && path.endsWith('/authentication/settings/authenticators') ||
            (method === 'PATCH' || method === 'DELETE') && /\/authentication\/settings\/authenticators\/[^/]+$/.test(path))) fail('invalid authentication config audit scope');
      await next();
    };
  }
  if (roleAdministration && spec === false) {
    return async (context, next) => {
      if (context.req.method !== 'POST' || !/\/authorization\/inspector\/(decide|batchDecide|records)$/.test(context.req.path)) fail('invalid inspector audit scope');
      await next();
    };
  }
  return async (context, next) => {
    const method = context.req.method;
    const target = spec.target(context);
    if (!roleAdministration || spec.resource !== 'settings:authorization.permission-sets') fail('invalid permission set audit resource');
    if (roleSubmission) {
      const action = { POST: 'create', PATCH: 'update', DELETE: 'delete' }[method];
      if (roleSubmission.context !== context || !action || spec.operationName.key !== 'audit.operations.' + action + 'PermissionSet' || spec.action !== action || target.collection !== 'authorizationPermissionSets' || target.key !== context.req.param('key')) fail('invalid permission set audit declaration');
    } else {
      const op = method === 'POST' ? 'assignPermissionSet' : 'unassignPermissionSet';
      if (spec.operationName.key !== 'audit.operations.' + op || spec.action !== 'assign') fail('invalid assignment audit declaration');
      if (target.source.key !== context.req.param('key') || target.source.collection !== 'authorizationPermissionSets' || target.targets[0].collection !== 'authorizationPermissionSetAssignments') fail('invalid assignment audit target');
    }
    await next();
  };
}
export function roleMiddleware(...chain) {
  if (!roleAdministration || chain.length !== 2 || chain[0] !== requiresScopedKeys || chain[1] !== withAuthorization) fail('invalid role authorization middleware');
  return protectedRuleGuard(requiresScopedKeys);
}
const authentication = Object.freeze({ required: (...args) => {
  if ((roleAdministration || mailCore || notice || users || department || demoDataset || knowledgeAdmin) && args.length === 1 && args[0]?.scopedKeys === true && Object.keys(args[0]).length === 1) return requiresScopedKeys;
  if (organization && args.length === 1 && args[0] === undefined) return requiresAuthentication;
  if (department && args.length === 1 && args[0]?.scopedKeys === false && Object.keys(args[0]).length === 1) return requiresAuthentication;
  if (args.length) fail('authentication.required does not accept options');
  return requiresAuthentication;
} });

let activeDiscovery;
export function discovery() {
  if (!activeDiscovery) fail('authentication discovery outside a request');
  return activeDiscovery;
}
let readyProblems, authClosed = false;
export function authenticationProblems() {
  if (!readyProblems) fail('Authentication diagnostics outside readiness');
  return readyProblems;
}
export const discoveryAuth = Object.freeze({
  close() {
    authClosed = true;
    pendingReads.clear();
  },
  handler(raw, options) {
    if (authClosed) fail('Authentication provider closed');
    const gateway = gateways.get(raw);
    if (!gateway || gateway.command || gateway.audit === undefined || options.clientAddress !== gateway.clientAddress ||
        options.locale !== gateway.ctx.get('locale')) fail('Invalid authentication gateway');
    const { ctx, audit } = gateway;
    const observed = typeof options.onIdentity === 'function';
    if (observed) {
      const userId = Symbol(), apiKeyId = Symbol();
      options.onIdentity({ userId, apiKeyId });
      const target = audit.resolveTargets(undefined, ctx);
      if (target.collection !== audit.resource || target.key !== (audit.resource === 'apikey' ? apiKeyId : userId)) fail('Invalid protocol identity selector');
    }
    gateway.command = { method: ctx.req.method, path: ctx.req.path, observed, audit };
  },
  required: (...args) => args.length === 1 && args[0]?.scopedKeys === true && Object.keys(args[0]).length === 1
    ? requiresScopedKeys : authentication.required(...args),
  passwordSignInAvailable: () => discovery().passwordSignInAvailable,
  passwordResetAvailable: () => discovery().passwordResetAvailable,
  trustDeviceDays: () => discovery().trustDeviceDays,
});
export const authorizationToken = createServiceToken('authorization');
let createResources, resources, createUI, permissionUI;
const collectionDefinitions = [];
const selectors = new Map();
const nativeRepositories = new WeakMap();
const repositoryGuards = new WeakMap();
const actionGuards = new WeakSet();
export function actionGuard(guard) {
  actionGuards.add(guard);
  return guard;
}
const ruleGuards = new WeakSet();
let users;
export function installUsers(adapter) { users = adapter; requireServiceHost(); }
let apiKeys;
export function installAPIKeys(adapter) { apiKeys = adapter; requireServiceHost(); }
let demoAuthentication;
export function installDemo(create) { demoAuthentication = create(requiresAuthentication); requireServiceHost(); }
let ruleHost;
export function installRuleHost(install) {
  requireServiceHost();
  ruleHost = install;
}
export function protectedRuleGuard(guard) {
  ruleGuards.add(guard);
  return guard;
}
const bodyLimits = new WeakMap();
let Denied;
export function installAuthorization(denied, builders, registry, uiPlugin) {
  Denied = denied;
  createResources = registry;
  createUI = uiPlugin;
  installRepositoryInput(builders);
  globalThis.structuredClone ??= value => JSON.parse(JSON.stringify(value));
}
async function resolveSelector({ key, context }) {
  const definition = selectors.get(key);
  if (!definition?.collections.includes(context.collection)) fail('unsupported record selector');
  return definition.resolve(context);
}
const withAuthorization = () => fail('authorization requires the request context');
const authorization = Object.freeze({
  get ui() { return permissionUI ??= permissionRegistry(); },
  database: Object.freeze({
    collections: Object.freeze({ add: definition => collectionDefinitions.push(definition) }),
    authorizeRepository(options) {
      const guard = () => fail('repository guard requires a repository');
      repositoryGuards.set(guard, options);
      return guard;
    },
  }),
  subjects: Object.freeze({
    async resolveFor(principal) {
      const current = authorize('identity', {});
      if (current.principal.type !== principal.type || current.principal.id !== principal.id) fail('invalid principal');
      return current.subjects;
    },
  }),
  permissionSets: Object.freeze({
    async getEffective(identity) {
      const current = authorize('identity', {});
      if (current.principal.type !== identity.principal.type || current.principal.id !== identity.principal.id) fail('invalid principal');
      return authorize('assignments', {}).sets;
    },
    async listAssignments() { return authorize('assignments', {}).assignments; },
    protection(key) { return authorize('protection', { key }); },
  }),
  recordAccess: Object.freeze({ define(builder) {
    const definition = builder.build();
    if (selectors.has(definition.key)) fail('duplicate record selector');
    selectors.set(definition.key, definition);
    return { key: definition.key, collections: definition.collections };
  } }),
  resources: Object.freeze({
    define(definition) {
      if (registeredRoutes) fail('Resources must be registered during boot');
      resources ??= createResources();
      return resources.define(definition);
    },
    get: id => resources?.get(id),
    list: () => resources?.list() ?? [],
    getAction: (id, action) => resources?.getAction(id, action),
    projection: id => resources?.projection(id),
  }),
  middleware(...args) {
    if (args.length) fail('authorization.middleware does not accept options');
    return withAuthorization;
  },
  guard(check) {
    const guard = async (ctx, next) => {
      if (!(await ctx.var.authz.can(check))) throw denied('AUTHORIZATION_DENIED');
      await next();
    };
    return actionGuard(guard);
  },
});
function denied(code) {
  return new Denied({effect:'deny', reasons:[{code, message:'Authorization denied'}]});
}
function authorize(method, check) {
  const result = __nocobaseHost('authorization.' + method, check);
  if (Object.hasOwn(result, 'error')) fail('Authorization unavailable');
  if (result.value.decision) throw new Denied(result.value.decision);
  return result.value.allowed;
}
const authz = Object.freeze({
  get identity() { return authorize('identity', {}); },
  async snapshot() { return authorize('snapshot', {}); },
  async policies(check) { return authorize('policies', resources?.normalize(check) ?? check); },
  async policy(input) {
    if (department && input.resource?.id === 'users' && input.action === 'view') {
      return authorize('departmentPolicy', input);
    }
    const check = resources?.normalize(input) ?? input;
    const table = check.resource.type === 'resource' && resources?.get(check.resource.id)?.collection;
    if (!table) throw denied('SINGLE_COLLECTION_REQUIRED');
    return authorize('policies', check)[table];
  },
  async require(input) {
    let last;
    for (const check of Array.isArray(input) ? input : [input]) {
      try {
        authorize('require', resources?.normalize(check) ?? check);
        return;
      } catch (error) {
        if (!(error instanceof Denied)) throw error;
        last = error;
      }
    }
    throw last ?? denied('EMPTY_CHECK');
  },
  async can(input) {
    if (department && input.resource?.id === 'users' && input.action === 'view') return authorize('can', input);
    for (const check of Array.isArray(input) ? input : [input]) {
      if (authorize('can', resources?.normalize(check) ?? check)) return true;
    }
    return false;
  },
});
const descriptions = new WeakMap();
const validators = new WeakMap();
const routers = new WeakSet();
const errorHandlers = new WeakMap();
const methods = new Set(['GET', 'POST', 'PUT', 'PATCH', 'DELETE', 'OPTIONS']);
const mounts = new WeakSet();
const allRoutes = new WeakSet();

function fail(message) {
  throw new Error(message);
}

// Use Hono's own registration methods. Only the methods whose semantics the
// Go dispatcher preserves are available to a route plugin.
export class Hono extends UpstreamHono {
  constructor(options) {
    if (options !== undefined && (!options || typeof options !== 'object' || Array.isArray(options) ||
      Object.keys(options).some(key => key !== 'strict') || (options.strict !== undefined && typeof options.strict !== 'boolean'))) fail('Hono router options are unsupported');
    super(options);
    wrapRouter(this);
  }
}

// NocoBase mounts entries into a parent Hono. The parent controls strictness and notFound.
function wrapRouter(router) {
  routers.add(router);
  const basePath = router.basePath;
  router.basePath = path => {
    const child = wrapRouter(basePath.call(router, path));
    if (errorHandlers.has(router)) errorHandlers.set(child, errorHandlers.get(router));
    return child;
  };
  const all = router.all;
  router.all = (...args) => {
    const first = router.routes.length;
    all(...args);
    for (let i = first; i < router.routes.length; i++) allRoutes.add(router.routes[i]);
    return router;
  };
  const mount = router.mount;
  router.mount = (path, handler, options) => {
    if (typeof handler !== 'function') fail('expected a mounted request handler');
    mount.call(router, path, handler, options);
    mounts.add(router.routes.at(-1).handler);
    return router;
  };
  router.onError = (handler) => {
    if (typeof handler !== 'function') fail('expected a Hono error handler');
    errorHandlers.set(router, handler);
    return router;
  };
  const route = router.route;
  router.route = (path, child) => {
    if (!routers.has(child)) fail('unsupported child router');
    const first = router.routes.length;
    route.call(router, path, child);
    child.routes.forEach((entry, i) => {
      const handler = errorHandlers.get(entry) ?? errorHandlers.get(child);
      if (handler) errorHandlers.set(router.routes[first + i], handler);
      if (allRoutes.has(entry)) allRoutes.add(router.routes[first + i]);
    });
    return router;
  };
  return router;
}

export function defineServerPlugin(definition) {
  for (const key of Object.keys(definition)) {
    if (!['packageName', 'baseDir', 'routes', 'serviceProviders', 'database', 'requiredConfigSections', 'configVariants', 'locales'].includes(key)) fail('unsupported server plugin declaration: ' + key);
  }
  const name = definition.packageName?.trim();
  if (!/^@[a-z0-9][a-z0-9-]*\/[a-z0-9][a-z0-9-]*$/.test(name || '')) fail('a valid scoped plugin name is required');
  if (typeof definition.baseDir !== 'string' || !definition.baseDir.startsWith('/')) fail('an absolute plugin baseDir is required');
  const { routes = [], serviceProviders = [] } = definition;
  const { database } = definition;
  if (database !== undefined) {
    if (!database || typeof database !== 'object' || !Object.keys(database).length) fail('invalid database declaration');
    for (const [name, dir] of Object.entries(database)) {
      if (!['migrations', 'seeds'].includes(name) || dir !== './database/' + name) fail('unsupported database declaration: ' + name);
    }
  }
  if (!Array.isArray(routes)) fail('server plugin routes must be an array');
  if (!Array.isArray(serviceProviders) || serviceProviders.some((provider) => typeof provider !== 'function')) {
    fail('server plugin serviceProviders must be an array of provider constructors');
  }
  const normalized = normalizePlugin(definition);
  return Object.freeze({ ...normalized, [pluginDefinition]: true, name, database: Object.keys(database || {}) });
}

function defineRoutes(scope, createRouter) {
  if (typeof createRouter !== 'function') fail('an executable route factory is required');
  return Object.freeze({ [routeDefinition]: true, scope, createRouter });
}
export const defineApiRoutes = (factory) => defineRoutes('api', factory);
export const defineRootRoutes = (factory) => defineRoutes('root', factory);

export function describeRoute(spec) {
  if (!spec || typeof spec !== 'object' || Array.isArray(spec)) fail('describeRoute requires an OpenAPI operation');
  const middleware = () => fail('route descriptions must be extracted before dispatch');
  descriptions.set(middleware, spec);
  return middleware;
}

export function apiValidator(target, schema) {
  if (!['json', 'param', 'query', 'header'].includes(target) || !schema?._zod) fail('apiValidator requires a Zod JSON, parameter, query or header schema');
  const middleware = () => fail('input validators must be extracted before dispatch');
  validators.set(middleware, { target, schema });
  return middleware;
}

export function parseApiInput(schema, input) {
  const result = schema.safeParse(input);
  if (!result.success) throw new ApiError({ status: 'INVALID_ARGUMENT', domain: 'app', reason: 'INVALID_INPUT', message: 'Invalid input.',
    fieldViolations: result.error.issues.map(issue => ({ field: issue.path.join('.'), description: issue.message })) });
  return result.data;
}

export function apiBodyLimitMiddleware(maxBytes) {
  return (ctx, next) => {
    if (ctx.req.raw.byteLength > maxBytes) throw new ApiError({
      status: 'INVALID_ARGUMENT', reason: 'BODY_TOO_LARGE', domain: 'app', httpStatus: 413,
      message: `The request body exceeds the application's limit of ${maxBytes} bytes.`,
    });
    return next();
  };
}

export function bodyLimit({ maxSize, onError }) {
  if (!Number.isSafeInteger(maxSize) || maxSize < 1 || typeof onError !== 'function') fail('unsupported body limit');
  const guard = () => fail('body limit requires a request');
  bodyLimits.set(guard, { maxSize, onError });
  return guard;
}

export function defineRepositoryApiRoutes({ repositories }) {
  return defineApiRoutes(() => {
    const router = new Hono();
    for (const { name, collection, connection, policy, actions } of repositories) {
      for (const [action, options] of Object.entries(actions)) {
        const handler = () => fail('repository requires native dispatch');
        nativeRepositories.set(handler, { name, collection, connection, policy: fileRepository ? fileRepository.normalizeRepositoryPolicy(policy) : policy, action, options });
        router.post(`/${name}/${action}`, handler);
      }
    }
    return router;
  });
}

export class ApiError extends Error {
  constructor({ status, domain, reason, message, localizedMessage, metadata, fieldViolations, httpStatus }) {
    super(message);
    this.options = { status, domain, reason, message, localizedMessage, metadata, fieldViolations, httpStatus };
    this.domain = domain;
    this.reason = reason;
    this.status = status;
    this.metadata = metadata;
    this.code = httpStatus ?? (status === 'RESOURCE_EXHAUSTED' ? 429 : undefined);
  }
}

export function apiErrorHandler(error) {
  // The Go API layer renders validation and execution errors.
  if (explorer) return Promise.reject(error);
  throw error;
}

const schemaResolver = Symbol('schema resolver');
export function resolver(schema, direction = 'output') {
  if (!schema?._zod || !['input', 'output'].includes(direction)) fail('expected a Zod schema and a valid schema direction');
  return { [schemaResolver]: (schemas) => convertSchema(schema, direction, schemas) };
}

const schemaValue = (value, schemas) => value?._zod ? convertSchema(value, 'output', schemas) : documentValue(value, schemas);
const jsonResponse = (schema, description) => ({ description, content: { 'application/json': { schema } } });
export const dataResponse = (value, description = 'Success.') => jsonResponse({ [schemaResolver]: (schemas) => ({
  type: 'object', required: ['data'], properties: { data: schemaValue(value, schemas) },
}) }, description);
export const listResponse = (item, meta = { $ref: '#/components/schemas/ApiListMeta' }, description = 'Success.') =>
  jsonResponse({ [schemaResolver]: (schemas) => ({
    type: 'object', required: ['data', 'meta'],
    properties: { data: { type: 'array', items: schemaValue(item, schemas) }, meta: schemaValue(meta, schemas) },
  }) }, description);
export const emptyResponse = (description = 'No content.') => ({ description });
const errors = {
  400: 'BadRequest', 401: 'Unauthenticated', 403: 'PermissionDenied', 404: 'NotFound', 409: 'Conflict',
  413: 'PayloadTooLarge', 415: 'UnsupportedMediaType', 429: 'TooManyRequests', 500: 'InternalError',
  501: 'NotImplemented', 503: 'Unavailable', 504: 'DeadlineExceeded',
};
export function apiErrorResponse(code, description) {
  if (!Object.hasOwn(errors, code)) fail('unsupported API error status: ' + code);
  if (description !== undefined) return jsonResponse({ $ref: '#/components/schemas/ApiErrorBody' }, description);
  return { $ref: '#/components/responses/' + errors[code] };
}
export const apiErrorResponses = Object.freeze({ 401: apiErrorResponse(401), 403: apiErrorResponse(403), 500: apiErrorResponse(500) });

function documentValue(value, schemas) {
  if (value == null || ['string', 'number', 'boolean'].includes(typeof value)) return value;
  if (typeof value !== 'object') fail('an OpenAPI operation must contain serializable values');
  if (value[schemaResolver]) return value[schemaResolver](schemas);
  if (value._zod) return convertSchema(value, 'output', schemas);
  if (Array.isArray(value)) return value.map((item) => documentValue(item, schemas));
  if (Object.getPrototypeOf(value) !== Object.prototype && Object.getPrototypeOf(value) !== null) fail('unsupported OpenAPI metadata value');
  return Object.fromEntries(Object.entries(value).filter(([, item]) => item !== undefined).map(([key, item]) => [key, documentValue(item, schemas)]));
}

function segments(path) {
  if (path === '*' || path === '/*') return ['*'];
  if (typeof path !== 'string' || !path.startsWith('/')) fail('expected an absolute Hono path');
  const parts = path.slice(1).split('/');
  for (const [i, part] of parts.entries()) {
    if ((part === '*' || part === '') && i === parts.length - 1) continue;
    if (!/^(?::[A-Za-z_][A-Za-z0-9_]*|[A-Za-z0-9_.~-]+)$/.test(part) || part === '.' || part === '..') fail('unsupported Hono path: ' + path);
  }
  return parts;
}

// Report whether the two declarations intersect, and whether the first covers
// every path accepted by the second. A catch-all includes its bare prefix.
function coverage(pattern, endpoint) {
  let covers = true;
  for (let i = 0; i < pattern.length; i++) {
    const matcher = pattern[i];
    if (matcher === '*') return { intersects: true, covers };
    const part = endpoint[i];
    if (part === '*') return { intersects: true, covers: false };
    if (part === undefined || (matcher === '' || part === '') && matcher !== part) return { intersects: false };
    if (matcher.startsWith(':')) continue;
    if (part.startsWith(':')) covers = false;
    else if (part !== matcher) return { intersects: false };
  }
  // Hono also matches /name itself for a /name/* middleware declaration.
  const sameLength = pattern.length === endpoint.length;
  return { intersects: sameLength || endpoint[pattern.length] === '*', covers: sameLength && covers };
}

function disjointNumber(route, other) {
  if (route.numeric === undefined) return false;
  const part = other.parts[route.numeric];
  return part !== undefined && part !== '*' && !part.startsWith(':') && !/^\d+$/.test(part);
}

function collect(plugin, app, prepared) {
  const endpoints = [];
  const middleware = [];
  const mounted = new Map();
  let index = 0;
  for (const contribution of plugin.routes) {
    if (!contribution?.[routeDefinition]) fail('unsupported route contribution');
    const { scope } = contribution;
    const router = prepared ? prepared.get(contribution) : contribution.createRouter(app);
    if (!routers.has(router)) fail('the route factory must synchronously return a supported Hono router');
    let pending;
    for (const entry of router.routes) {
      index++;
      const { method, path, handler } = entry;
      const auth = handler === requiresAuthentication || handler === requiresScopedKeys || ruleGuards.has(handler) || approvalGuards.has(handler);
      const spec = descriptions.get(handler);
      const validator = validators.get(handler);
      const authz = handler === withAuthorization || actionGuards.has(handler) || ruleGuards.has(handler);
      if (method === 'ALL' && (auth || authz || handler.length === 2 || bodyLimits.has(handler) || repositoryGuards.has(handler))) {
        const limit = bodyLimits.get(handler);
        const repository = repositoryGuards.get(handler);
        if (pending) fail('unsupported standalone Hono middleware');
        if (handler === requiresScopedKeys) fail('scoped credentials require an inline permission guard');
        for (const match of checkOptionalParameter(path) ?? [path]) {
          const guard = { scope, path: match === '*' ? '/*' : match, parts: segments(match), index, used: false, auth, authz, handler, limit, repository };
          middleware.push(guard);
          if (mounts.has(handler) || (allRoutes.has(entry) && !auth && !authz && !limit && !repository)) {
            guard.mount = true;
            const key = scope + ':' + guard.path;
            if (!mounted.has(key)) mounted.set(key, { scope, method, path: guard.path, parts: guard.parts, auth: false, before: [],
              mountIndex: index, onError: errorHandlers.get(entry) ?? errorHandlers.get(router), handler: ctx => ctx.notFound() });
          }
        }
        continue;
      }
      if (method !== 'ALL' && !methods.has(method)) fail('unsupported Hono route method: ' + method);
      if (pending && (pending.path !== path || pending.method !== method)) fail('inline middleware must be followed by its route handler');
      const inlineLimit = bodyLimits.get(handler);
      if (inlineLimit) {
        pending ??= { path, method, auth: false, validators: new Map(), guards: [] };
        if (pending.validators.size) fail('body limit must precede validation');
        pending.guards.push((ctx, next) => ctx.req.raw.byteLength > inlineLimit.maxSize ? inlineLimit.onError(ctx) : next());
        continue;
      }
      const guard = typeof handler === 'function' && handler.length === 2 && !spec && !validator;
      if (auth || authz || spec || validator || guard) {
        pending ??= { path, method, auth: false, validators: new Map(), guards: [] };
        if ((guard || authz) && pending.validators.size) fail('inline authorization must precede validation');
        pending.authz ||= authz;
        if (guard) pending.guards.push(handler);
        if (spec && pending.spec) fail('multiple descriptions for route ' + path);
        if (validator && pending.validators.has(validator.target)) fail('duplicate validator for route ' + path);
        pending.auth ||= auth;
        pending.scopedKeys ||= handler === requiresScopedKeys || users?.scoped.has(handler) || approvalGuards.get(handler) === true;
        pending.spec ??= spec;
        if (validator) pending.validators.set(validator.target, validator.schema);
        continue;
      }
      if (typeof handler !== 'function' || handler.length > 1) fail('expected a terminal Hono handler for ' + path);
      for (const match of checkOptionalParameter(path) ?? [path]) {
        const constrained = plugin.name === '@nocobase/app-plugin-approvals' && match === '/approvalFlows/documents/:id{[0-9]+}/events';
        const route = constrained ? match.replace('{[0-9]+}', '') : match;
        endpoints.push({ scope, method, path: route === '*' ? '/*' : route, parts: segments(route), numeric: constrained ? 2 : undefined, handler, index, guards: pending?.guards, repository: nativeRepositories.get(handler), before: [],
          auth: pending?.auth || false, scopedKeys: pending?.scopedKeys, authz: pending?.authz, spec: pending?.spec, validators: pending?.validators,
          onError: errorHandlers.get(entry) ?? errorHandlers.get(router) });
      }
      pending = undefined;
    }
    if (pending) fail('route contribution has inline middleware without a terminal handler');
  }
  for (const endpoint of [...mounted.values()].sort((a, b) => b.parts.length - a.parts.length)) {
    if (endpoints.some(other => other.scope === endpoint.scope && other.method === 'ALL' && other.path === endpoint.path)) continue;
    endpoint.index = ++index;
    endpoints.push(endpoint);
  }
  for (const guard of middleware) {
    for (const endpoint of endpoints) {
      if (guard.scope !== endpoint.scope) continue;
      if (guard.repository && guard.repository.repository !== endpoint.repository?.name) continue;
      const { intersects, covers } = coverage(guard.parts, endpoint.parts);
      if (!intersects) continue;
      if (guard.mount && guard.index > endpoint.index) continue;
      if (guard.mount && endpoint.mountIndex && !covers && coverage(endpoint.parts, guard.parts).covers) continue;
      if (endpoint.mountIndex && guard.index > endpoint.mountIndex && (guard.auth || guard.authz)) fail('authentication middleware must precede mounted handlers: ' + endpoint.path);
      if (guard.index > endpoint.index && Array.isArray(endpoint.spec?.security) && endpoint.spec.security.length === 0) continue;
      if (!covers || guard.index > endpoint.index) fail('authentication middleware must precede and cover the entire route: ' + endpoint.path);
      if (guard.auth) endpoint.standaloneAuth = true;
      else if (guard.authz) {
        endpoint.authz = true;
        if (actionGuards.has(guard.handler)) endpoint.before.push(guard);
      } else if (guard.limit) {
        const { maxSize, onError } = guard.limit;
        endpoint.before.push((ctx, next) => ctx.req.raw.byteLength > maxSize ? onError(ctx) : next());
      } else if (guard.repository) {
        const { repository, resource, actions } = guard.repository;
        const target = endpoint.repository;
        if (!target || target.name !== repository) continue;
        if (!actions[target.action] || target.check) fail('invalid repository authorization');
        target.check = { resource, action: actions[target.action] };
        endpoint.before.push(async (ctx, next) => { authorize('repository', target.check); await next(); });
      } else endpoint.before.push(guard);
      guard.used = true;
    }
  }
  for (const [i, endpoint] of endpoints.entries()) {
    if (endpoint.repository && (!prepared || (!endpoint.repository.check && !(fileRepository && endpoint.standaloneAuth)))) fail('native repository requires an authorization binding');
    if (endpoint.before.length) endpoint.guards = endpoint.before.concat(endpoint.guards ?? []);
    if (endpoint.authz && !endpoint.standaloneAuth && !endpoint.auth) fail('authorization requires authentication');
    for (let j = 0; j < i; j++) {
      const previous = endpoints[j];
      if (endpoint.scope !== previous.scope || (endpoint.method !== previous.method && endpoint.method !== 'ALL' && previous.method !== 'ALL')) continue;
      if (apiKeys && endpoint.path === '/apiKeys/:keyId/catalog' && ['/apiKeys/objects/:business', '/apiKeys/scopeObjects/:group'].includes(previous.path)) continue;
      if (roleAdministration && previous.path === '/authorization/permissionSets/subjects/:type' && endpoint.path === '/authorization/permissionSets/:key/assignments') continue;
      if (disjointNumber(endpoint, previous) || disjointNumber(previous, endpoint)) continue;
      const match = coverage(endpoint.parts, previous.parts);
      // ServeMux chooses the more specific route, while Hono chooses the first.
      if (match.intersects && (!match.covers || coverage(previous.parts, endpoint.parts).covers)) {
        fail('overlapping Hono routes: ' + previous.path + ' and ' + endpoint.path);
      }
    }
  }
  return { endpoints, middleware: middleware.filter(entry => entry.auth) };
}

export function inspectApiRoutes(router, prefix = '/api') {
  const routes = [defineApiRoutes(() => router)];
  return collect({ routes }).endpoints.map(({ method, path, spec }) => ({
    method, path: prefix.replace(/\/$/, '') + path, declared: !!spec, hidden: !!spec?.hide,
    ...(spec?.operationId && { operationId: spec.operationId }),
    ...(spec?.tags?.length && { tags: [...new Set(spec.tags)] }),
    ...(spec?.summary && { summary: spec.summary }),
  }));
}

function responseContext(request, validated, endpoint, prefix) {
  const base = endpoint.scope === 'api' ? prefix : '';
  let routePath, routeIndex;
  function selectRoute(path, index) {
    routeIndex = index;
    routePath = base && path === '/' ? base : base + path;
  }
  const response = Symbol('Hono response');
  const headers = Object.create(null);
  let status = 200;
  function header(name, value, options) {
    const key = name.toLowerCase();
    if (value === undefined) delete headers[key];
    else if (options?.append && headers[key]) headers[key].push(String(value));
    else headers[key] = [String(value)];
  }
  function send(body, init, extra, contentType) {
    if (contentType && !headers['content-type']) header('content-type', contentType);
    const initStatus = typeof init === 'number' ? init : init?.status;
    for (const [name, value] of Object.entries(typeof init === 'object' ? init?.headers || {} : extra || {})) header(name, value);
    const code = initStatus ?? status;
    return { [response]: true, status: code, ok: code >= 200 && code < 300, headers: responseHeaders, body };
  }
  const value = (record, name) => Object.hasOwn(record, name) ? record[name] : undefined;
  const auth = request.userId ? Object.freeze({ user: Object.freeze({ id: request.userId, ...notice?.actor(endpoint) }), ...((apiKeys || users || mailCore) && { session: Object.freeze({}) }) }) : undefined;
  const variables = Object.create(null);
  Object.defineProperties(variables, { auth: { value: auth }, authz: { value: endpoint.authz ? users?.context(authz) ?? authz : undefined } });
  if (request.discovery?.browserSession === true) Object.defineProperty(variables, 'browserSession', { value: true });
  let finalized;
  const responseHeaders = Object.freeze({
    get: name => headers[name.toLowerCase()]?.join(', ') ?? null,
    has: name => Object.hasOwn(headers, name.toLowerCase()),
    set: (name, value) => header(name, value),
    append: (name, value) => header(name, value, { append: true }),
    delete: name => header(name, undefined),
  });
  let bodyRequest;
  function honoRequest() {
    if (!bodyRequest) {
      const init = { method: request.method, headers: request.headers };
      if (request.byteLength && !['GET', 'HEAD'].includes(request.method)) init.body = configuration && request.method === 'POST' ? configuration.request() : request.binary ? decode(request.binary) : request.body;
      const raw = new Request(request.url, init);
      if (request.file?.upload) Object.defineProperty(raw, 'body', { value: request.file.id });
      if (!request.headers['content-type']) raw.headers.delete('content-type');
      Object.defineProperty(raw, 'byteLength', { value: request.byteLength });
      bodyRequest = new HonoRequest(raw, request.path);
    }
    return bodyRequest;
  }
  const ctx = {
    get finalized() { return finalized !== undefined; },
    get res() { return finalized ?? send(null); },
    set res(result) {
      if (!result?.[response] && !(result instanceof Response)) fail('expected a Hono response');
      finalized = result;
    },
    var: variables,
    set: (name, entry) => { variables[name] = entry; },
    get: (name) => value(variables, name),
    req: Object.freeze({
      method: request.method, path: request.path, url: request.url,
      get routePath() { return routePath; },
      get routeIndex() { return routeIndex; },
      set routeIndex(index) { routeIndex = index; },
      get raw() { return honoRequest().raw; },
      get bodyCache() { return honoRequest().bodyCache; },
      arrayBuffer: () => honoRequest().arrayBuffer(),
      blob: () => honoRequest().blob(),
      bytes: () => honoRequest().bytes(),
      formData: () => mailCore && endpoint.method === 'POST' && endpoint.path === '/mail/attachments'
        ? mailCore.uploadForm() : honoRequest().formData(),
      parseBody: options => honoRequest().parseBody(options),
      param: (name) => name === undefined ? request.params : value(request.params, name),
      query: (name) => name === undefined ? Object.fromEntries(Object.entries(request.query).map(([key, values]) => [key, values[0]])) : value(request.query, name)?.[0],
      queries: (name) => name === undefined ? request.query : value(request.query, name),
      header: (name) => name === undefined ? request.headers : value(request.headers, name.toLowerCase()),
      text: () => honoRequest().text(),
      json: () => honoRequest().json(),
      valid: (target) => validated[target],
    }),
    header,
    status: (code) => { status = code; },
    json: (body, init, extra) => send(JSON.stringify(body), init, extra, 'application/json'),
    text: (body, init, extra) => send(String(body), init, extra, 'text/plain; charset=UTF-8'),
    html: (body, init, extra) => send(String(body), init, extra, 'text/html; charset=UTF-8'),
    body: (body, init, extra) => send(body, init, extra),
    redirect: (location, code = 302) => send(null, code, { location }),
    notFound() {
      if (endpoint.scope === 'root') return ctx.text('404 Not Found', 404);
      throw new ApiError({ status: 'NOT_FOUND', reason: 'ROUTE_NOT_FOUND', domain: 'app', message: `No API route matches ${request.method} ${request.path}.` });
    },
  };
  return { ctx: Object.freeze(ctx), response, headers, selectRoute };
}

const describeRouteEntry = ({ scope, method, path, auth, standaloneAuth, authz, scopedKeys }) => ({ scope, method, path, auth, standaloneAuth: Boolean(standaloneAuth), ...(authz && { authz: true }), ...(scopedKeys && { scopedKeys: true }) });

function manifest(plugin, { endpoints, middleware }) {
  const schemas = Object.create(null);
  const routes = endpoints.map((endpoint) => {
    const route = { ...describeRouteEntry(endpoint), index: endpoint.index, repository: endpoint.repository };
    if (endpoint.path === '/auth/*' && endpoint.spec?.hide === true) route.hidden = true;
    for (const guard of endpoint.guards ?? []) {
      if (probeAudit.has(guard)) route.probeAudit = probeAudit.get(guard);
    }
    if (scheduler) route.schedulerAudit = scheduler.audit(endpoint.guards);
    if (apiKeys) route.schedulerAudit = apiKeys.audit(endpoint.guards);
    if (department) route.departmentAudit = department.audit(endpoint.guards);
    if (users) route.usersAudit = users.audit(endpoint.guards);
    if (endpoint.scope === 'api' && endpoint.spec && endpoint.spec.hide !== true) {
      const operation = documentValue(endpoint.spec, schemas);
      for (const [target, schema] of endpoint.validators ?? []) {
        const input = convertSchema(schema, 'input', schemas);
        if (target === 'json') {
          operation.requestBody ??= { content: { 'application/json': { schema: input } } };
        } else {
          const definition = input.$ref ? schemas[input.$ref.split('/').at(-1)] : input;
          operation.parameters ??= [];
          const location = target === 'param' ? 'path' : target;
          for (const [name, field] of Object.entries(definition.properties ?? {})) {
            if (location === 'path' && !endpoint.parts.includes(':' + name)) continue;
            if (!operation.parameters.some((p) => p.in === location && p.name === name)) {
              const required = location === 'path' || Boolean(definition.required?.includes(name));
              operation.parameters.push({ name, in: location, required, schema: field });
            }
          }
        }
        operation.responses ??= {};
        operation.responses[400] ??= apiErrorResponse(400);
      }
      route.operation = operation;
    }
    return route;
  });
  const guards = middleware.map(({ scope, path, index, used }) => ({ scope, path, index, used }));
  const configuration = !!(plugin.configVariants?.length || plugin.requiredConfigSections?.length);
  return { owner: plugin.name, routes, guards, schemas, database: plugin.database, configuration };
}

let concurrency, updateConfig;
export function installConcurrency(adapter) {
  concurrency = adapter;
  requireServiceHost();
}

let workflow;
export function installWorkflowServices(install) {
  workflow = install;
}

let mailCore;
export function installMailCore(binding) { mailCore = binding; requireServiceHost(); }
let mail;
export function installMail(binding) {
  mail = binding;
}

let inbox;
export function installInbox(usersToken, loggingToken) {
  inbox = { usersToken, loggingToken };
}
async function inboxOperation({ operation, message, userId, recipient, notificationId, deliveryId }) {
  const { audience, channel, provider } = inbox.runtime;
  switch (operation) {
    case 'resolve': return (await audience.resolveUsers([userId])).get(userId);
    case 'compose': return audience.compose({ body: '', ...message }, [recipient]);
    case 'validate': return channel.validateMessage(message);
    case 'send': {
      const input = { notificationId, deliveryId, recipient: typeof recipient === 'string' ? { userId: recipient } : recipient, message };
      return provider.send({ ...input, message: await channel.prepare(input) });
    }
    default: throw new Error('Unknown inbox operation');
  }
}

let notificationChannels;
export function installNotificationChannels(token, registry) {
  requireServiceHost();
  notificationChannels = { token, registry };
}

let notifications;
export function installNotifications(binding) {
  notifications = binding;
}

const approvalGuards = new WeakMap();
const approvalCatalogs = new WeakMap();
const approvalOperations = new WeakMap();
const approvalPickers = new WeakMap();
export function approvalPicker() {
  let snapshot = approvalPickers.get(activeOutput);
  if (!snapshot) {
    const output = activeOutput;
    snapshot = deferRead();
    approvalPickers.set(output, snapshot);
  }
  return snapshot;
}
export function approvalGuard(handler, personOnly) {
  approvalGuards.set(handler, !personOnly);
  return handler;
}
export function approvalViews() {
  const views = approvalCatalogs.get(activeOutput);
  if (!views) fail('Approval functions unavailable');
  return views;
}
export function declaredRouteActionsOf(ctx) {
  const cli = approvalOperations.get(ctx);
  if (!cli) fail('Undeclared approval operation');
  return cli;
}
const approvalAuthentication = Object.freeze({ required(options) {
  if (options !== undefined && (options?.scopedKeys !== true || Object.keys(options).length !== 1)) fail('Expected approval credentials');
  return (ctx, next) => {
    if (!ctx.get('auth')?.user.id || !approvalOperations.has(ctx)) fail('Missing approval identity');
    return next();
  };
} });

export const approvalFunctionsToken = createServiceToken('@nocobase/app-plugin-approvals/functions');
let approvalFunctions, nextApprovalCall = 0;
const approvalHandlers = new Map(), approvalCallbacks = new Map();
export function installApprovalFunctions(Registry) {
  globalThis.structuredClone ??= value => JSON.parse(JSON.stringify(value));
  approvalFunctions = new Registry();
  const register = approvalFunctions.register.bind(approvalFunctions);
  approvalFunctions.register = definition => {
    register(definition);
    approvalHandlers.set(definition.name, definition.run.bind(definition));
  };
}

const approvalCalls = new Map();

function dispatchApproval(input) {
  const { ticket } = input;
  let state = approvalCalls.get(ticket);
  if (input.abort) {
    if (approvalCalls.delete(ticket)) {
      state.timers.clear();
      state.controller.abort(input.timeout ? Error('Approval function timed out.') : undefined);
    }
    return { value: null };
  }
  if (input.resume) {
    if (!state) return { error: 'Approval function is no longer running' };
    try {
      const now = Date.now();
      for (const [id, timer] of [...state.timers]) {
        if (timer.at <= now && state.timers.delete(id)) timer.fn();
      }
    } catch (error) {
      approvalCalls.delete(ticket);
      state.controller.abort(error);
      return { error: errorMessage(error) };
    }
  } else {
    state = { controller: new AbortController(), timers: new Map() };
    approvalCalls.set(ticket, state);
    invokeApproval(input, state.controller.signal).then(
      answer => { state.answer = answer; }, error => { state.error = errorMessage(error); },
    );
  }
  return { get value() {
    if (state.answer !== undefined || state.error !== undefined) {
      approvalCalls.delete(ticket);
      state.timers.clear();
      return { answer: state.answer };
    }
    let next;
    for (const { at } of state.timers.values()) next = next === undefined ? at : Math.min(at, next);
    return { waiting: true, next };
  }, get error() { return state.error; } };
}

async function invokeApproval(input, signal) {
  if (input.finish) {
    const callbacks = approvalCallbacks.get(input.finish);
    approvalCallbacks.delete(input.finish);
    if (!callbacks) fail('Unknown approval transaction');
    if (input.committed) {
      let failed = false;
      for (const work of callbacks) {
        try { await work(); } catch { failed = true; }
      }
      if (failed) fail('Approval transaction callback failed');
    }
    return null;
  }
  const fn = approvalFunctions.get(input.name);
  if (input.async) {
    if (!fn || !['async', 'both'].includes(fn.view.delivery) || input.before) fail('Unavailable approval function');
    const args = await fn.parseArgs(input.args);
    if (!input.validateOnly) {
      const context = Object.freeze({delivery: 'async', actor: input.actor, idempotencyKey: input.idempotencyKey,
        container: services, signal });
      signal.throwIfAborted();
      await fn.parseResult(await approvalHandlers.get(input.name)(context, args));
    }
    return {};
  }
  if (!fn || fn.view.delivery === 'async' || input.before && !fn.view.readOnly) fail('Unavailable approval function');
  const methods = ['findOne', 'findMany', 'count', 'exists'];
  if (!input.before) methods.push('createOne', 'updateMany', 'upsertOne', 'deleteMany');
  const callbacks = [], output = {};
  let active = true;
  const ensureActive = () => { signal.throwIfAborted(); if (!active) fail('Approval transaction is closed'); };
  const post = () => { ensureActive(); if (input.before) fail('Only available to post hooks'); };
  const db = Object.freeze({repository: collection => Object.freeze(Object.fromEntries(methods.map(operation =>
    [operation, async (options = {}) => {
      ensureActive();
      const result = __nocobaseHost('approval.repository', { ticket: input.ticket, collection, operation, options });
      if (Object.hasOwn(result, 'error')) throw Error(result.error);
      return result.value;
    }])))});
  const context = Object.freeze({delivery: 'sync', actor: input.actor, idempotencyKey: input.idempotencyKey,
    db, transaction: db, container: services, signal,
    afterCommit(work) { post(); if (typeof work !== 'function') fail('Expected a callback'); callbacks.push(work); },
    async setRefKey(key) {
      post();
      if (key !== null && (typeof key !== 'string' || key.length > 255)) fail('Invalid business reference');
      output.refChanged = true;
      output.reference = key;
    },
  });
  try {
    // The host enforces the function deadline, including both schema parses.
    const args = await fn.parseArgs(input.args);
    ensureActive();
    output.value = await fn.parseResult(await approvalHandlers.get(input.name)(context, args));
    ensureActive();
    if (callbacks.length) approvalCallbacks.set(output.pending = ++nextApprovalCall, callbacks);
    return output;
  } finally { active = false; }
}

let createLDAP, ldapHost;
export function installLDAP(factory) { createLDAP = factory; }
let foundation;
export function installFoundation(factory) { foundation = factory; }
let fileFactory, files;
let fileRepository;
export function installFileRepository(adapter) { fileRepository = adapter; requireServiceHost(); }
export function installFiles(factory) { fileFactory = factory; requireServiceHost(); }
let schedulerFactory, scheduler;
export function installScheduler(factory) { schedulerFactory = factory; requireServiceHost(); }
let createConfiguration, configuration;
export function installConfiguration(create) { createConfiguration = create; requireServiceHost(); }
let explorer;
export function installExplorer(adapter) { explorer = adapter; }
let knowledgeAdmin;
export function installKnowledgeAdmin(lifecycle) { knowledgeAdmin = lifecycle; }
let rechunk;
export function installRechunk(run) { rechunk = run; }
let webPush;
export function installWebPush(adapter) { webPush = adapter; }

let verification;
export function installVerification(adapter) { verification = adapter; }
let tableSettings, stockTables;
export function installTableSettings(handler) { tableSettings = handler; }
export const tableViewSourcesToken = createServiceToken('@nocobase/app-plugin-table-views/sources');
const tables = new Map();
let tablePermissions = false;
let tablesSealed = false;
const tableSources = Object.freeze({
  get: key => tables.get(key),
  register(source, access) {
    if (tablesSealed) fail('Table sources must be registered during boot');
    const key = source.key;
    if (tables.has(key)) fail(`Table "${key}" is already registered.`);
    if (!['canRead', 'canCustomize', 'canPublish'].every(name => typeof access?.[name] === 'function')) fail('Invalid table view access');
    const entry = { source, access };
    tables.set(key, entry);
    return () => {
      if (tablesSealed && !shutdownStarted) fail('Table sources must remain registered until shutdown');
      if (tables.get(key) === entry) tables.delete(key);
    };
  },
});

export function registerTableViewPermissions(service, options = {}) {
  if (tablesSealed || tablePermissions || service !== authorization) fail('Invalid table view permission registration');
  if (options.section === undefined) {
    service.ui.sections.add({name:'tableViews', parent:'business', title:{key:'tableViews.permissions.section', ns:'@nocobase/app-plugin-table-views'}});
  }
  service.ui.place({type:'resource', id:'tableViews'}, {section: options.section ?? 'tableViews'});
  tablePermissions = true;
}

const extendedSections = new Set();
const workspacePlacements = [];
function permissionRegistry() {
  const ui = createUI().authorizationApi.ui;
  const place = ui.place.bind(ui);
  ui.place = (ref, placement) => {
    place(ref, placement);
    const resource = ref.type ? { type: ref.type, id: ref.id } : { type: 'composite', id: ref.name };
    workspacePlacements.push({ resource, placement: ui.placementOf(resource) });
  };
  const add = ui.sections.add.bind(ui.sections);
  ui.sections.add = definition => {
    const known = ui.sections.has(definition.name);
    add(definition);
    if (!definition.extend) extendedSections.delete(definition.name);
    else if (!known) extendedSections.add(definition.name);
  };
  return ui;
}

function permissionHeadings() {
  if (!permissionUI) return;
  const sections = [];
  for (const {subsections, ...section} of permissionUI.sections.tree()) {
    if (!['business', 'pages', 'administration'].includes(section.name)) sections.push(section);
    for (const child of subsections) {
      if (child.name !== 'authorization') sections.push({...child, extend: extendedSections.has(child.name)});
    }
  }
  return { sections, groups: permissionUI.groups.list() };
}

function permissionPlacement(id) {
  const placement = permissionUI?.placementOf({ type: 'resource', id });
  if (!placement) return;
  const section = permissionUI.sections.get(placement.section);
  if (!section?.parent) fail('Unknown permission subsection: ' + placement.section);
  if (placement.group !== undefined && !permissionUI.groups.has(placement.group)) fail('Unknown permission group: ' + placement.group);
  return { section: section.parent, subsection: section.name, title: section.title, order: placement.order, group: placement.group };
}

async function tableAccess({ key, method, userId }) {
  const entry = tables.get(key);
  if (!entry || !['canRead', 'canCustomize', 'canPublish'].includes(method)) fail('Unknown table access check');
  try {
    const result = await entry.access[method]({ app: providerApp, userId, authz });
    if (method === 'canRead' ? result !== undefined : typeof result !== 'boolean') fail('Invalid table access result');
    return { allowed: method === 'canRead' || result };
  } catch (error) {
    if (error instanceof ApiError) return { problem: error.options };
    if (Denied && error instanceof Denied) return { problem: { status: 'PERMISSION_DENIED', domain: error.domain, reason: error.reason, message: error.message } };
    throw error;
  }
}

export const i18nToken = createServiceToken('@nocobase/app/i18n');
let translations, needsTranslations = false;
export function enableTranslations() { needsTranslations = true; }

async function localeRegistry(plugin) {
  const { I18nRegistry, resolveLocalesContribution } = await import('@nocobase/i18n');
  const registry = new I18nRegistry();
  registry.registerModule(plugin.name, await resolveLocalesContribution(plugin.locales));
  return registry;
}

function localeHost(method, payload) {
  const result = __nocobaseHost('i18n.' + method, payload);
  if (Object.hasOwn(result, 'error')) fail('Cannot load translation resources');
  return result.value;
}

async function initializeTranslations(plugin, app, locales) {
  const { I18nRuntime, resolveLocalesContribution, APP_NS } = await import('@nocobase/i18n');
  const runtime = new I18nRuntime({ locales, defaultLocale: app.config.get('i18n.defaultLocale') ?? 'en-US' });
  app.container.instance(i18nToken, runtime);
  const catalog = typeof __nocobaseHost === 'function' && localeHost('catalog', {});
  for (const { name, locales } of catalog?.namespaces ?? []) {
    if (name === plugin.name && plugin.locales) continue;
    const loaders = Object.fromEntries(locales.map(locale => [locale, async () => localeHost('load', { name, locale })]));
    if (name === catalog.application) runtime.registerApplicationNamespace(name, loaders);
    else runtime.registerNamespace(name, loaders);
  }
  if (plugin.locales) runtime.registerNamespace(plugin.name, await resolveLocalesContribution(plugin.locales));
  await runtime.init();
  translations = async ({ locale, defaultLocale }) => {
    if (defaultLocale && runtime.getDefaultLocale() !== defaultLocale) {
      await runtime.setDefaultLocale(defaultLocale);
      await runtime.changeLanguage(defaultLocale);
    }
    locale ||= runtime.getDefaultLocale();
    await runtime.ensureLocaleLoaded(locale);
    return { locale, t: runtime.getFixedT(APP_NS, locale) };
  };
}

function createApp({ inspectNotice, liveTopics, appName, publicBasePath, tableViews, approvals, policyDatabase, publicPaths = [] }, settings = {}, ownsBroker = false, ruleService, approvalOwner = false) {
  if (policyDatabase) installPolicyDatabase();
  const container = new ServiceContainer();
  ldapHost = createLDAP?.(container, settings, requiresAuthentication);
  container.instance(authenticationToken, approvalOwner ? approvalAuthentication : roleAdministration ? Object.freeze({ ...authentication, addUserInitializer: addRoleUserInitializer }) : users?.authenticate(authentication, requiresScopedKeys) ?? demoAuthentication ?? apiKeys?.authentication ?? ldapHost?.authentication ?? (tableSettings || foundation || explorer || fileFactory || schedulerFactory || createConfiguration ? Object.freeze({ required(options) {
    if (options?.scopedKeys !== true || Object.keys(options).length !== 1) fail('expected scoped credentials');
    return requiresAuthentication;
  } }) : verification ? Object.freeze({ ...authentication, ...verification.authentication }) : authentication));
  if (typeof __nocobaseHost === 'function') {
    const log = level => (...args) => {
      const message = args.slice(0, 16).map(arg => {
        if (arg instanceof Error) return arg.message;
        return arg !== null && typeof arg === 'object' ? '[object]' : String(arg);
      }).join(' ').slice(0, 4096);
      __nocobaseHost('console.log', { level, message });
    };
    globalThis.console = Object.freeze({ child() { return this; }, log: log('info'), info: log('info'), debug: log('debug'), warn: log('warn'), error: log('error') });
    globalThis.crypto = Object.freeze({ randomUUID });
    container.instance(authorizationToken, approvalOwner ? Object.freeze({
      resources: authorization.resources, middleware: authorization.middleware, permissionSets: Object.freeze({ async list() { return (await deferRead()).roles; } }),
    }) : users?.authorization(authorization, withAuthorization) ?? department?.authorization(authorization) ?? organization?.authorization(authorization) ?? apiKeys?.authorization(authorization, authz) ?? ldapHost?.authorization ?? ruleService ?? authorization);
    if (agentSubjects) container.instance(agentsToken, Object.freeze({ subjects: agentSubjects.subjects }));
    if (knowledgeAdmin && settings.knowledge?.agents) {
      container.instance(agentsToken, Object.freeze({onlineAgent: {configurator: knowledgeAdmin.configurator}}));
    }
    if (signInMethods) container.instance(signInMethodsToken, signInMethods);
    if (authenticatorTypes) container.instance(authenticatorTypes.token, authenticatorTypes.registry);
    if (tableViews) container.instance(tableViewSourcesToken, tableSources);
    if (approvals && approvalFunctions) container.instance(approvalFunctionsToken, approvalFunctions);
    notifications?.register(container);
    if (notificationChannels) container.instance(notificationChannels.token, notificationChannels.registry);
    mail?.register(container);
    mailCore?.register(container, () => activeOutput);
    workflow?.(container);
    installTimers();
    installJobTimers(run => approvalCalls.get(run)?.timers);
    container.instance(queueServiceToken, queueService);
    container.instance(messageBrokerServiceToken, ownsBroker ? brokerStore : messageBroker);
    if (!roleAdministration || liveTopics) container.instance(realtimeServiceToken, realtimeService);
    scheduler = schedulerFactory?.(container, settings, () => activeOutput);
    files = fileFactory?.(container, settings, () => activeOutput);
    organization?.register(container, () => activeOutput, requiresAuthentication, withAuthorization);
    department?.register(container, () => activeOutput, requiresAuthentication, withAuthorization);
    users?.register(container, () => activeOutput);
    notice?.register(container, () => activeOutput, inspectNotice);
    fileRepository?.create(container);
    apiKeys?.register(container);
    container.instance(jobExecutorServiceToken, notice?.jobs ?? apiKeys?.jobs ?? scheduler?.jobs ?? jobExecutorService);
    if (explorer) {
      container.instance(explorer.loggingToken, explorer.logging);
      if (settings.database) container.instance(databaseManagerToken, explorer.database(settings.database, () => activeOutput));
    } else container.instance(databaseManagerToken, ownsBroker ? brokerDatabase(databaseManager) : notice?.database ?? mailCore?.database ?? users?.database ?? department?.database ?? organization?.database ?? apiKeys?.database ?? files?.database ?? verification?.database ?? databaseManager);
    verification?.register(container);
    webPush?.register(container);
  }
  const deployment = foundation?.(settings);
  configuration = createConfiguration?.(container, settings);
  const values = new Config({}, foundation ? {} : settings);
  const subscribers = new Map();
  updateConfig = async (path, current) => {
    const previous = values.get(path);
    for (const listener of subscribers.get(path) ?? []) await listener({ current, previous });
    values.set(path, current);
    return null;
  };
  const config = Object.freeze({
    ...configuration?.config,
    ...scheduler?.config,
    ...(files && { provenance: files.provenance }),
    get: key => files ? files.get(key) ?? values.get(key) : scheduler?.config && /^(jobs|scheduler)(\.|$)/.test(key) ? scheduler.config.get(key) : ldapHost && (key === 'ldap' || key === 'auth') ? ldapHost.get(key) : webPush ? webPush.config(key, path => values.get(path)) : verification && key === 'notification' ? verification.channels() : values.get(key), raw: () => values.raw(),
    subscribe(path, listener) {
      if (typeof listener !== 'function') throw new TypeError('Invalid config subscriber');
      if (!subscribers.has(path)) subscribers.set(path, new Set());
      const listeners = subscribers.get(path);
      listeners.add(listener);
      return () => listeners.delete(listener);
    },
    publicPaths: () => [...publicPaths],
    publicValues() {
      const published = new Config();
      for (const path of publicPaths) {
        const value = values.get(path);
        if (value !== undefined) published.set(path, value);
      }
      return published.raw();
    },
  });
  return Object.freeze({ appName, publicBasePath, container, config: mailCore ? mailCore.configure(config) : notice ? notice.configure(config) : apiKeys ? apiKeys.keySettings(config) : config, ...deployment, ...(scheduler && { paths: scheduler.paths }), ...(files && { paths: files.paths }) });
}

let registry;
let services;
let providerApp;
let registeredRoutes;
let shutdownStarted = false;

async function shutdownProviders() {
  if (shutdownStarted) return;
  shutdownStarted = true;
  users?.shutdown();
  await registry?.shutdown();
}

function selectorRecords() {
  return Array.from(selectors.values(), ({ key, title, personal, collections }) => ({ key, title, personal, collections }));
}

let authorizationState;
export function authorizationStartup() {
  if (!authorizationState) fail('Authorization snapshot outside startup');
  return authorizationState;
}

async function lifecycle(plugin, command, application, config, entry) {
  switch (command) {
    case 'selectors':
    case 'boot': {
      const ownsBroker = plugin.name === '@nocobase/app-plugin-message-broker';
      providerApp = createApp(application, config, ownsBroker, ruleHost?.(entry, plugin.name, authorization), plugin.name === '@nocobase/app-plugin-approvals');
      if (ownsBroker) providerApp.container.instance(idGeneratorToken, brokerIDs);
      services = providerApp.container;
      demoDataset?.bind(services, application.demoMode);
      if (plugin.name === '@nocobase/app-plugin-notification-in-app') {
        services.instance(inbox.loggingToken, { getLogger: () => globalThis.console });
        services.instance(inbox.usersToken, { get: id => databaseManager.query().selectFrom('user')
          .select(['id']).where('id', '=', id).where('deletedAt', 'is', null).executeTakeFirst() });
      }
      if (concurrency && plugin.name !== '@nocobase/app-plugin-concurrency') concurrency.bind(services);
      if (plugin.locales || needsTranslations) await initializeTranslations(plugin, providerApp, application.locales);
      if (command === 'boot' && application?.sampleData) services.instance(sampleDataToken, sampleData);
      registry = new ServiceProviderRegistry();
      for (const Provider of plugin.serviceProviders) registry.add(new Provider(providerApp));
      registry.registerAll();
      configuration?.select(providerApp.config, providerApp.appName);
      if (concurrency && plugin.name === '@nocobase/app-plugin-concurrency') concurrency.register(services, application.lockAdapters ?? []);
      await registry.bootAll();
      users?.boot(services, application.userDepartments);
      if (tableSettings) stockTables = services.resolve(entry.tableViewSourcesToken);
      if (verification) services.resolve(entry.verificationServiceToken);
      ldapHost?.boot();
      if (webPush) await webPush.boot(services, entry, notificationChannels.registry);
      if (ownsBroker && !storesRegistered()) throw new Error('Broker provider did not register its stores');
      if (plugin.name === '@nocobase/app-plugin-notification-in-app') {
        inbox.runtime = await notificationChannels.registry.channelType('in-app').create({ container: services }, { type: 'in-app' });
      }
      if (command === 'selectors') return selectorRecords();
      return { functions: approvalFunctions?.list(), signIn: signInMethods && signInView('boot'),
        initialMember: roleAdministration && !!initializeRoleUser,
        channels: notificationChannels?.registry.listChannelTypes().map(item => ({
          ...item, contributor: notificationChannels.registry.channelType(item.type)?.contributor,
        })),
        agentSubjects: agentSubjects?.declarations(),
        knowledgeUsage: knowledgeAdmin?.usage,
        knowledgePrompt: knowledgeAdmin && !!knowledgeAdmin.prompt,
        demoDataset: demoDataset?.describe(),
        authenticators: authenticatorTypes?.registry.list().map(definition => definition.type),
        samples: sampleData.registrations().map(({ name, packageName }) => ({ name, packageName })) };
    }
    case 'routes': {
      files?.register(entry);
      const records = selectorRecords();
      const kinds = await notifications?.boot();
      const prepared = new Map();
      for (const contribution of plugin.routes) prepared.set(contribution, await contribution.createRouter(providerApp));
      registeredRoutes = collect(plugin, providerApp, prepared);
      const resourceDefinitions = authorization.resources.list().map(definition => ({
        ...definition,
        usedOn: definition.usedOn?.map(page => typeof page === 'string' ? { page } : page),
        actionOrder: Object.keys(definition.actions),
        actions: Object.fromEntries(Object.entries(definition.actions).map(([name, action]) => {
          const {on, scopes, ...metadata} = action;
          const grants = resources.getAction(definition.id, name).grants;
          return [name, {...metadata, scopes: grants.map(({actions: [op]}, index) => ({
            slot: definition.collection ?? scopes[index].slot,
            on: op.action,
            fields: op.policy.fields === '*' ? undefined : op.policy.fields,
            relations: op.policy.relations === false ? undefined : op.policy.relations,
          }))}];
        })),
        placement: permissionPlacement(definition.id),
      }));
      tablesSealed = true;
      const tableSources = Array.from(tables.values(), entry => entry.source);
      const tablePlacement = tablePermissions ? permissionPlacement('tableViews') : undefined;
      const headings = permissionHeadings();
      const workspace = permissionUI || collectionDefinitions.length ? { headings, placements: workspacePlacements, collections: collectionDefinitions } : undefined;
      return { ...manifest(plugin, registeredRoutes), kinds, subscriptions: subscriptions(), resources: resourceDefinitions, headings, workspace, records, collections: collectionDefinitions, mailProviders: mail?.boot(), tableSources, tablePermissions, tablePlacement };
    }
    case 'start':
      if (notice) {
        notice.refresh();
        notice.bind(services);
      }
      configuration?.refresh();
      scheduler?.refresh();
      if (roleAdministration) authorizationState = config;
      try { await registry.startAll(); }
      finally { authorizationState = undefined; }
      return knowledgeAdmin?.resumed ?? null;
    case 'ready':
      if (plugin.name === '@nocobase/app-plugin-authentication') readyProblems = config.problems ?? [];
      try { await registry.readyAll(); }
      finally { readyProblems = undefined; }
      return null;
    case 'shutdown':
      await shutdownProviders();
      await configuration?.shutdown();
      return null;
    default:
      fail('unsupported service provider lifecycle phase: ' + command);
  }
}

function errorMessage(error) {
  const message = error?.message || String(error);
  return Array.isArray(error?.errors) ? `${message} ${error.errors.map(errorMessage).join('; ')}` : message;
}

const conversions = new Map();
const attachments = new WeakMap();
let activeOutput;
const probeAdmissions = new WeakMap();
const readIDs = new WeakMap();
const pendingReads = new Map();
export function countProbe(actor) {
  const admission = probeAdmissions.get(activeOutput);
  if (!admission || actor !== admission.actor) fail('Invalid authenticator test admission');
  return admission.count;
}
export function runProbe() {
  const admission = probeAdmissions.get(activeOutput);
  if (!admission || admission.count > 10) fail('Invalid authenticator probe');
  activeDiscovery = undefined;
  return deferRead();
}
export function deferRead() {
  const id = readIDs.get(activeOutput);
  if (!id || pendingReads.has(id)) fail('Invalid deferred read');
  readIDs.delete(activeOutput);
  return new Promise(resolve => {
    activeOutput.readID = id;
    pendingReads.set(id, { resolve, output: activeOutput });
    activeOutput = undefined;
  });
}
const knowledgeReads = new Map();
export function suspendKnowledge(id) {
  if (!activeOutput || knowledgeReads.has(id)) fail('Invalid knowledge continuation');
  return new Promise(resolve => {
    knowledgeReads.set(id, {resolve, output: activeOutput});
    activeOutput = undefined;
  });
}
export function suspendConversion(id, callback) {
  if (!activeOutput || conversions.has(id)) fail('Invalid document continuation');
  conversions.set(id, { callback, output: activeOutput });
  activeOutput = undefined;
}

let serviceHost = false;
export function requireServiceHost() { serviceHost = true; }

export function invoke(plugin, input, entry) {
  if (scheduler) activeOutput = undefined;
  if (!plugin?.[pluginDefinition]) fail('expected a default export from defineServerPlugin');
  if (authenticatorTypes && plugin.serviceProviders.length) enableTranslations();
  const stateful = serviceHost || !!plugin.locales || needsTranslations || plugin.serviceProviders.length > 0 || plugin.routes.some(route => route.createRouter.constructor.name === 'AsyncFunction');
  if (mailCore && input.mailCallback) {
    const output = {};
    activeOutput = output;
    mailCore.callback(services, input.mailCallback).then(
      value => { output.value = value; },
      () => { output.error = 'Mail callback failed'; },
    ).finally(() => { if (activeOutput === output) activeOutput = undefined; });
    return output;
  }
  if (mailCore && input.mailRemoval) {
    const output = {};
    activeOutput = output;
    mailCore.removeBatch().then(
      more => { output.value = more; },
      () => { output.error = 'Mail removal batch failed'; },
    ).finally(() => { if (activeOutput === output) activeOutput = undefined; });
    return output;
  }
  if (mailCore && input.mailResume) {
    activeOutput = mailCore.resume(input.mailResume);
    return activeOutput;
  }
  if (notice && input.noticeResume) {
    activeOutput = notice.resume(input.noticeResume);
    return activeOutput;
  }
  if (notice && input.noticeJob) {
    const output = {};
    activeOutput = output;
    notice.deliver(input.noticeJob).then(
      () => { output.value = true; },
      () => { output.error = 'Notification delivery job failed'; },
    ).finally(() => { if (activeOutput === output) activeOutput = undefined; });
    return output;
  }
  if (input.usersResume && users) {
    activeOutput = users.resume(input.usersResume);
    return activeOutput;
  }
  if (input.departmentResume && department) {
    activeOutput = department.resume(input.departmentResume);
    return activeOutput;
  }
  if (input.schedulerResume && scheduler) {
    const result = scheduler.resume(input.schedulerResume);
    if (!input.schedulerResume.cancel) activeOutput = result;
    return result;
  }
  if (input.organizationResume && organization) {
    activeOutput = organization.resume(input.organizationResume);
    return activeOutput;
  }
  if (input.fileResume && fileRepository) {
    activeOutput = fileRepository.resume(input.fileResume);
    return activeOutput;
  }
  if (input.fileResults && files) {
    activeOutput = files.resume(input.fileResults);
    return activeOutput;
  }
  if (input.readResume) {
    const { id, value, cancel } = input.readResume;
    const pending = pendingReads.get(id);
    pendingReads.delete(id);
    if (cancel) return {};
    if (!pending) fail('Missing deferred read continuation');
    activeOutput = pending.output;
    delete activeOutput.readID;
    pending.resolve(value);
    return activeOutput;
  }
  if (input.knowledgeResume) {
    const {id, value, cancel} = input.knowledgeResume;
    const request = knowledgeReads.get(id);
    knowledgeReads.delete(id);
    if (cancel) return {};
    if (!request) fail('Missing knowledge continuation');
    activeOutput = request.output;
    request.resolve(value);
    return activeOutput;
  }
  if (input.inspection && explorer) {
    activeOutput = explorer.resume(input.inspection);
    return activeOutput;
  }
  if (input.conversion) {
    const { id, cancel, error } = input.conversion;
    const pending = conversions.get(id);
    if (cancel) {
      conversions.delete(id);
      return {};
    }
    if (!pending) fail('Missing document continuation');
    conversions.delete(id);
    // The print route copies its download into a Uint8Array. Only an intact reference can redeem it.
    const reference = error ? undefined : new Uint8Array(id.length);
    if (reference) {
      for (let i = 0; i < id.length; i++) reference[i] = id.charCodeAt(i);
      attachments.set(pending.output, id);
    }
    pending.callback(error, reference);
    return pending.output;
  }
  if (input.knowledgePrompt) return {value: knowledgeAdmin.prompt(input.knowledgePrompt.strategy)};
  if (input.job) return dispatchJob(input.job);
  if (input.approval && !input.approval.finish) return dispatchApproval(input.approval);
  if (input.signIn) return { value: signInView(input.signIn) };
  if (input.initialMember || input.rechunk || input.mailWebhook || input.mailPrune || input.usersComplete || input.departmentDirectory || input.organizationResolve || input.demoDataset || input.sweepIdle || input.pruneSchedules || input.webPush || input.smsDirectory || input.smsIssues || input.smsContent || input.brokerStore || input.inbox || input.channelSummary || input.concurrency || input.agentSubject || input.authenticator || input.queueJob || input.callback || input.delivery || input.service || input.mail || input.selector || input.sample || input.tableAccess || input.approval || input.notificationTemplate || input.notificationStatus) {
    const output = {};
    const result = input.service?.token === 'concurrencyServiceToken' && input.service?.method === 'selectDefault' && plugin.name === '@nocobase/app-plugin-concurrency'
      ? updateConfig('concurrency', input.service.args[0])
      : input.initialMember ? initializeMember(input.initialMember)
      : input.mailWebhook ? mailCore.webhook(services, input.mailWebhook)
      : input.mailPrune ? mailCore.prune(input.mailPrune)
      : input.usersComplete ? users.complete(input.usersComplete)
      : input.departmentDirectory ? department.resolve(input.departmentDirectory)
      : input.organizationResolve ? organization.resolve(input.organizationResolve)
      : input.demoDataset ? demoDataset.invoke(input.demoDataset)
      : input.rechunk ? rechunk(input.rechunk)
      : input.sweepIdle ? apiKeys.sweep()
      : input.pruneSchedules ? scheduler.prune()
      : input.concurrency ? concurrency.select(services, input.concurrency)
      : input.agentSubject ? agentSubjects.invoke(input.agentSubject)
      : input.authenticator ? translations(input).then(({t}) => authenticatorTypes.invoke(plugin, input.authenticator, t))
      : input.brokerStore ? brokerOperation(input.brokerStore, services.resolve(entry.messageBrokerOutboxRelayToken))
      : input.inbox ? inboxOperation(input.inbox)
      : input.webPush ? webPush.invoke(input.webPush)
      : input.smsDirectory ? verification.recipients(services, input.smsDirectory)
      : input.smsIssues ? Promise.resolve().then(() => entry.SmsChannel.prototype.diagnose.call({
          context: { container: { has: token => token === entry.userPhoneDirectoryToken && input.smsIssues.directory } },
          config: { templates: input.smsIssues.templates },
        }))
      : input.smsContent ? Promise.resolve().then(() => entry.SmsChannel.prototype.compose(input.smsContent, [input.smsRecipient]))
      : input.channelSummary ? Promise.resolve().then(() => notificationChannels.registry.describe(input.channelSummary).summary)
      : input.notificationStatus ? notifications.status(input.notificationStatus)
      : input.notificationTemplate ? notifications.template(input.notificationTemplate)
      : input.approval ? invokeApproval(input.approval)
      : input.tableAccess ? tableAccess(input.tableAccess)
      : input.sample ? runSample(input.sample)
      : input.selector ? resolveSelector(input.selector)
      : input.mail ? mail.invoke(input.mail)
      : input.delivery ? deliver(input.delivery)
      : input.service ? callExport(services, entry, input.service)
      : input.queueJob ? dispatchQueue(input.queueJob) : dispatchCallback(input.callback);
    result.then(
      (value) => { output.value = value; },
      (error) => { output.error = errorMessage(error); },
    );
    return output;
  }
  if (input.lifecycle) {
    const output = {};
    // The script runtime drains promise jobs before serializing this object.
    lifecycle(plugin, input.lifecycle, input.application, input.config, entry).then(
      (value) => { output.value = value; },
      async (error) => {
        let message = errorMessage(error);
        if (input.lifecycle !== 'shutdown') {
          try {
            await shutdownProviders();
          } catch (shutdownError) {
            if (shutdownError !== error?.cause) message += ` Shutdown failed: ${errorMessage(shutdownError)}`;
          }
        }
        output.error = message;
      },
    );
    return output;
  }
  if (input.localeResource !== undefined && plugin.locales) {
    const output = {};
    localeRegistry(plugin).then(registry => registry.loadNamespace(plugin.name, input.localeResource)).then(
      value => { output.value = value; }, error => { output.error = errorMessage(error); },
    );
    return output;
  }
  if (input.describe === true && stateful) {
    const output = { owner: plugin.name, stateful, database: plugin.database, fileExposures: fileRepository?.definitions };
    if (plugin.locales || needsTranslations) {
      output.translations = true;
      if (plugin.locales) localeRegistry(plugin).then(
        registry => { output.localeNames = registry.getNamespaceLocales(plugin.name); },
        error => { output.localeError = errorMessage(error); },
      );
      else output.localeNames = [];
    }
    return output;
  }
  const routes = stateful ? registeredRoutes : collect(plugin, createApp(input.application, input.config));
  if (!routes) fail('service provider routes require application startup');
  if (input.describe === true) return manifest(plugin, routes);
  const endpoint = routes.endpoints[input.index];
  if (!endpoint || plugin.name !== input.owner || JSON.stringify(describeRouteEntry(endpoint)) !== JSON.stringify(input.route)) fail('plugin route declaration changed after registration');
  const output = {};
  activeOutput = output;
  fileRepository?.begin(input.request.file, output);
  if (input.request.readID) readIDs.set(output, input.request.readID);
  if (input.request.discovery?.probe) probeAdmissions.set(output, input.request.discovery.probe);
  notice?.refresh();
  if (mailCore && (endpoint.path === '/me/mail/authorizations' || endpoint.path === '/mail/settings/overview' || endpoint.path === '/mail/settings/runtime' || endpoint.path.startsWith('/mail/settings/providers'))) mailCore.refresh();
  const validated = Object.create(null);
  const { ctx, response, headers, selectRoute } = responseContext(input.request, validated, endpoint, input.application.apiPrefix);
  if (plugin.name === '@nocobase/app-plugin-approvals') {
    approvalOperations.set(ctx, endpoint.spec['x-cli']);
    if (input.request.approvalFunctions) approvalCatalogs.set(output, input.request.approvalFunctions);
  }
  if (input.request.protocol) {
    const gateway = { ctx, ...input.request.protocol };
    gateways.set(ctx, gateway);
    gateways.set(ctx.req.raw, gateway);
  }
  async function dispatch() {
    if (configuration && endpoint.path === '/config/appearance') configuration.refresh();
    if (apiKeys && ['/apiKeys/rules', '/apiKeys/grantable', '/apiKeys/scopeOptions', '/apiKeys'].includes(endpoint.path) && (endpoint.method === 'GET' || endpoint.method === 'PATCH' || endpoint.method === 'POST')) apiKeys.refreshKeySettings();
    if (scheduler && endpoint.path === '/scheduler/config') scheduler.refresh();
    for (const [target, schema] of endpoint.validators ?? []) {
      let value = input.request.params;
      if (target === 'header') value = input.request.headers;
      if (target === 'query') {
        value = Object.fromEntries(Object.entries(input.request.query).map(([key, values]) => [key, values.length === 1 ? values[0] : values]));
      }
      if (target === 'json') {
        value = {};
        const contentType = input.request.headers['content-type'];
        if (/^application\/(?:[\w!#$&^.+-]+\+)?json\s*(?:;|$)/i.test(contentType || '')) {
          try {
            value = await ctx.req.json();
          } catch {
            output.malformed = true;
            return;
          }
        }
      }
      const parsed = await schema.safeParseAsync(value);
      if (!parsed.success) {
        output.invalid = parsed.error.issues.map(({ path, message, code }) => ({ path: path.map(String), message, code }));
        return;
      }
      validated[target] = parsed.data;
    }
    if (fileRepository && endpoint.repository) return fileRepository.query();
    if (endpoint.repository) { output.repository = true; return; }
    if (input.request.discovery) {
      activeDiscovery = input.request.discovery;
      try { return await endpoint.handler(ctx); }
      finally { activeDiscovery = undefined; }
    }
    if (scheduler && input.request.readID) await scheduler.begin(input.request.readID, output, endpoint.path === '/scheduler/schedules');
    if (tableSettings) return tableSettings(stockTables, validated, () => endpoint.handler(ctx));
    return endpoint.handler(ctx);
  }
  if (input.request.sessionLocale !== undefined) {
    let locale = input.request.sessionLocale;
    ctx.set('session', Object.freeze({
      async get() { return locale ? { locale } : null; },
      async set(key, value) {
        if (key !== 'locale' || typeof value !== 'string') fail('Invalid locale session update');
        output.sessionLocale = locale = value;
      },
    }));
  }
  async function run(index = 0) {
    if (index === 0 && translations && endpoint.scope === 'api') {
      const { locale, t } = await translations(input.request);
      ctx.set('locale', locale);
      ctx.set('t', t);
    }
    const entry = endpoint.guards?.[index];
    const standalone = entry && typeof entry !== 'function';
    selectRoute(standalone ? entry.path : endpoint.path, index);
    if (!entry) return dispatch();
    const guard = standalone ? entry.handler : entry;
    let called = false;
    const result = await guard(ctx, async () => {
      if (called) fail('next() called multiple times');
      called = true;
      const downstream = await run(index + 1);
      if (downstream !== undefined) ctx.res = downstream;
      if (ctx.finalized) return ctx;
    });
    return result === ctx || result == null ? (ctx.finalized ? ctx.res : undefined) : result;
  }
  run().catch(error => (endpoint.onError ?? apiErrorHandler)(error, ctx)).then(async result => {
    if (output.invalid || output.malformed || output.repository) return;
    if (input.request.protocol) {
      const { command } = gateways.get(ctx);
      if (!command || result !== undefined || Object.keys(headers).length) fail('Invalid authentication dispatch');
      output.protocol = command;
      return;
    }
    if (fileRepository) {
      const attachment = fileRepository.capture(result);
      if (attachment) {
        output.response = { status: result.status, headers, attachment };
        return;
      }
    }
    if (result instanceof Response) {
      for (const [name, value] of result.headers) headers[name] = [value];
      if (result.headers.has('set-cookie')) headers['set-cookie'] = result.headers.getSetCookie();
      result = { [response]: true, status: result.status, body: result.body === null ? null : new Uint8Array(await result.arrayBuffer()) };
    }
    if (result?.[response] && result.body instanceof Uint8Array) {
      const id = attachments.get(output);
      if (configuration?.isDownload(result.body)) {
        result.attachment = 'appearance';
      } else if (id) {
        if (result.body.length !== id.length) fail('Invalid document reference');
        for (let i = 0; i < id.length; i++) {
          if (result.body[i] !== id.charCodeAt(i)) fail('Invalid document reference');
        }
        result.attachment = id;
      } else {
        result.binary = encode(result.body);
      }
      result.body = null;
    }
    if (!result?.[response] || (result.body !== null && typeof result.body !== 'string')) fail('expected a Hono response');
    output.response = { status: result.status, headers, body: result.body, binary: result.binary, attachment: result.attachment };
    if (input.request.discovery?.patch) output.response.settingsPlan = input.request.discovery.patch.plan;
    if (input.request.discovery?.mutation) output.response.settingsPlan = input.request.discovery.mutation.plan;
  }).catch((error) => {
    if (error instanceof ApiError) {
      output.problem = error.options;
      if ((notice || verification || ldapHost || input.request.discovery?.probe) && error.code === 429) output.retryAfter = headers['retry-after']?.[0];
    }
    else if (Denied && error instanceof Denied) output.problem = { status: 'PERMISSION_DENIED', domain: error.domain, reason: error.reason, message: error.message };
    else if (error instanceof RepositoryError) output.problem = error.problem;
    else output.error = 'Hono handler rejected';
  }).finally(() => { if (activeOutput === output) activeOutput = undefined; });
  return output;
}
