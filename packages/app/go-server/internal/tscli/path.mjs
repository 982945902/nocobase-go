// CLI paths are lexical. They never provide access to the host filesystem.
let cwd = '/';
export function setCommandDirectory(root) { cwd = root ?? '/'; }
export function commandDirectory() { return cwd; }
function normalize(path) {
  const absolute = path.startsWith('/');
  const components = [];
  for (const part of path.split('/')) {
    if (!part || part === '.') continue;
    if (part === '..' && components.length && components.at(-1) !== '..') components.pop();
    else if (part !== '..' || !absolute) components.push(part);
  }
  return (absolute ? '/' : '') + components.join('/') || '.';
}

export function resolve(...parts) {
  const start = parts.findLastIndex((part) => part.startsWith('/'));
  return normalize(start === -1 ? [cwd, ...parts].join('/') : parts.slice(start).join('/'));
}

export function join(...parts) { return normalize(parts.filter(Boolean).join('/')); }
export default { resolve, join };
