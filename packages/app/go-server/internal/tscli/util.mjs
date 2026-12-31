export function inspect(value) {
  if (typeof value === 'string') return value;
  try {
    return JSON.stringify(value) ?? String(value);
  } catch {
    return String(value);
  }
}

export function format(value, ...values) {
  if (arguments.length === 0) return '';
  if (typeof value !== 'string') return [value, ...values].map(inspect).join(' ');
  let consumed = 0;
  const formatted = value.replace(/%[%sdifjoOc]/g, (token) => {
    if (token === '%%') return values.length === 0 ? token : '%';
    if (consumed === values.length) return token;
    const item = values[consumed++];
    switch (token) {
      case '%d': return String(Number(item));
      case '%i': return String(parseInt(item, 10));
      case '%f': return String(parseFloat(item));
      case '%c': return '';
      default: return inspect(item);
    }
  });
  return [formatted, ...values.slice(consumed).map(inspect)].join(' ');
}

export function stripVTControlCharacters(value) {
  return value.replace(/\x1b\[[0-?]*[ -/]*[@-~]/g, '');
}
