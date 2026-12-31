import { createHash } from 'node:crypto';
import { existsSync, readFileSync, readdirSync } from 'node:fs';
import { createRequire } from 'node:module';
import path from 'node:path';

const root = process.argv[2];
const require = createRequire(path.join(root, 'package.json'));
let ts;
try {
  ts = require('typescript6');
} catch (error) {
  throw new Error('Install the checkout’s workspace dependencies to use its typescript6 compiler API.', { cause: error });
}

const templateDir = 'packages/templates/app-template-default';
const sourceFile = /(?<!\.d)\.[cm]?tsx?$/u;
const ignoredDirs = new Set(['dist', 'fixtures', 'node_modules', 'test', 'test-data', 'tests', '__tests__', 'vendor']);
const inputs = new Map();
const absolute = (file) => path.join(root, file);
const relative = (file) => path.relative(root, file).split(path.sep).join('/');
const readInput = (file) => {
  if (!inputs.has(file)) inputs.set(file, readFileSync(absolute(file), 'utf8'));
  return inputs.get(file);
};
const folders = (dir) => readdirSync(absolute(dir), { withFileTypes: true })
  .filter((entry) => entry.isDirectory()).map((entry) => entry.name).sort();

function filesUnder(dir) {
  if (!existsSync(absolute(dir))) return [];
  const files = [];
  for (const entry of readdirSync(absolute(dir), { withFileTypes: true })) {
    const file = `${dir}/${entry.name}`;
    if (entry.isDirectory() && !ignoredDirs.has(entry.name)) files.push(...filesUnder(file));
    if (entry.isFile() && sourceFile.test(entry.name) && !/\.(test|spec)\./u.test(entry.name)) files.push(file);
  }
  return files.sort();
}

function target(value) {
  if (typeof value === 'string') return value;
  return value?.import ?? value?.default ?? value?.types;
}

function loadPackage(dir, kind) {
  const file = `${dir}/package.json`;
  const json = JSON.parse(readInput(file));
  const exports = Object.entries(json.exports ?? {}).sort(([a], [b]) => a < b ? -1 : a > b ? 1 : 0)
    .map(([specifier, value]) => [specifier, target(value)])
    .filter(([, value]) => typeof value === 'string' && value.startsWith('./') && !value.includes('*') && existsSync(absolute(path.posix.join(dir, value))));
  const entrypoints = Object.create(null);
  if (kind === 'template') {
    Object.assign(entrypoints, { server: `${dir}/server/app.ts`, client: `${dir}/client/index.tsx`, cli: `${dir}/cli/plugins.ts` });
  } else {
    const keys = kind === 'plugin' ? ['server', 'client', 'cli'] : ['server', 'client', 'cli', 'main'];
    for (const key of keys) {
      const entry = exports.find(([specifier]) => specifier === (key === 'main' ? '.' : `./${key}`));
      if (entry) entrypoints[key] = path.posix.join(dir, entry[1]);
    }
  }
  return { dir, kind, name: json.name, version: json.version, entrypoints, exports };
}

const core = folders('packages/app')
  .filter((name) => existsSync(absolute(`packages/app/${name}/package.json`)))
  .map((name) => loadPackage(`packages/app/${name}`, 'core'));
const plugins = folders('packages/plugins').filter((name) => name.startsWith('app-plugin-'))
  .map((name) => loadPackage(`packages/plugins/${name}`, 'plugin'));
const template = loadPackage(templateDir, 'template');
const packages = [...core, template, ...plugins];

