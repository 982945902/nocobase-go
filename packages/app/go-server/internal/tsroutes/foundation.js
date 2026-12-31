import path from 'node:path';
import { installFoundation } from 'nocobase-tsroutes:bridge';

// The deployed application has no source tree. Only the packaged manifest fields are visible.
const files = new Map();
const rootDir = '/app';
function manifest(plugin) {
  const { version, requires, optionalRequires, ...metadata } = plugin.metadata;
  const peers = new Set(optionalRequires);
  return {
    name: plugin.packageName, version,
    exports: Object.fromEntries((plugin.entries ?? []).map(name => ['./' + name, true])),
    dependencies: Object.fromEntries((requires ?? []).filter(name => !peers.has(name)).map(name => [name, '*'])),
    peerDependencies: Object.fromEntries([...peers].map(name => [name, '*'])),
    peerDependenciesMeta: Object.fromEntries([...peers].map(name => [name, { optional: true }])),
    nocobase: { ...metadata, deprecatedEntries: plugin.deprecated },
  };
}

installFoundation(({ packageManager, plugins = [] }) => {
  const dependencies = Object.create(null);
  const developmentPlugins = Object.create(null);
  const pluginSources = Object.create(null);
  const registeredServerPlugins = [];
  const cli = [];
  for (const plugin of plugins) {
    const name = plugin.packageName;
    if (plugin.server) registeredServerPlugins.push({ packageName: name, version: plugin.metadata?.version });
    if (plugin.cli) cli.push(name);
    pluginSources[name] = plugin.source;
    const installed = plugin.installed ? manifest(plugin) : null;
    if (plugin.dependencyField === 'devDependencies') developmentPlugins[name] = installed;
    else {
      if (plugin.dependencyField === 'dependencies') dependencies[name] = '*';
      if (installed) files.set(path.join(rootDir, 'node_modules', name, 'package.json'), JSON.stringify(installed));
    }
  }
  files.set(rootDir + '/package.json', JSON.stringify({
    packageManager, dependencies, nocobase: { builtAt: '', developmentPlugins, pluginSources },
  }));
  files.set(rootDir + '/cli/plugins.json', JSON.stringify({ plugins: cli }));
  return { registeredServerPlugins, paths: { rootDir, server: (...parts) => path.join(rootDir, 'server', ...parts) } };
});

export const existsSync = file => files.has(file);
export async function access(file) {
  if (!existsSync(file)) throw Object.assign(new Error('No such manifest'), { code: 'ENOENT' });
}
export async function readFile(file, encoding) {
  if (encoding !== 'utf8') throw new Error('Only UTF-8 manifests are available');
  await access(file);
  return files.get(file);
}
export function sourceOnly() {
  throw new Error('Application source is unavailable in a deployment');
}
