const isAbsolute = (value) => value.startsWith('/');

function normalize(value) {
  const absolute = isAbsolute(value);
  const parts = [];
  for (const part of value.split('/')) {
    if (!part || part === '.') continue;
    if (part !== '..') parts.push(part);
    else if (parts.length && parts[parts.length - 1] !== '..') parts.pop();
    else if (!absolute) parts.push(part);
  }
  const result = (absolute ? '/' : '') + parts.join('/');
  return result && result !== '/' && value.endsWith('/') ? result + '/' : result || '.';
}

function resolve(...values) {
  let path = '';
  for (const value of values) {
    if (typeof value !== 'string') throw new TypeError('A path segment must be a string.');
    if (value) path = isAbsolute(value) ? value : path ? path + '/' + value : value;
  }
  if (!isAbsolute(path)) throw new Error('A plugin path must resolve from an absolute path.');
  return normalize(path).replace(/\/$/, '') || '/';
}

function join(...values) {
  if (values.some((value) => typeof value !== 'string')) throw new TypeError('A path segment must be a string.');
  return normalize(values.filter(Boolean).join('/'));
}

function dirname(value) {
  const effective = value.replace(/\/+$/, '');
  const end = effective.lastIndexOf('/');
  if (end < 0) return isAbsolute(value) ? '/' : '.';
  return effective.slice(0, end).replace(/\/+$/, '') || '/';
}

function relative(from, to) {
  const left = resolve(from).split('/').filter(Boolean);
  const right = resolve(to).split('/').filter(Boolean);
  let common = 0;
  while (common < left.length && left[common] === right[common]) common++;
  return [...left.slice(common).map(() => '..'), ...right.slice(common)].join('/');
}

const sep = '/';
const posix = { isAbsolute, normalize, resolve, relative, join, dirname, sep };
export { isAbsolute, normalize, resolve, relative, join, dirname, sep, posix };
export default posix;