function inputsFor(pkg) {
  const { dir, kind } = pkg;
  const server = kind === 'core'
    ? (pkg.name === '@nocobase/app-client' || pkg.name === '@nocobase/app-cli-client' ? [] : filesUnder(`${dir}/src`))
    : filesUnder(`${dir}/server`);
  const client = pkg.name === '@nocobase/app-client' ? filesUnder(`${dir}/src`)
    : kind === 'core' ? [] : filesUnder(`${dir}/client`);
  const database = filesUnder(`${dir}/database`).filter((file) => /\/(migrations|seeds)\//u.test(file));
  const entrypoints = Object.values(pkg.entrypoints).filter((file) => sourceFile.test(file));
  return { server, client, database, all: [...new Set([...server, ...client, ...database, ...entrypoints])] };
}

const sourceSets = new Map(packages.map((pkg) => [pkg, inputsFor(pkg)]));
const registries = ['server', 'client', 'cli'].map((side) => [`${templateDir}/${side}/plugins.ts`, side]);
const workspaceExports = new Map(packages.flatMap((pkg) => pkg.exports.map(([specifier, file]) => [
  specifier === '.' ? pkg.name : `${pkg.name}/${specifier.slice(2)}`, absolute(path.posix.join(pkg.dir, file)),
])));

// Resolve checkout sources and the Hono types used to identify router receivers. The
// scanner does not type-check the application or need its other dependencies.
const compilerOptions = {
  target: ts.ScriptTarget.ESNext,
  module: ts.ModuleKind.ESNext,
  moduleResolution: ts.ModuleResolutionKind.Bundler,
  jsx: ts.JsxEmit.Preserve,
  noLib: true,
};
const host = ts.createCompilerHost(compilerOptions);
const defaultReadFile = host.readFile.bind(host);
host.readFile = (file) => {
  const local = relative(file);
  if (local.startsWith('packages/') && existsSync(file)) return readInput(local);
  return defaultReadFile(file);
};
const moduleCache = ts.createModuleResolutionCache(root, host.getCanonicalFileName, compilerOptions);
host.resolveModuleNames = (names, from) => names.map((name) => {
  const file = workspaceExports.get(name);
  if (file && sourceFile.test(file)) return { resolvedFileName: file };
  if (name.startsWith('.') || name === 'hono') {
    return ts.resolveModuleName(name, from, compilerOptions, host, moduleCache).resolvedModule;
  }
  return undefined;
});
const program = ts.createProgram({
  rootNames: [...sourceSets.values()].flatMap(({ all }) => all).concat(registries.map(([file]) => file)).map(absolute),
  options: compilerOptions,
  host,
});
const checker = program.getTypeChecker();
const syntaxErrors = program.getSyntacticDiagnostics();
if (syntaxErrors.length) {
  throw new Error(ts.formatDiagnostics(syntaxErrors, host));
}

const source = (file) => program.getSourceFile(absolute(file));
function location(node) {
  const file = node.getSourceFile();
  const { line, character } = file.getLineAndCharacterOfPosition(node.getStart(file));
  return { path: relative(file.fileName), line: line + 1, column: character + 1 };
}
const text = (node) => node?.getText();
function visit(node, fn) {
  fn(node);
  ts.forEachChild(node, (child) => visit(child, fn));
}
function unwrap(node) {
  while (node && (ts.isAsExpression(node) || ts.isSatisfiesExpression(node) || ts.isNonNullExpression(node) || ts.isParenthesizedExpression(node))) {
    node = node.expression;
  }
  return node;
}
function nameOf(node) {
  return node && (ts.isIdentifier(node) || ts.isStringLiteralLike(node) || ts.isNumericLiteral(node)) ? node.text : undefined;
}
function expressionName(node) {
  return node && (ts.isPropertyAccessExpression(node) ? node.name.text : nameOf(node));
}
function symbolOf(node) {
  if (!node) return undefined;
  if (ts.isShorthandPropertyAssignment(node.parent) && node.parent.name === node) {
    return checker.getShorthandAssignmentValueSymbol(node.parent);
  }
  return checker.getSymbolAtLocation(node);
}
function callName(node) {
  const callee = node?.expression;
  const symbol = symbolOf(callee);
  const declaration = symbol?.declarations?.[0];
  if (declaration && ts.isImportSpecifier(declaration)) return (declaration.propertyName ?? declaration.name).text;
  return expressionName(callee);
}
function resolve(node, seen = new Set()) {
  node = unwrap(node);
  if (!node || seen.has(node)) return node;
  seen.add(node);
  if (ts.isIdentifier(node) || ts.isPropertyAccessExpression(node) || ts.isElementAccessExpression(node)) {
    let symbol = symbolOf(node);
    if (symbol && (symbol.flags & ts.SymbolFlags.Alias)) symbol = checker.getAliasedSymbol(symbol);
    const decl = symbol?.valueDeclaration;
    if (decl && ((ts.isVariableDeclaration(decl) && decl.parent.flags & ts.NodeFlags.Const) || ts.isPropertyAssignment(decl))) {
      return resolve(decl.initializer, seen);
    }
    if (ts.isPropertyAccessExpression(node) || ts.isElementAccessExpression(node)) {
      const object = resolve(node.expression, seen);
      const key = ts.isPropertyAccessExpression(node) ? node.name.text : literal(node.argumentExpression, seen);
      return resolve(property(object, key), seen) ?? node;
    }
  }
  return node;
}
function property(node, name, explicit = false) {
  if (!node || name === undefined || !ts.isObjectLiteralExpression(node)) return undefined;
  // Effective values cannot be inferred past an unknown spread, but the
  // manifest can still report metadata explicitly present in the declaration.
  for (const prop of [...node.properties].reverse()) {
    if (ts.isSpreadAssignment(prop)) {
      const spread = unwrap(prop.expression);
      if (!ts.isObjectLiteralExpression(spread)) {
        if (!explicit) return undefined;
        continue;
      }
      const nested = property(spread, name, explicit);
      if (nested) return nested;
    } else if (nameOf(prop.name) === name) {
      return ts.isPropertyAssignment(prop) ? prop.initializer : ts.isShorthandPropertyAssignment(prop) ? prop.name : prop;
    }
  }
  return undefined;
}
function literal(node, seen = new Set(), bindings) {
  node = resolve(node, seen);
  if (!node) return undefined;
  if (bindings?.has(symbolOf(node))) return bindings.get(symbolOf(node));
  if (ts.isStringLiteralLike(node)) return node.text;
  if (node.kind === ts.SyntaxKind.TrueKeyword) return true;
  if (node.kind === ts.SyntaxKind.FalseKeyword) return false;
  if (ts.isBinaryExpression(node) && node.operatorToken.kind === ts.SyntaxKind.PlusToken) {
    const left = literal(node.left, new Set(seen), bindings);
    const right = literal(node.right, new Set(seen), bindings);
    if (typeof left === 'string' && typeof right === 'string') return left + right;
  }
  if (ts.isTemplateExpression(node)) {
    let value = node.head.text;
    for (const span of node.templateSpans) {
      const part = literal(span.expression, new Set(seen), bindings);
      if (typeof part !== 'string') return undefined;
      value += part + span.literal.text;
    }
    return value;
  }
  return undefined;
}
function field(node, name) {
  return literal(property(resolve(node), name));
}
function declaredValue(original, name, bindings) {
  const value = literal(original, new Set(), bindings);
  return value !== undefined ? { [name]: value } : original ? { [`${name}Expression`]: text(original) } : {};
}
function describe(node, name, bindings) {
  return declaredValue(property(resolve(node), name, true), name, bindings);
}

function templateRegistrations(file, side) {
  const helper = `define${side[0].toUpperCase()}${side.slice(1)}Plugins`;
  const ast = source(file);
  const result = [];
  let registry;
  visit(ast, (node) => {
    if (ts.isCallExpression(node) && callName(node) === helper) registry = node;
  });
  if (!registry) throw new Error(`Missing ${helper} in ${file}`);
  const entries = resolve(registry.arguments[0]);
  if (!entries || !ts.isArrayLiteralExpression(entries)) {
    throw new Error(`Expected a statically ordered plugin list in ${file}`);
  }
  for (const [order, entry] of entries.elements.entries()) {
    const reference = ts.isCallExpression(entry) ? entry.expression : entry;
    const declaration = symbolOf(reference)?.declarations?.[0];
    let importDeclaration = declaration;
    while (importDeclaration && !ts.isImportDeclaration(importDeclaration)) importDeclaration = importDeclaration.parent;
    const specifier = nameOf(importDeclaration?.moduleSpecifier);
    const definition = resolve(reference);
    const inline = definition && ts.isCallExpression(definition) ? field(definition.arguments[0], 'packageName') : undefined;
    const pkg = specifier ? plugins.find((plugin) => specifier === plugin.name || specifier.startsWith(`${plugin.name}/`)) : undefined;
    const packageName = pkg?.name ?? inline ?? specifier;
    result.push({ order: order + 1, source: location(entry), expression: text(entry), import: specifier, packageName });
  }
  return result;
}

const defaultRegistration = Object.fromEntries(registries.map(([file, side]) => [side, templateRegistrations(file, side)]));

function databaseEntry(file) {
  const ast = source(file);
  const kind = file.includes('/migrations/') ? 'migration' : 'seed';
  const helper = kind === 'migration' ? 'defineMigration' : 'defineSeed';
  let definition;
  visit(ast, (node) => {
    if (!definition && ts.isCallExpression(node) && callName(node) === helper) definition = node;
  });
  const options = definition?.arguments[0];
  const entry = {
    source: definition ? location(definition.expression) : { path: file, line: 1, column: 1 },
    ...describe(options, 'name'),
    ...describe(options, 'transaction'),
    ...(kind === 'seed' ? describe(options, 'sample') : describe(options, 'irreversible')),
  };
  if (kind === 'migration' && property(resolve(options), 'shouldRun')) entry.hasCondition = true;
  if (!definition) entry.gap = 'definition-not-extracted';
  return [kind, entry];
}

const httpMethods = new Set(['get', 'post', 'put', 'patch', 'delete', 'options', 'head', 'all', 'connect', 'trace']);
const scopes = new Map([['defineApiRoutes', 'api'], ['defineRootRoutes', 'root']]);
const routeMethods = new Set([...httpMethods, 'on', 'route', 'mount', 'basePath']);
const routerChain = new Set([...routeMethods, 'use', 'onError', 'notFound']);
const delegation = new Set(['addUndeclaredApiRoute', 'addApiRouter', 'addApiRouteOverride', 'addApiRouteOverrides', 'createRouteHandler', 'createRouter', 'registerSpaRoutes']);
const httpSource = new RegExp(`\\bhono\\b|define(?:Api|Root|RepositoryApi|FileRepositoryApi)Routes|\\b(?:${[...delegation].join('|')})\\s*\\(`, 'u');

function isHono(node, depth = 0) {
  node = unwrap(node);
  if (!node || depth > 8) return false;
  if (ts.isNewExpression(node) && callName(node) === 'Hono') return true;
  if (ts.isCallExpression(node) && ts.isPropertyAccessExpression(node.expression) && routerChain.has(node.expression.name.text)) {
    if (isHono(node.expression.expression, depth + 1)) return true;
  }
  const type = checker.getTypeAtLocation(node);
  if (type.symbol?.name === 'Hono' || type.symbol?.name === 'HonoBase') return true;
  const value = resolve(node);
  return value !== node && isHono(value, depth + 1);
}

function expressions(node, bindings) {
  if (!node) return undefined;
  const resolved = resolve(node);
  if (ts.isArrayLiteralExpression(resolved)) {
    const values = resolved.elements.map((item) => literal(item, new Set(), bindings));
    return values.every((item) => typeof item === 'string') ? values : undefined;
  }
  const value = literal(resolved, new Set(), bindings);
  return typeof value === 'string' ? [value] : undefined;
}

function calledFunction(call) {
  let symbol = symbolOf(call.expression);
  if (symbol?.flags & ts.SymbolFlags.Alias) symbol = checker.getAliasedSymbol(symbol);
  const declaration = symbol?.valueDeclaration;
  return declaration && ts.isFunctionDeclaration(declaration) && declaration.body ? declaration : undefined;
}

function factoryTargets(callback) {
  const targets = [];
  if (!callback || !ts.isFunctionLike(callback) || !callback.body) return targets;
  function returned(expression) {
    expression = unwrap(expression);
    if (!expression || !ts.isCallExpression(expression)) return;
    const target = calledFunction(expression);
    if (target && isHono(expression)) targets.push(location(target));
  }
  if (!ts.isBlock(callback.body)) returned(callback.body);
  else for (const statement of callback.body.statements) {
    if (ts.isReturnStatement(statement)) returned(statement.expression);
  }
  return targets;
}

function routeMetadata(arguments_, bindings) {
  const operations = [];
  const actions = [];
  let hidden;
  let cli;
  function examine(node) {
    if (ts.isFunctionLike(node)) return;
    if (ts.isCallExpression(node)) {
      const name = callName(node);
      const [first, second] = node.arguments;
      if (name === 'describeRoute' || name === 'describeMailRoute') {
        const operation = name === 'describeRoute' ? describe(first, 'operationId', bindings) : declaredValue(second, 'operationId', bindings);
        if (Object.keys(operation).length) operations.push({ source: location(node.expression), ...operation });
        if (name === 'describeRoute') hidden ??= field(first, 'hide');
      }
      if (name === 'cliRoute') {
        if (literal(first) === false) cli = false;
        else actions.push({ kind: 'cli', source: location(node.expression), ...describe(first, 'command', bindings), ...describe(first, 'action', bindings) });
      }
      if (name === 'actionAccess') {
        actions.push({
          kind: 'authorization', source: location(node.expression),
          ...declaredValue(first, 'resource', bindings), ...declaredValue(second, 'action', bindings),
        });
      }
    }
    ts.forEachChild(node, examine);
  }
  for (const arg of arguments_) examine(arg);
  return { operations: operations.length ? operations : undefined, actions: actions.length ? actions : undefined, hidden, cli };
}

function extractHttp(files) {
  const routes = [];
  const gaps = [];
  const mounts = [];
  const factories = [];
  const callsByFunction = new Map();
  const fileSet = new Set(files);
  for (const file of files) {
    visit(source(file), (node) => {
      if (!ts.isCallExpression(node)) return;
      const target = calledFunction(node);
      if (!target || target.parameters.length === 0 || !fileSet.has(relative(target.getSourceFile().fileName))) return;
      const calls = callsByFunction.get(target) ?? [];
      calls.push(node);
      callsByFunction.set(target, calls);
    });
  }
  function addRoute(site, scope, method, path, metadata, instantiation) {
    routes.push({ source: site, scope, method, path, ...metadata, instantiation });
    if (path.includes('*')) gaps.push({ kind: 'wildcard-dispatch', source: site, scope, method, path });
  }
  for (const file of files) {
    const ast = source(file);
    // Most server files never contribute HTTP endpoints.
    if (!httpSource.test(ast.text)) continue;
    function inspect(node, scope) {
      if (ts.isCallExpression(node)) {
        const name = callName(node);
        if (scopes.has(name)) {
          const nestedScope = scopes.get(name);
          const before = routes.length + gaps.length + mounts.length;
          for (const arg of node.arguments) inspect(arg, nestedScope);
          if (before === routes.length + gaps.length + mounts.length) {
            const site = location(node.expression);
            const targets = factoryTargets(resolve(node.arguments[0]));
            if (targets.length) factories.push({ source: site, scope: nestedScope, targets });
            else gaps.push({ kind: 'unresolved-route-factory', source: site, scope: nestedScope, expression: text(node.arguments[0]) });
          }
          return;
        }
        if (delegation.has(name)) {
          const options = node.arguments[0];
          gaps.push({
            kind: 'runtime-assembly', source: location(node.expression), scope, operation: name,
            ...describe(options, 'prefix'), ...describe(options, 'path'), ...describe(options, 'owner'),
          });
        }
        if (name === 'defineRepositoryApiRoutes' || name === 'defineFileRepositoryApiRoutes') {
          const repositories = resolve(property(resolve(node.arguments[0]), 'repositories'));
          if (name === 'defineRepositoryApiRoutes' && repositories && ts.isArrayLiteralExpression(repositories)) {
            for (const repository of repositories.elements) {
              const exposure = field(repository, 'name');
              const actions = resolve(property(resolve(repository), 'actions'));
              if (typeof exposure !== 'string' || !actions || !ts.isObjectLiteralExpression(actions) || actions.properties.some((action) => nameOf(action.name) === undefined)) {
                gaps.push({ kind: 'dynamic-repository-exposure', source: location(repository), scope: 'api', expression: text(repository) });
                continue;
              }
              for (const action of actions.properties) {
                const key = nameOf(action.name);
                routes.push({ source: location(action.name), scope: 'api', method: 'POST', path: `/${exposure}/${key}`, repositoryAction: key });
              }
            }
          } else {
            gaps.push({ kind: 'dynamic-repository-exposure', source: location(node.expression), scope: 'api', operation: name });
          }
        }
        const callee = node.expression;
        if (ts.isPropertyAccessExpression(callee) || ts.isElementAccessExpression(callee)) {
          const member = ts.isPropertyAccessExpression(callee) ? callee.name : callee.argumentExpression;
          const method = ts.isPropertyAccessExpression(callee) ? name : literal(member);
          const mayRegister = routeMethods.has(method) || (method === undefined && ts.isElementAccessExpression(callee) && node.arguments.length >= 2);
          if (mayRegister && isHono(callee.expression)) {
            const [first, second] = node.arguments;
            const site = location(member);
            if (method === 'route' || method === 'mount' || method === 'basePath') {
              const prefix = literal(first);
              // A local router attached at '/' keeps all of its registration paths.
              const identityMount = method === 'route' && prefix === '/' && second && ts.isIdentifier(second) && isHono(second);
              if (!identityMount) {
                mounts.push({ source: site, scope, operation: method, prefix, prefixExpression: prefix === undefined ? text(first) : undefined, target: text(second) });
                gaps.push({ kind: 'mount-composition', source: site, scope });
              }
            } else {
              const methodArg = method === 'on' ? first : undefined;
              const pathArg = method === 'on' ? second : first;
              const methods = method === 'on' ? expressions(methodArg) : typeof method === 'string' ? [method] : undefined;
              const paths = expressions(pathArg);
              const middleware = node.arguments.slice(method === 'on' ? 2 : 1);
              const metadata = routeMetadata(middleware);
              if (!methods || !paths) {
                // A function can have literal calls alongside computed calls.
                // Record each literal instantiation and keep the computed site.
                for (let enclosing = node.parent; enclosing; enclosing = enclosing.parent) {
                  if (!ts.isFunctionDeclaration(enclosing)) continue;
                  for (const call of callsByFunction.get(enclosing) ?? []) {
                    const bindings = new Map(enclosing.parameters.map((parameter, index) => [symbolOf(parameter.name), literal(call.arguments[index])]));
                    bindings.delete(undefined);
                    const verbs = methods ?? expressions(methodArg ?? member, bindings);
                    const pathsAtCall = paths ?? expressions(pathArg, bindings);
                    if (!verbs || !pathsAtCall || !verbs.every((verb) => httpMethods.has(verb.toLowerCase()))) continue;
                    let scopeAtCall = scope;
                    for (let ancestor = call.parent; !scopeAtCall && ancestor; ancestor = ancestor.parent) {
                      if (ts.isCallExpression(ancestor)) scopeAtCall = scopes.get(callName(ancestor));
                    }
                    const callMetadata = routeMetadata(middleware, bindings);
                    for (const verb of verbs) for (const pathAtCall of pathsAtCall) {
                      addRoute(site, scopeAtCall, verb.toUpperCase(), pathAtCall, callMetadata, location(call.expression));
                    }
                  }
                }
                gaps.push({
                  kind: 'computed-route', source: site, scope,
                  method: methods?.map((value) => value.toUpperCase()), methodExpression: methods ? undefined : text(methodArg ?? member),
                  path: paths, pathExpression: paths ? undefined : text(pathArg), ...metadata,
                });
              } else {
                for (const verb of methods) for (const routePath of paths) {
                  addRoute(site, scope, verb.toUpperCase(), routePath, metadata);
                }
              }
            }
          }
        }
      }
      ts.forEachChild(node, (child) => inspect(child, scope));
    }
    inspect(ast, undefined);
  }
  return { routes, mounts, factories, gaps };
}

const clientHelpers = new Set(['defineAppRoutes', 'defineSystemSettingsRoutes', 'definePersonalSettingsRoutes']);
function extractClient(files) {
  const routes = [];
  const gaps = [];
  function entries(list, helper, parent) {
    const resolved = resolve(list);
    if (!resolved || !ts.isArrayLiteralExpression(resolved)) {
      if (list) gaps.push({ source: location(list), helper, expression: text(list) });
      return;
    }
    for (const item of resolved.elements) {
      const object = resolve(item);
      if (!ts.isObjectLiteralExpression(object)) {
        gaps.push({ source: location(item), helper, expression: text(item) });
        continue;
      }
      routes.push({ source: location(item), helper, parent, ...describe(object, 'name'), ...describe(object, 'path') });
      const children = property(object, 'children');
      if (children) entries(children, helper, location(item));
    }
  }
  for (const file of files) {
    const ast = source(file);
    if (!/define(?:App|SystemSettings|PersonalSettings)Routes/u.test(ast.text)) continue;
    visit(ast, (node) => {
      if (!ts.isCallExpression(node)) return;
      const helper = callName(node);
      if (clientHelpers.has(helper)) entries(node.arguments[0], helper);
    });
  }
  return { routes, gaps };
}

function inventory(pkg) {
  const sources = sourceSets.get(pkg);
  const database = { migrations: [], seeds: [] };
  for (const file of sources.database) {
    const [kind, entry] = databaseEntry(file);
    (kind === 'migration' ? database.migrations : database.seeds).push(entry);
  }
  return {
    name: pkg.name, version: pkg.version, packageFile: `${pkg.dir}/package.json`, entrypoints: pkg.entrypoints,
    ...(pkg.kind === 'plugin' ? { defaultRegistration: Object.fromEntries(Object.entries(defaultRegistration).map(([side, entries]) => [side, entries.find(({ packageName }) => packageName === pkg.name)?.order ?? null])) } : {}),
    database, http: extractHttp(sources.server), client: extractClient(sources.client),
  };
}

const manifest = {
  schemaVersion: 1,
  reference: {
    appTemplate: template.name,
    appTemplateVersion: template.version,
    typescriptVersion: ts.version,
    coverage: 'static-source-inventory',
    scope: [
      'Core lists workspace packages under packages/app. HTTP scans their server-side src trees, plugin server trees and the default template server tree.',
      'The plugin catalog records source exports and the default template’s explicit server, client and CLI registration order.',
      'Database entries come from production database migration and seed directories. An entry can be conditional at runtime.',
      'HTTP paths are relative to their declaring Hono router. The optional scope identifies a lexically enclosing API or root contribution or a call in that contribution. API contributions mount under /api. Mounts can further change a path. Factories link contributions to directly returned Hono helpers.',
      'Operation IDs and actions record declared metadata. Literal instantiations link computed registrations to calls with readable method and path arguments.',
      'HTTP gaps flag recognizable computed routes, mounts, factories, and dispatchers. The inventory does not resolve runtime configuration, forwarding, overrides or reachability and is not a parity assertion.',
      'Client routes inventory statically readable defineAppRoutes, defineSystemSettingsRoutes and definePersonalSettingsRoutes declarations. Paths are local to the contribution or parent route. Computed entries have their own client gaps.',
    ],
  },
  defaultRegistration,
  core: core.map(inventory),
  template: inventory(template),
  plugins: plugins.map(inventory),
};
const digest = createHash('sha256');
for (const key of [...inputs.keys()].sort()) {
  const value = inputs.get(key);
  digest.update(`${key.length}:${key}${Buffer.byteLength(value)}:`).update(value);
}
manifest.reference.sourceSha256 = digest.digest('hex');
process.stdout.write(`${JSON.stringify(manifest, null, 2)}\n`);
