import { execFileSync } from 'node:child_process';
import { existsSync, readFileSync, writeFileSync, readdirSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { PINNED_APP_CONTEXT } from './node_modules/@nocobase/app-cli/dist/context.js';
import { withOpenApiApplication } from './node_modules/@nocobase/app-cli/dist/lib/openapi-runtime.js';
import { describeSpecOf, inspectApiRoutes, toOpenApiPath } from './node_modules/@nocobase/app-server/dist/router/openapi/document.js';
import { readPluginAppConfig } from './node_modules/@nocobase/app-server/dist/plugins/index.js';
import { i18nToken } from './node_modules/@nocobase/app-server/dist/i18n/index.js';

const rootDir = resolve('.');
const output = process.argv[1];
const catalog = JSON.parse(execFileSync(process.execPath, ['cli/index.js', 'commands', '--json'], {
  cwd: rootDir, encoding: 'utf8', maxBuffer: 8 << 20, stdio: ['ignore', 'pipe', 'pipe'],
}));
if (!catalog.ok || !Array.isArray(catalog.result?.commands) || !Array.isArray(catalog.result?.topics)) {
  throw new Error('Invalid deployment command catalog');
}

function pluginConfigNamespace(plugin) {
  try {
    const manifest = JSON.parse(readFileSync(join(rootDir, 'node_modules', plugin, 'package.json'), 'utf8'));
    return readPluginAppConfig(manifest)?.namespace;
  } catch {
    return undefined;
  }
}

function configSectionsOf(runtime) {
  const requirements = [];
  const variants = [];
  const rules = runtime.config.sectionRules();
  const add = (plugin, groups) => {
    if (!groups.some((sections) => sections.length)) return;
    const namespace = pluginConfigNamespace(plugin);
    for (const sections of groups) {
      if (sections.length) requirements.push({ plugin, sections, namespace });
    }
  };
  for (const { definition } of runtime.plugins?.plugins ?? []) {
    const owner = definition.packageName;
    for (const { section, group, variant } of definition.configVariants ?? []) {
      const host = rules.get(section);
      const scoped = host?.scopedVariants?.[group]?.[variant];
      if (!scoped) continue;
      const bundle = ['routes.js', 'repository.js'].find(file => existsSync(join(output, 'runtime/plugins', owner, file)));
      if (!bundle) continue;
      const dynamic = host.dynamicEntries?.[group];
      variants.push({ owner, bundle, section, group, variant, by: host.variants[group].by,
        fields: Object.keys(scoped.fields), aliases: scoped.aliases, secret: scoped.secret, writable: scoped.writable,
        secretRules: Object.fromEntries(scoped.secret.map(path => {
          const { type, required, enum: options } = scoped.fields[path];
          return [path, { type, required, enum: options }];
        })),
        reserved: dynamic?.reserved, isolated: dynamic?.isolated, validators: scoped.validators.length });
    }
    add(definition.packageName, [[
      ...(definition.requiredConfigSections ?? []),
      ...definition.serviceProviders.flatMap((provider) => provider.requiredConfigSections ?? []),
    ]]);
  }
  if (runtime.serviceProviders?.length) {
    add(runtime.plugins.appPackageName, runtime.serviceProviders.map((provider) => provider.requiredConfigSections ?? []));
  }
  if (variants.length) writeFileSync(join(output, 'runtime/config-variants.json'), JSON.stringify(variants));
  return { registered: [...rules.keys()], requirements };
}

const context = createDefaultCommandContext({ rootDir });
let configSections;
class Inspection {
  static [PINNED_APP_CONTEXT] = {
    ...context,
    async loadRuntime(options) {
      const runtime = await context.loadRuntime(options);
      configSections = configSectionsOf(runtime);
      return runtime;
    },
  };
  warn(message) { console.error(message); }
}
const inspect = process.argv[2] === '--postgres'
  ? (use) => withPostgresInspection(JSON.parse(readFileSync(0, 'utf8')), (app, runtime, database) => {
      const plans = Object.create(null);
      if (Object.keys(database.connections).length > 1) {
        const contributions = app.databaseTaskContributions;
        for (const task of planAppDatabaseTasks(database, ['migrations', 'seeds'], { all: true, contributions, paths: app.paths })) {
          const { connection, kind } = task;
          if (task.skipReason || connection === database.default) continue;
          const local = database.connections[connection][kind] ?? {};
          const plan = plans[connection] ??= { packageName: contributions.appPackageName, settings: {} };
          plan[kind] = task.config.sources.map(({ directory, packageName, extensions, parameters, configuration }) => {
            if (parameters || configuration?.length) throw new Error(`Unbound parameters in ${connection} ${kind}`);
            return { directory, packageName, extensions: extensions ?? task.config.extensions };
          });
          const { directory, extensions, packageName, sources } = local;
          plan.settings[kind] = { directory, extensions, packageName, sources: sources?.map(({directory, extensions, packageName}) => ({directory, extensions, packageName})) };
        }
      }
      if (Object.keys(plans).length) writeFileSync(join(output, 'runtime/database-sources.json'), JSON.stringify(plans), { mode: 0o600 });
      configSections = configSectionsOf(runtime);
      return use(app);
    })
  : (use) => withOpenApiApplication(new Inspection(), false, use);
const { owned, routeInventory } = await inspect(async (app) => {
  if (app.container.has(i18nToken)) {
    const { registry } = app.container.resolve(i18nToken);
    const application = registry.getApplicationNamespace();
    const namespaces = [];
    for (const name of registry.getNamespaces()) {
      const locales = registry.getNamespaceLocales(name);
      const resources = Object.create(null);
      for (const locale of locales) resources[locale] = await registry.loadNamespace(name, locale);
      namespaces.push({ name, locales, resources });
    }
    writeFileSync(join(output, 'runtime/server-locales.json'), JSON.stringify({ application, namespaces }));
  }
  const ownership = new Map();
  for (const { method, path } of app.overriddenApiRoutes) {
    ownership.set(`${method.toUpperCase()} ${toOpenApiPath(path === '/' ? '/api' : `/api${path}`)}`, false);
  }
  const agentReads = [];
  for (const router of app.ownApiRouters) {
    // Security and opt-outs must come from the GET itself. Each property uses
    // the last declaration on that endpoint, independently of the other.
    const readSpecs = new Map();
    for (const route of router.routes) {
      if (route.method !== 'GET') continue;
      const spec = describeSpecOf(route.handler);
      if (!spec) continue;
      const path = route.path === '/' ? '/api' : `/api${route.path}`;
      const read = readSpecs.get(path) ?? {};
      if ('security' in spec) {
        read.runToken = spec.security?.some((requirement) => 'runToken' in requirement) ?? false;
      }
      if ('x-agent-read-opt-out' in spec) {
        const optOut = spec['x-agent-read-opt-out'];
        read.optOut = typeof optOut === 'string' ? optOut : undefined;
      }
      readSpecs.set(path, read);
    }
    for (const { method, path, declared } of inspectApiRoutes(router)) {
      ownership.set(`${method.toUpperCase()} ${toOpenApiPath(path)}`, true);
      if (method === 'GET') agentReads.push({ path, declared, ...readSpecs.get(path) });
    }
  }
  const routes = inspectApiRoutes(app).map(({ method, path, declared, hidden, operationId, reason }) => ({
    method, path, openApiPath: toOpenApiPath(path), declared, hidden, operationId, reason,
  }));
  return { owned: Object.fromEntries(ownership), routeInventory: { routes, agentReads } };
});
let serverLocales = [];
try {
  serverLocales = readdirSync(join(rootDir, 'server/locales'))
    .filter((file) => file.endsWith('.ts') && file !== 'index.ts')
    .map((file) => file.slice(0, -3)).sort();
} catch (error) {
  if (error.code !== 'ENOENT') throw error;
}
writeFileSync(join(output, 'runtime/management.json'), JSON.stringify({ catalog: catalog.result, owned, routeInventory, serverLocales, configSections }));
