// There is no host capability behind any unavailable Node API.
module.exports = new Proxy(Object.create(null), {
  get(_target, name) {
    if (name === '__esModule' || name === 'then') return undefined;
    if (name === 'EOL') return '\n';
    return function unavailable() {
      throw new Error(`The deployed Go CLI cannot use ${String(name)}.`);
    };
  },
});
