import { defineServerPlugin as upstreamDefineServerPlugin } from 'nocobase-server-plugin-validation';
import type { AppServerPlugin, AppServerPluginDefinition } from '../../../app-server/src/plugins/types.js';
import { apiContributions, fileRootContributions, repositoryExposures, repositoryRouters, writeRepositoryPolicy, type PolicyRequest } from 'nocobase-repository-adapter';

const pluginDefinitions = new WeakSet();
export const authenticationToken = Symbol('authentication');
const requiredAuthentication = Symbol('authentication.required()');
const authentication = Object.freeze({
  required(...options: unknown[]) {
    if (options.length !== 0) throw new Error('Repository authentication.required does not accept options.');
    return requiredAuthentication;
  },
});
const app = Object.freeze({
  container: Object.freeze({
    resolve(token: unknown) {
      if (token !== authenticationToken) throw new Error('Unsupported service in repository route factory.');
      return authentication;
    },
  }),
});

export function defineServerPlugin(definition: AppServerPluginDefinition) {
  for (const key of Object.keys(definition)) {
    if (![
      'baseDir', 'packageName', 'routes', 'database', 'requiredConfigSections', 'locales', 'configVariants',
    ].includes(key)) {
      throw new Error(`Unsupported repository server plugin declaration: ${key}.`);
    }
  }
  if (!Array.isArray(definition.routes)) throw new Error('Repository plugin routes must be an array.');
  const database = definition.database;
  if (database !== undefined) {
    if (!database || typeof database !== 'object' || Array.isArray(database) || Object.keys(database).length === 0) {
      throw new Error('Repository plugin database must declare migrations or seeds.');
    }
    for (const [key, value] of Object.entries(database)) {
      if ((key !== 'migrations' && key !== 'seeds') || value !== `./database/${key}`) {
        throw new Error(`Unsupported repository plugin database declaration: ${key}.`);
      }
    }
  }
  const plugin = upstreamDefineServerPlugin(definition);
  pluginDefinitions.add(plugin);
  return plugin;
}

interface RepositoryPath {
  name: string;
  actions: Record<string, unknown>;
  file?: { uploadOne?: object; uploadMany?: object };
}

interface RouterState {
  guards: Set<string>;
  exposures: Set<RepositoryPath>;
}

const routers = new WeakMap<Hono, RouterState>();

// The only Hono operations needed to inspect a guarded repository mount.
export class Hono {
  constructor(...options: unknown[]) {
    if (options.length !== 0) throw new Error('Repository router options are unsupported.');
    routers.set(this, { guards: new Set(), exposures: new Set() });
  }

  use(path: string, ...middleware: unknown[]) {
    const state = routers.get(this)!;
    if (middleware.length !== 1 || middleware[0] !== requiredAuthentication || typeof path !== 'string' || state.guards.has(path)) {
      throw new Error('Repository routes support only a single authentication.required guard per endpoint.');
    }
    state.guards.add(path);
    return this;
  }

  route(prefix: string, router: unknown) {
    const repositories: RepositoryPath[] | undefined = repositoryRouters.get(router);
    if (prefix !== '/' || repositories === undefined) {
      throw new Error('Repository plugin routes must mount a defineRepositoryApiRoutes router at /.');
    }
    const state = routers.get(this)!;
    for (const exposure of repositories) {
      if (state.exposures.has(exposure)) throw new Error(`Repository exposure ${exposure.name} is mounted more than once.`);
      const actions = Object.keys(exposure.actions);
      if (exposure.file?.uploadOne) actions.push('uploadOne');
      if (exposure.file?.uploadMany) actions.push('uploadMany');
      for (const action of actions) {
        const path = `/${exposure.name}/${action}`;
        if (!state.guards.delete(path)) throw new Error(`Missing authentication.required guard for ${path}.`);
      }
      state.exposures.add(exposure);
    }
    return this;
  }
}

export function inspectPlugin(plugin: AppServerPlugin, baseDir: string, request?: PolicyRequest | null) {
  if (!pluginDefinitions.has(plugin) || plugin.baseDir !== baseDir) {
    throw new Error('Expected a default defineServerPlugin export with baseDir at the package root.');
  }
  // The script hook returns immediately. The runtime drains the async route
  // factory jobs before serializing this result object.
  const result: {
    owner?: string;
    hasDatabase?: boolean;
    exposures?: unknown[];
    error?: string;
  } = {};
  const mounted = new Set<RepositoryPath>();
  const roots = new Set<object>();
  const factories = plugin.routes.flatMap((contribution) => {
    if (fileRootContributions.has(contribution)) {
      if (roots.has(contribution)) throw new Error('File repository root contribution is declared more than once.');
      roots.add(contribution);
      return [];
    }
    if (!apiContributions.has(contribution)) throw new Error('Unsupported repository route contribution.');
    return [contribution];
  });
  Promise.all(factories.map((contribution) => contribution.createRouter(app as never))).then((resolved) => {
    for (const router of resolved) {
      const state = routers.get(router as unknown as Hono);
      if (!state || state.guards.size !== 0 || state.exposures.size === 0) {
        throw new Error('Each repository contribution must return a guarded router with an owned mount.');
      }
      for (const exposure of state.exposures) {
        if (mounted.has(exposure)) throw new Error(`Repository exposure ${exposure.name} is mounted more than once.`);
        mounted.add(exposure);
      }
    }
    const { exposures } = repositoryExposures();
    if (mounted.size !== exposures.length) throw new Error('Every declared repository exposure must be mounted by the plugin.');
    if (roots.size !== fileRootContributions.size) {
      throw new Error('Every file repository API contribution requires its corresponding root contribution.');
    }
    if (request == null) {
      Object.assign(result, { owner: plugin.packageName, hasDatabase: plugin.database !== undefined, exposures });
    } else {
      writeRepositoryPolicy(request, result);
    }
  }).catch((error: unknown) => {
    result.error = error instanceof Error ? error.message : String(error);
  });
  return result;
}
