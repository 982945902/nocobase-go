import { format } from './util.mjs';
import { commandDirectory } from './path.mjs';

let stdout = '';
let stderr = '';

export function output() { return { stdout, stderr }; }

export const console = Object.freeze({
  log: (...items) => { stdout += `${format(...items)}\n`; },
  error: (...items) => { stderr += `${format(...items)}\n`; },
  warn: (...items) => { stderr += `${format(...items)}\n`; },
});

export const process = {
  // oclif uses the stdin TTY marker to skip probing for implicit piped arguments.
  stdin: Object.freeze({ isTTY: true }),
  stdout: Object.freeze({ isTTY: false, columns: 80, on() {}, write: (value) => { stdout += String(value); } }),
  stderr: Object.freeze({ isTTY: false, columns: 80, on() {}, write: (value) => { stderr += String(value); } }),
  env: Object.create(null),
  argv: [],
  versions: Object.freeze({}),
  platform: 'linux',
  cwd: commandDirectory,
  emitWarning: (message) => { console.warn(message); },
};

export default process;
