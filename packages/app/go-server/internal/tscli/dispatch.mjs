import registry from 'nbcli:registry.mjs';
import { AppCommand, CommandError } from '@nocobase/app-cli';
import { Command, CommandHelp, cacheCommand, prettyPrint } from './oclif.mjs';
import { process, console, output } from './platform.mjs';
import { closeOpenRuntimes, resumeLifecycle, setCommandRoot } from './app-context.mjs';
import { setCommandDirectory } from './path.mjs';

const { topic, description, application, entries } = registry;
const commands = new Map();
for (const [name, ctor, file] of entries) {
  const id = name ? `${topic}:${name}` : topic;
  if (typeof ctor !== 'function' || !(ctor.prototype instanceof Command)) {
    throw new Error(file
      ? `${file} must default-export an oclif Command class to answer to "${id.replaceAll(':', ' ')}".`
      : `${id} must be an oclif command class.`);
  }
  commands.set(id, ctor);
}

const config = {
  bin: 'nocobase',
  topicSeparator: ' ',
  commandIDs: [...commands.keys()],
  pjson: { oclif: {} },
  findCommand(id) { return commands.get(id); },
  scopedEnvVarKeys() { return []; },
  async runHook() { return { successes: [], failures: [] }; },
};

function select(args) {
  let id = '';
  let match;
  for (let i = 0; i < args.length && !args[i].startsWith('-'); i++) {
    id = id ? `${id}:${args[i]}` : args[i];
    const command = commands.has(id);
    if (command) match = { id, rest: args.slice(i + 1) };
    if (!config.commandIDs.some((name) => name.startsWith(`${id}:`))) break;
    if (application && !command && args.slice(i + 1).every((arg) => arg === '--help' || arg === '-h' || arg === '--json')) {
      match = { topic: id };
    }
  }
  return match;
}

function isHelp(args) {
  for (const arg of args) {
    if (arg === '--') return false;
    if (arg === '--help' || arg === '-h') return true;
  }
  return false;
}

function printTopic(id = topic) {
  if (id === topic && description) console.log(description);
  const visible = [...commands].filter(([name, command]) => name.startsWith(`${id}:`) && !command.hidden);
  console.log(`USAGE\n  $ nocobase ${id.replaceAll(':', ' ')}${visible.length ? ' COMMAND' : ''}`);
  if (visible.length) {
    console.log('COMMANDS');
    for (const [id, command] of visible.sort(([a], [b]) => a.localeCompare(b))) {
      const summary = command.summary ?? command.description?.split('\n')[0];
      console.log(`  ${id.replaceAll(':', ' ')}${summary ? `  ${summary}` : ''}`);
    }
  }
}

// The script boundary accepts a synchronous JSON result. MoeJS drains the
// microtasks queued by the command before the result object is serialized.
let result;
export function dispatch({ args, metadata, root, lifecycleErrors }) {
  if (lifecycleErrors !== undefined) {
    resumeLifecycle(lifecycleErrors);
    return result;
  }
  if (metadata) {
    const keys = [...commands.keys()].map((id) => id.slice(topic.length + 1)).sort();
    return { topic, commands: keys, ready: true };
  }
  setCommandRoot(root);
  setCommandDirectory(root);
  result = { ready: false };
  run(args ?? []).then(
    (value) => { Object.assign(result, value, { ready: true }); },
    (error) => { Object.assign(result, { error: String(error), ready: true }); },
  );
  return result;
}

async function execute(ctor, args) {
  try {
    await ctor.run(args, config);
  } catch (error) {
    const exit = error?.oclif?.exit;
    process.exitCode = typeof exit === 'number' ? exit : process.exitCode ?? error?.exitCode ?? 1;
    if (process.exitCode !== 0) {
      const { name = 'Error', message = String(error), code, suggestions, ref, bang } = error ?? {};
      console.error(prettyPrint({ name, message, code, suggestions, ref, bang }));
    }
  }
}

async function run(args) {
  process.argv = ['nocobase', 'nocobase', ...args];
  const selected = select(args);
  if (selected?.topic) {
    printTopic(selected.topic);
  } else if (selected) {
    const ctor = commands.get(selected.id);
    ctor.id = selected.id;
    if (isHelp(selected.rest)) {
      const command = await cacheCommand(ctor, { type: 'core' }, true);
      console.log(new CommandHelp(command, config, { maxWidth: 80, stripAnsi: true }).generate());
    } else {
      await execute(ctor, selected.rest);
    }
  } else if (args[0] === topic && (args.length === 1 || (args.length === 2 && isHelp(args.slice(1))))) {
    printTopic();
  } else {
    const flagIndex = args.findIndex((arg) => arg.startsWith('-'));
    const words = args.slice(0, flagIndex < 0 ? args.length : flagIndex);
    const delimiter = args.indexOf('--');
    const json = args.slice(0, delimiter < 0 ? args.length : delimiter).includes('--json');
    await execute(class UnknownCommand extends AppCommand {
      static id = words.join(':');
      async run() {
        throw new CommandError(`Command "${this.commandName}" not found.`, { code: 'INVALID_USAGE', exit: 2 });
      }
    }, json ? ['--json'] : []);
  }
  await closeOpenRuntimes(console.warn);
  return { code: process.exitCode ?? 0, ...output() };
}
