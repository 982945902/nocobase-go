import {
  defineRepositoryApiRoutes as validateRoutes,
  type DefineRepositoryApiRoutesOptions,
} from 'nocobase-repository-route-validation';
import { normalizeRepositoryPolicy } from '@nocobase/db';
import type {
  DefineFileRepositoryApiRoutesOptions,
  FileRepositoryApiExposure,
} from '../../../../plugins/app-plugin-file/server/routes.js';
import type {
  NormalizedCreateNode,
  NormalizedDeleteNode,
  NormalizedReadNode,
  NormalizedRelationShapeNode,
  NormalizedRelationWriteNode,
  NormalizedRepositoryPolicy,
  NormalizedWriteNode,
  RepositoryPolicy,
} from '../../../../libs/db/src/repository/policy/types.js';

import {
  defineApiRoutes as upstreamDefineApiRoutes,
  defineRootRoutes as upstreamDefineRootRoutes,
  type AppRouterFactory,
} from 'nocobase-api-route-contribution';

export const apiContributions = new WeakSet();
export const fileRootContributions = new Set<object>();
export const repositoryRouters = new WeakMap();

interface UploadAction {
  maxSize?: number;
  maxFiles?: number;
}

interface FileExposure {
  disk: string;
  storagePrefix?: string;
  accessPath?: string;
  accessMode?: 'stream' | 'redirect';
  uploadOne?: UploadAction;
  uploadMany?: UploadAction;
}

interface PolicyResult {
  policy: Record<string, unknown>;
  normalizedPolicy: NormalizedRepositoryPolicy;
}

interface PolicyOutput extends Partial<PolicyResult> {
  missingPrincipal?: true;
  error?: string;
}

const repositories: Array<{
  exposure: { name: string };
  resolvePolicy?: (auth: unknown) => PolicyResult | Promise<PolicyResult>;
}> = [];

export interface PolicyRequest {
  repository: string;
  auth: unknown;
}

export function defineApiRoutes<T>(factory: AppRouterFactory<T>) {
  if (typeof factory !== 'function') throw new Error('Expected a Repository API router factory.');
  const contribution = upstreamDefineApiRoutes(factory);
  apiContributions.add(contribution);
  return contribution;
}

export function defineRepositoryApiRoutes<P>(options: DefineRepositoryApiRoutesOptions<P>) {
  return declareRepositoryRoutes(options);
}

export function defineFileRepositoryApiRoutes<P>(options: DefineFileRepositoryApiRoutesOptions<P>) {
  assertFileConfig(options, ['repositories', 'principal'], 'File Repository API configuration');
  if (!Array.isArray(options.repositories) || options.repositories.length === 0) {
    throw new Error('File Repository API repositories must be a non-empty array.');
  }
  const paths: string[] = [];
  const files: FileExposure[] = [];
  const crud = options.repositories.map((entry: FileRepositoryApiExposure<P>) => {
    assertFileConfig(entry, [
      'name', 'collection', 'connection', 'disk', 'storagePrefix', 'accessPath', 'accessMode', 'policy', 'actions',
    ], 'File Repository API exposure');
    const { name, collection, connection, disk, storagePrefix, accessPath, accessMode, policy } = entry;
    if (typeof disk !== 'string' || !disk.trim()) throw new Error('File repository disk is required.');
    if (accessMode !== undefined && accessMode !== 'stream' && accessMode !== 'redirect') {
      throw new Error('Invalid file accessMode.');
    }
    const path = accessPath === undefined ? `/uploads/${name}` : accessPath;
    if (typeof path !== 'string' || !/^\/(?:[a-zA-Z0-9_-]+\/)*[a-zA-Z0-9_-]+$/.test(path)) {
      throw new Error('accessPath must be an absolute application path with literal segments and no trailing slash.');
    }
    if (paths.some((other) => other === path || other.startsWith(`${path}/`) || path.startsWith(`${other}/`))) {
      throw new Error(`Conflicting file accessPath: ${path}`);
    }
    paths.push(path);
    assertFileConfig(entry.actions, undefined, 'File Repository API actions');
    const { uploadOne, uploadMany, ...actions } = entry.actions;
    files.push({
      disk,
      accessPath: path,
      accessMode,
      storagePrefix: normalizeStoragePrefix(storagePrefix),
      uploadOne: uploadAction(uploadOne, ['maxSize']),
      uploadMany: uploadAction(uploadMany, ['maxSize', 'maxFiles']),
    });
    return { name, collection, connection, policy, actions };
  });
  const api = declareRepositoryRoutes<P>({ principal: options.principal, repositories: crud }, files);
  const root = upstreamDefineRootRoutes(() => {
    throw new Error('File root routes are supplied by the Go host.');
  });
  fileRootContributions.add(root);
  return [api, root] as const;
}

function assertFileConfig(value: unknown, keys: readonly string[] | undefined, label: string) {
  if (value === null || typeof value !== 'object' ||
      (Object.getPrototypeOf(value) !== Object.prototype && Object.getPrototypeOf(value) !== null)) {
    throw new Error(`${label} must be a plain configuration object.`);
  }
  if (keys) {
    for (const key of Object.keys(value)) {
      if (!keys.includes(key)) throw new Error(`${label}: unsupported option ${key}.`);
    }
  }
}

