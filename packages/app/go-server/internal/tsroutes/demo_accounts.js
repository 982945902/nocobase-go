import { demoCall } from 'nocobase-tsroutes:demo';
import { DemoAccountSignIn } from './accounts.js';


export function createAccountSignIn(app) {
  return new DemoAccountSignIn({
    auth: {
      async getSession() { return demoCall('accounts.getSession'); },
    },

    authorization() {
      let protection;
      return {
        permissionSets: {
          async list() {
            const sets = demoCall('accounts.permissionSets');
            protection = new Map(sets.map(({ key, protection }) => [key, protection]));
            return sets;
          },
          async listAssignments() { return demoCall('accounts.listAssignments'); },
          protection(key) { return protection?.get(key); },
        },
      };
    },
    enabled: () => {
      const settings = app.config.get('demoMode');
      return settings?.enabled === true && settings.quickSignIn !== false;
    },
    accounts: async () => demoCall('accounts.accounts'),
  });
}

export function createVisitorSession({ id, username }) {
  return demoCall('accounts.issue', { id, username }) ? ['visitor'] : [];
}
