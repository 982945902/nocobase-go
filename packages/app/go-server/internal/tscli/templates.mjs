// oclif help templates use simple property paths. Rendering these needs no dynamic code.
function render(template, context) {
  return template.replace(/<%[=-]\s*([\w.]+)\s*%>/g, (match, path) => {
    const value = path.split('.').reduce((object, key) => object?.[key], context);
    return typeof value === 'string' || typeof value === 'number' ? String(value) : match;
  });
}

export default { render };