function normalizeStoragePrefix(value: string | undefined) {
  if (value === undefined) return undefined;
  // Match the file SDK's prefix normalization while preserving omission for the host.
  if (typeof value !== 'string' || /[\u0000-\u001f\u007f-\u009f]/.test(value)) {
    throw new Error('storagePrefix must be a string without control characters.');
  }
  const segments = value.trim().split('/').filter(Boolean);
  if (segments.some((segment) => !/^[a-zA-Z0-9._-]+$/.test(segment) || segment === '.' || segment === '..')) {
    throw new Error('storagePrefix directory segments must contain only ASCII letters, digits, dots, underscores or hyphens; dot path segments are forbidden.');
  }
  return segments.join('/');
}

function uploadAction(value: unknown, keys: ReadonlyArray<keyof UploadAction>): UploadAction | undefined {
  if (value === undefined) return undefined;
  assertFileConfig(value, keys, 'File Repository API upload action');
  const options = value as UploadAction;
  const action: UploadAction = {};
  for (const key of keys) {
    const limit = options[key];
    if (limit !== undefined) {
      if (!Number.isSafeInteger(limit) || limit <= 0) throw new Error(`${key} must be a positive safe integer.`);
      action[key] = limit;
    }
  }
  return action;
}

function declareRepositoryRoutes<P>(options: DefineRepositoryApiRoutesOptions<P>, files?: readonly FileExposure[]) {
  validateRoutes(options);
  if (options.idempotency !== undefined) {
    throw new Error('Repository route idempotency must be supplied by the Go host.');
  }
  const resolvePrincipal = options.principal;
  const declared = options.repositories.map(({ name, collection, connection, actions, policy, computedFields }, index) => {
    if (Object.keys(computedFields ?? {}).length !== 0) {
      throw new Error(`Repository exposure ${name} uses unsupported computed fields.`);
    }
    const route = {
      name,
      collection: collection ?? name,
      connection,
      actions: Object.fromEntries(Object.entries(actions).map(([name, config]) => [name, { ...config }])),
      file: files?.[index],
    };
    if (typeof policy === 'function') {
      if (!resolvePrincipal) throw new Error(`Repository exposure ${name} requires a TypeScript principal resolver.`);
      return {
        exposure: { ...route, dynamicPolicy: true },
        resolvePolicy: (auth: unknown) => policyPrincipal(auth, resolvePrincipal, policy),
      };
    }
    return { exposure: { ...route, ...normalizeAndProject(policy) } };
  });
  repositories.push(...declared);
  const router = Object.freeze({});
  repositoryRouters.set(router, declared.map(({ exposure }) => exposure));
  return Object.freeze({ scope: 'api' as const, createRouter: () => router });
}

export function repositoryExposures(): { exposures: Array<{ name: string }> };
export function repositoryExposures(request: PolicyRequest): PolicyOutput;
export function repositoryExposures(request?: PolicyRequest | null) {
  if (repositories.length === 0) throw new Error('No repository API exposures were declared.');
  if (request == null) return { exposures: repositories.map(({ exposure }) => exposure) };
  const output: PolicyOutput = {};
  writeRepositoryPolicy(request, output);
  return output;
}

export function writeRepositoryPolicy(request: PolicyRequest, output: PolicyOutput) {
  const resolvePolicy = repositories.find(({ exposure }) => exposure.name === request.repository)?.resolvePolicy;
  if (!resolvePolicy) throw new Error(`Expected a dynamic policy for repository ${request.repository}.`);
  try {
    const result = resolvePolicy(request.auth);
    // MoeJS drains bounded promise jobs before serializing the output object.
    if (result instanceof Promise) {
      result.then(
        (policy) => { Object.assign(output, policy); },
        (error: unknown) => {
          if (error === missingPrincipal) output.missingPrincipal = true;
          else output.error = error instanceof Error ? error.message : String(error);
        },
      );
    } else {
      Object.assign(output, result);
    }
  } catch (error) {
    if (error !== missingPrincipal) throw error;
    output.missingPrincipal = true;
  }
}

const missingPrincipal = Symbol('missing repository principal');

