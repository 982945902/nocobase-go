import { appendFileSync } from 'node:fs';
import { randomUUID } from 'node:crypto';
import { realpath } from 'node:fs/promises';
import { agentsToken } from '@nocobase/app-plugin-agents/server/tokens';
import { defineStandaloneServer } from '@nocobase/app-server/node';
import { resolveAppRuntime, startApplicationInScope } from '@nocobase/app-server/runtime';
import { ServiceProvider } from '@nocobase/service-provider';
import { createApp } from '../original/server/app.js';
import appRuntime from '../original/server/runtime.js';

const url = 'https://example.test/local/project.git';
class OfflineAccess extends ServiceProvider {
  name = 'parity-run-access';
  async boot() {
    const agents = this.app.container.resolve(agentsToken);
    agents.events.onAny((event) => {
      if (event.notice?.type === 'runner_quota' || event.notice?.type === 'runner_upgrade_required') {
        appendFileSync(new URL('./notices.jsonl', import.meta.url), JSON.stringify(event) + '\n', { mode: 0o600 });
      }
    });

    agents.repoAccess.register({
      key: 'offline',
      async forRun(_conn, ctx) {
        if (!ctx.onDemand || !ctx.repos.some(repo => repo.url === url)) return null;
        return { onDemand: [url, 'https://example.test/outside.git'], trailers: ['Offline: yes'] };
      },
      async issue(request) {
        if (request.url !== url) return null;
        return { username: request.refresh ? 'renewed' : 'first', password: randomUUID(), expiresAt: new Date(Date.now() + 60000).toISOString() };
      },
    });
    agents.npmCredentialProviders.register({
      key: 'offline',
      async issue(request) {
        return request.reason === 'notFound' && request.package === '@nocobase/offline' ? randomUUID() : null;
      },
    });
  }
}
const standalone = defineStandaloneServer({
  rootDir: await realpath(new URL('../original/', import.meta.url)),
  appRuntime,
  async createServer(scope) {
    const app = createApp(await resolveAppRuntime(appRuntime, scope));
    app.addServiceProvider(OfflineAccess);
    return startApplicationInScope(scope, app);
  },
});
standalone.start();
