#!/usr/bin/env node
// Run with Node 24+ from any directory. The input workspace must have pnpm dependencies installed.
import { spawnSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import {
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  readdirSync,
  realpathSync,
  symlinkSync,
  writeFileSync,
} from 'node:fs';
import { createRequire } from 'node:module';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { parseArgs } from 'node:util';
import { pathToFileURL } from 'node:url';

const template = 'packages/templates/app-template-default';
const cli = 'packages/app/app-cli/bin/run.js';
const scope = '@nocobase';
const optional = [
  'approvals',
  'auth-ldap',
  'demo-mode',
  'knowledge',
  'mail',
  'organization',
  'table-views',
  'verification',
];
const examples = [
  'authorization', 'cli', 'database', 'file', 'jobs', 'lifecycle', 'mail', 'message-broker',
  'notification', 'office-flows', 'queue', 'realtime', 'repository', 'routes', 'service-provider',
  'skills', 'template-print',
].map((name) => `${name}-example`);
const organizationConflict =
  'The stock DepartmentProvider rejects Organization and Organization Pro while Departments is enabled.';

// App and DB settings must come from the isolated config even if the shell is running another app.
const environment = Object.fromEntries(
  Object.entries(process.env).filter(([name]) =>
    /^(PATH|HOME|USER|LOGNAME|SHELL|TMPDIR|TMP|TEMP|LANG|LC_\w+|XDG_CACHE_HOME|XDG_CONFIG_HOME|XDG_DATA_HOME|PNPM_HOME|HTTPS?_PROXY|NO_PROXY|SSL_CERT_FILE|NODE_EXTRA_CA_CERTS)$/i.test(name),
  ),
);

function run(cwd, command, args, { env = environment, output } = {}) {
  console.error(`> ${command} ${args.join(' ')}`);
  const result = spawnSync(command, args, {
    cwd,
    env,
    encoding: 'utf8',
    stdio: output ? ['ignore', 'pipe', 'inherit'] : 'inherit',
  });
  if (result.error) throw result.error;
  if (output) writeFileSync(output, result.stdout);
  if (result.status !== 0) {
    if (output && result.stdout) console.error(result.stdout);
    throw new Error(`${command} exited with ${result.signal ?? result.status}`);
  }
}

function copyWorkspace(source, root) {
  const exclude = [
    '/.git',
    '/.env*',
    'node_modules',
    '/packages/app/go-server',
    '/packages/.reference-builds',
    ...['dist', 'storage', '.env*', 'config.yml', 'config.yaml', 'config.toml', 'config.json']
      .map((name) => `/${template}/${name}`),
  ];
  run(root, 'rsync', [
    '-a', ...exclude.map((item) => `--exclude=${item}`), `${source}/`, `${root}/`,
  ]);

  // Reproduce pnpm's relative workspace links and bin shims in the copy. APFS clones
  // are private on write. The rsync fallback copies files on other filesystems.
  const subdirectories = (dir) => readdirSync(dir, { withFileTypes: true })
    .filter((entry) => entry.isDirectory()).map((entry) => path.join(dir, entry.name));
  const members = subdirectories(path.join(source, 'packages')).flatMap(subdirectories);
  for (const member of members.slice()) {
    const nested = path.join(member, 'packages');
    if (existsSync(nested)) members.push(...subdirectories(nested));
  }
  for (const member of [source, ...members, path.join(source, 'ui-library')]) {
    const modules = path.join(member, 'node_modules');
    if (!existsSync(modules)) continue;
    const dest = path.join(root, path.relative(source, modules));
    mkdirSync(dest, { recursive: true });
    const clone = process.platform === 'darwin'
      && spawnSync('cp', ['-cR', `${modules}/.`, dest], { stdio: 'inherit' }).status === 0;
    if (!clone) run(root, 'rsync', ['-a', `${modules}/`, `${dest}/`]);
  }
}

function linkOptional(root, app, plugins, env) {
  const pluginDirectory = (name) => path.join(root, 'packages', examples.includes(name) ? 'examples' : 'plugins', `app-plugin-${name}`);
  const missing = plugins.filter((name) => !existsSync(path.join(pluginDirectory(name), 'node_modules')));
  if (missing.length) {
    run(root, 'pnpm', [
      ...missing.flatMap((name) => ['--filter', `${scope}/app-plugin-${name}...`]),
      'install', '--frozen-lockfile', '--ignore-scripts',
    ], { env });
  }
  const scopeDir = path.join(app, 'node_modules', scope);
  mkdirSync(scopeDir, { recursive: true });
  for (const name of plugins) {
    const packageDir = pluginDirectory(name);
    const link = path.join(scopeDir, `app-plugin-${name}`);
    if (!existsSync(path.join(link, 'package.json'))) {
      symlinkSync(path.relative(scopeDir, packageDir), link, 'dir');
    }
    if (realpathSync(link) !== realpathSync(packageDir)) {
      throw new Error(`${link} does not link to its isolated workspace package`);
    }
  }
}

function readJSON(file) {
  return JSON.parse(readFileSync(file, 'utf8'));
}

function writeJSON(file, value, options) {
  writeFileSync(file, JSON.stringify(value, null, 2) + '\n', options);
}

async function createPostgres(root, inspect) {
  const host = process.env.NB_DATABASE_TEST_PG_HOST;
  const username = process.env.NB_DATABASE_TEST_PG_USERNAME;
  if (!host || !path.isAbsolute(host) || !username || !existsSync(path.join(host, '.s.PGSQL.5432'))) {
    throw new Error('Set NB_DATABASE_TEST_PG_HOST to a private Unix socket directory and NB_DATABASE_TEST_PG_USERNAME to its test user.');
  }
  const { Client } = createRequire(path.join(root, 'packages/libs/db-postgres/package.json'))('pg');
  const database = (inspect ? 'nb_inspect_' : 'nb_reference_') + randomBytes(10).toString('hex');
  const options = { host, username, port: 5432, ssl: false };
  const admin = new Client({ ...options, user: username, database: 'postgres', connectionTimeoutMillis: 5000 });
  await admin.connect();
  try {
    await admin.query(`CREATE DATABASE "${database}" TEMPLATE template0`);
    if (inspect) {
      try {
        return await inspect({ ...options, database });
      } finally {
        await admin.query(`DROP DATABASE "${database}" WITH (FORCE)`);
      }
    }
  } finally {
    await admin.end();
  }
  console.error(`Reference database: ${database}`);
  return { ...options, dialect: 'postgres', database, schemaManagement: 'managed' };
}

export function exportPostgresOpenApi(root, output) {
  const script = readFileSync(new URL('../package-default/inspection.mjs', import.meta.url), 'utf8') + `
import { readFileSync, writeFileSync } from 'node:fs';
import { apiDocsToken } from './node_modules/@nocobase/app-server/dist/router/index.js';
const document = await withPostgresInspection(JSON.parse(readFileSync(0, 'utf8')), app => app.container.resolve(apiDocsToken).getDocument());
writeFileSync(process.argv[1], JSON.stringify(document, null, 2) + '\\n');`;
  return createPostgres(root, (connection) => {
    const result = spawnSync(process.execPath, ['--input-type=module', '-e', script, output], {
      cwd: path.join(root, template, 'dist'), env: { ...environment, CI: 'true', NOCOBASE_DEV_ISOLATED: 'true' },
      input: JSON.stringify(connection), stdio: ['pipe', 'ignore', 'inherit'],
    });
    if (result.error) throw result.error;
    if (result.status !== 0) throw new Error(`PostgreSQL OpenAPI export exited with ${result.signal ?? result.status}`);
  });
}

export function buildReference(root, profile, connection) {
  const app = path.join(root, template);
  const config = path.join(root, 'config.json');
  const sqlite = path.join(root, 'reference.sqlite');
  const storage = path.join(root, 'storage');
  const registrations = path.join(root, 'registrations.json');
  const plugins = {
    stock: [],
    default: optional.filter((name) => name !== 'organization'),
    organization: optional,
    examples: ['routes-example', 'repository-example', 'queue-example'],
    sdk: ['mail', ...examples],
  }[profile];
  const env = { ...environment, APP_CONFIG_FILE: config, APP_STORAGE_DIR: storage, CI: 'true' };
  const sourceCli = (...args) => run(app, process.execPath, [path.join(root, cli), ...args], { env });

  writeJSON(config, {
    secrets: { keys: [{ version: 1, key: randomBytes(32).toString('hex') }] },
    database: {
      default: 'main',
      connections: { main: connection ?? { dialect: 'sqlite', filename: sqlite, schemaManagement: 'managed' } },
    },
  }, { flag: 'wx', mode: 0o600 });

  if (!plugins.length) {
    writeJSON(registrations, []);
    return finishReference(root, profile);
  }
  linkOptional(root, app, plugins, env);
  if (profile === 'organization') sourceCli('plugin', 'remove', 'department', '--no-install');
  run(app, process.execPath, [
    path.join(root, cli), 'plugin', 'register', ...plugins,
    '--workspace-root', root, '--no-install', '--no-skills',
    ...(profile === 'organization' ? ['--allow-deprecated'] : []), '--json',
  ], { env, output: registrations });

  return finishReference(root, profile);
}

export async function finishReference(root, profile) {
  const app = path.join(root, template);
  const dist = path.join(app, 'dist');
  const config = path.join(root, 'config.json');
  const connection = readJSON(config).database.connections.main;
  const sqlite = path.join(root, 'reference.sqlite');
  const storage = path.join(root, 'storage');
  const openapi = path.join(root, 'openapi.json');
  const registrations = path.join(root, 'registrations.json');
  const plan = path.join(root, 'db-plan.json');
  const applied = path.join(root, 'db-apply.json');
  const env = { ...environment, APP_CONFIG_FILE: config, APP_STORAGE_DIR: storage, CI: 'true' };
  const builtCli = (args, output) => run(dist, process.execPath, ['cli/index.js', ...args], { env, output });

  // The registrar treats every ./client export as a plugin factory. Verification publishes
  // API helpers and hooks there, and its integration guide registers only the server entry.
  const clientFile = path.join(app, 'client/plugins.ts');
  const client = readFileSync(clientFile, 'utf8');
  const verificationImport = "import verification from '@nocobase/app-plugin-verification/client';\n";
  if (client.includes(verificationImport)) {
    writeFileSync(clientFile, client.replace(verificationImport, '').replace(/^  verification\(\),\n/m, ''));
  }

  // Use this checkout's packages for both the client and deployed server. The registrar
  // otherwise records a semver range for workspace links declared solely for this build.
  const manifestFile = path.join(app, 'package.json');
  const manifest = readJSON(manifestFile);
  for (const name of [...optional, ...examples]) {
    const packageName = `${scope}/app-plugin-${name}`;
    if (manifest.dependencies[packageName] && !manifest.dependencies[packageName].startsWith('workspace:')) {
      manifest.dependencies[packageName] = 'workspace:^';
    }
  }
  // The template resolves its default driver before applying connection overrides.
  for (const driver of new Set(['sqlite', connection.dialect])) {
    const pkg = `${scope}/db-${driver}`;
    manifest.dependencies[pkg] ??= manifest.devDependencies[pkg];
    delete manifest.devDependencies[pkg];
  }
  writeJSON(manifestFile, manifest);

  run(app, process.execPath, [path.join(root, cli), 'build'], { env });
  if (connection.dialect === 'postgres') await exportPostgresOpenApi(root, openapi);
  else builtCli(['openapi', 'export', '--output', openapi]);
  builtCli(['db', 'apply', '--dry-run', '--json'], plan);
  builtCli(['db', 'apply', '--json'], applied);

  const result = {
    profile,
    workspace: root,
    template: app,
    dist,
    client: path.join(dist, 'client'),
    openapi,
    ...(connection.dialect === 'postgres' ? { postgres: connection.database } : { sqlite }),
    config,
    storage,
    registrations,
    plan,
    applied,
    registrationNotes: {
      verification: 'Server and configuration only. Its client export provides API helpers and hooks.',
    },
    incompatible: [{
      packages: [`${scope}/app-plugin-department`, `${scope}/app-plugin-organization`],
      omitted: `${scope}/app-plugin-${profile === 'organization' ? 'department' : 'organization'}`,
      reason: organizationConflict,
    }],
  };
  if (!existsSync(path.join(result.client, 'index.html')) || (result.sqlite && !existsSync(sqlite))) {
    throw new Error('The stock CLI did not produce the reference application');
  }
  writeJSON(path.join(root, 'reference.json'), result);
  console.log(JSON.stringify(result, null, 2));
}

async function main() {
  const { values } = parseArgs({
    options: {
      workspace: { type: 'string', default: path.resolve(import.meta.dirname, '../../../../..') },
      profile: { type: 'string', default: 'default' },
      postgres: { type: 'boolean' },
      help: { type: 'boolean', short: 'h' },
    },
  });
  if (values.help) {
    console.log('Usage: node build.mjs [--workspace PATH] [--profile stock|default|organization|examples|sdk] [--postgres]');
    console.log('The examples profile registers the routes, repository and queue examples on PostgreSQL.');
    console.log('The sdk profile registers Mail and the public workspace examples in a private PostgreSQL fixture.');
    console.log('With --postgres a new private database is retained for comparison. Use NB_DATABASE_TEST_PG_HOST and NB_DATABASE_TEST_PG_USERNAME.');
    console.log('Stages an installed workspace under the OS temporary directory and runs the stock NocoBase build.');
    console.log('The organization profile replaces the incompatible default Departments plugin.');
    return;
  }
  if (!['stock', 'default', 'organization', 'examples', 'sdk'].includes(values.profile)) throw new Error(`Unknown profile ${values.profile}`);
  if (['examples', 'sdk'].includes(values.profile) && !values.postgres) throw new Error(`Use --postgres for the ${values.profile} fixture.`);
  const source = realpathSync(values.workspace);
  if (!existsSync(path.join(source, template, 'node_modules', scope, 'app-cli', 'package.json'))) {
    throw new Error(`Install the NocoBase workspace dependencies before building a reference: ${source}`);
  }
  const root = realpathSync(mkdtempSync(path.join(tmpdir(), 'nb-full-reference.')));
  console.error(`Reference workspace: ${root}`);
  copyWorkspace(source, root);
  await buildReference(root, values.profile, values.postgres ? await createPostgres(root) : undefined);
}

if (process.argv[1] && import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href) await main();
