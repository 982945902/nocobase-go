function sameValue(a, b) {
  if (Object.is(a, b)) return true;
  if (!a || !b || typeof a !== 'object' || typeof b !== 'object' || Array.isArray(a) !== Array.isArray(b)) return false;
  return Object.keys(a).length === Object.keys(b).length && Object.keys(a).every(key => Object.hasOwn(b, key) && sameValue(a[key], b[key]));
}

function validateVariant(plugin, input) {
  const { owner, section, group, variant, name, entry, deployed, stored, provided } = input;
  const rule = plugin.configVariants?.find(v => v.section === section && v.group === group && v.variant === variant);
  if (plugin.packageName !== owner || !rule || rule.validators.length !== input.validators ||
      !sameValue(Object.keys(rule.fields), input.fields) || !sameValue(rule.aliases ?? {}, input.aliases ?? {}) ||
      !sameValue(rule.writable, input.writable ?? []) ||
      rule.secret.length !== Object.keys(input.secretRules ?? {}).length || rule.secret.some(path => {
        const spec = rule.fields[path];
        return !sameValue({type: spec.type ?? '', required: spec.required ?? false, enum: spec.enum ?? null}, input.secretRules[path]);
      })) throw Error('Variant declaration mismatch');
  const entryPath = group.slice(0, -1) + name;
  const root = section + '.' + entryPath;
  const read = (value, path) => {
    if (!path) return value;
    for (const key of path.split('.')) {
      if (value == null || !Object.hasOwn(value, key)) return undefined;
      value = value[key];
    }
    return value;
  };
  const issues = [];
  const push = level => (path, message, options) => {
    issues.push({ level, path, message, fix: options?.fix });
  };
  const context = {
    section, entryPath, name, variant,
    get(path) {
      if (path === 'auth.authenticators' && input.peers)
        return Object.fromEntries(input.peers.map(peer => [peer.name, peer.name === name ? entry : peer.entry]));
      return path === root ? entry : path.startsWith(root + '.') ? read(entry, path.slice(root.length + 1)) : undefined;
    },
    deployed: path => read(deployed, path),
    isStored: path => read(stored, path) !== undefined,
    isUserProvided: path => read(provided, path) !== undefined,
    error: push('error'), warning: push('warning'),
  };
  for (const [field, spec] of Object.entries(rule.fields)) {
    const alias = Object.keys(rule.aliases ?? {}).find(key => rule.aliases[key] === field);
    const current = read(entry, field);
    const selected = current === undefined && alias ? alias : field;
    const value = selected === field ? current : read(entry, selected);
    const type = Array.isArray(value) ? 'array' : typeof value;
    let message = input.problems && Object.hasOwn(input.problems, selected) ? input.problems[selected] : undefined;
    if (spec.required && (value == null || (type === 'string' && !value.trim()) ||
      (type === 'array' && !value.length) || (type === 'object' && !Object.keys(value).length))) message = 'is required.';
    else if (value != null && !(spec.secret && value === '[redacted]')) {
      if (spec.type && spec.type !== type) message = 'must have type ' + spec.type + '.';
      else if (spec.enum && !spec.enum.some(option => sameValue(option, value))) message = 'must be an allowed value.';
    }
    if (message) context.error(field, message, { fix: 'pnpm nocobase config set ' +
      (spec.secret ? '--from-env ' + root + '.' + field + '=ENV_NAME' : root + '.' + field + '=<value>') });
  }
  const output = { issues };
  async function run() {
    for (const validate of rule.validators) {
      try { await validate(entry, context); }
      catch (error) { context.error('', 'validation failed: ' + (error instanceof Error ? error.message : String(error))); }
    }
    output.done = true;
  }
  run();
  return output;
}