function policyPrincipal<P>(
  auth: unknown,
  resolve: NonNullable<DefineRepositoryApiRoutesOptions<P>['principal']>,
  policy: (principal: P) => RepositoryPolicy,
) {
  if (auth === null || typeof auth !== 'object' || Array.isArray(auth)) {
    throw new Error('Expected a Go host authentication object.');
  }
  let unsupported: Error | undefined;
  let resolving = true;
  let missingThen: string | undefined;
  const reject = (message: string): never => {
    unsupported ??= new Error(message);
    throw unsupported;
  };
  const deny = () => reject('Unsupported repository authentication operation.');
  const restricted = new WeakMap<object, object>();
  const wrapped = new WeakSet<object>();
  const view = (value: unknown, path: string): unknown => {
    if (value === null || typeof value !== 'object') return value;
    const cached = restricted.get(value);
    if (cached) return cached;
    const check = (target: object, key: PropertyKey) => {
      if (!Object.prototype.hasOwnProperty.call(target, key)) {
        reject(`Unsupported repository authentication field ${path}.${String(key)}.`);
      }
    };
    const proxy = new Proxy(value, {
      get(target, key) {
        // Promise resolution probes then when a resolver returns an auth view.
        if (resolving && key === 'then' && !Object.prototype.hasOwnProperty.call(target, key)) {
          missingThen ??= `Unsupported repository authentication field ${path}.then.`;
          return undefined;
        }
        check(target, key);
        return view(Reflect.get(target, key), `${path}.${String(key)}`);
      },
      has(target, key) {
        check(target, key);
        return true;
      },
      getOwnPropertyDescriptor(target, key) {
        check(target, key);
        const descriptor = Reflect.getOwnPropertyDescriptor(target, key)!;
        return { ...descriptor, value: view(descriptor.value, `${path}.${String(key)}`) };
      },
      ownKeys: deny,
      getPrototypeOf: deny,
      setPrototypeOf: deny,
      defineProperty: deny,
      deleteProperty: deny,
      preventExtensions: deny,
      set: deny,
    });
    restricted.set(value, proxy);
    wrapped.add(proxy);
    return proxy;
  };
  const context = view({
    get(key: string) {
      if (key !== 'auth') reject("Repository principal resolvers can only call context.get('auth').");
      return view(auth, 'auth');
    },
  }, 'context');
  const settle = (principal: P | null | undefined) => {
    resolving = false;
    if (unsupported) throw unsupported;
    if (principal == null) throw missingPrincipal;
    const result = normalizeAndProject(policy(principal));
    if (unsupported) throw unsupported;
    return result;
  };
  const principal = resolve(context as never);
  if (principal !== null && (typeof principal === 'object' || typeof principal === 'function') &&
      !wrapped.has(principal) && 'then' in principal && typeof principal.then === 'function') {
    return Promise.resolve(principal).then(settle);
  }
  if (missingThen !== undefined) reject(missingThen);
  return settle(principal as P | null | undefined);
}

function normalizeAndProject(input: RepositoryPolicy): PolicyResult {
  const normalizedPolicy = normalizeRepositoryPolicy(input);
  return { policy: projectPolicy(normalizedPolicy), normalizedPolicy };
}

function projectPolicy(policy: NormalizedRepositoryPolicy) {
  return {
    read: typeof policy.read === 'boolean' ? rule(policy.read) : projectRead(policy.read),
    create: projectWrite(policy.create),
    update: projectWrite(policy.update),
    delete: projectWrite(policy.delete),
  };
}

function rule(allowed: boolean) {
  return allowed ? { all: true } : { deny: true };
}

function projectRead(node: NormalizedReadNode) {
  return {
    scope: node.scope === true ? undefined : node.scope,
    fields: node.fields,
    relations: Object.fromEntries(Object.entries(node.relations).map(([name, child]) => {
      if ('kind' in child) throw new Error(`Repository read policy reference ${child.target} is unsupported.`);
      return [name, projectRead(child)];
    })),
  };
}

function projectWrite(node: boolean | NormalizedCreateNode | NormalizedWriteNode | NormalizedDeleteNode) {
  if (typeof node === 'boolean') return rule(node);
  const scope = node.scope === true ? undefined : node.scope;
  const shape = 'fields' in node ? projectShape(node) : undefined;
  const defaults = 'defaults' in node ? Object.fromEntries(
    Object.entries(node.defaults).map(([name, value]) => {
      if ((typeof value === 'number' && !Number.isFinite(value)) ||
          (value instanceof Date && !Number.isFinite(value.getTime()))) {
        throw new Error(`Repository policy default for ${name} must be JSON representable.`);
      }
      return [name, value instanceof Date ? value.toISOString() : value];
    }),
  ) : undefined;
  return { scope, shape, defaults };
}

function projectShape(node: NormalizedRelationShapeNode) {
  return {
    fields: node.fields,
    relations: Object.fromEntries(Object.entries(node.relations).map(([name, relation]) => [name, projectRelation(relation)])),
  };
}

function throughFields(through: NormalizedRelationShapeNode['through']) {
  return through ? through.fields : undefined;
}

function projectRelation(node: NormalizedRelationWriteNode) {
  if (node.scope !== undefined && node.scope !== true) {
    throw new Error('Scoped repository relation write policies are unsupported.');
  }
  return { operations: {
    create: node.create && { create: projectShape(node.create), through: throughFields(node.create.through) },
    update: node.update && { update: projectShape(node.update) },
    upsert: node.upsert && { create: projectShape(node.upsert.create), update: projectShape(node.upsert.update) },
    connect: node.connect && { through: throughFields(node.connect.through) },
    disconnect: node.disconnect,
    set: node.set && { through: throughFields(node.set.through) },
    delete: node.delete,
  } };
}
