// The Go CLI supplies a config already restricted to the packaged commands.
export const Config = {
  async load(config) {
    if (config?.bin === 'nocobase') return config;
    throw new Error('Loading an oclif configuration from disk is unavailable.');
  },
};
