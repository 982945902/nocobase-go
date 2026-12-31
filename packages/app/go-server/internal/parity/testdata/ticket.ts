import { agentsToken } from '@nocobase/app-plugin-agents/server/tokens';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { ServiceProvider } from '@nocobase/service-provider';

const url = 'https://example.test/local/project.git';
class Ticket extends ServiceProvider {
  name = 'parity-ticket';
  async boot() {
    const agents = this.app.container.resolve(agentsToken);
    agents.subjects.register({
      kind: 'ticket', title: { key: 'ticket', ns: 'parity' }, path: '/ticket/{id}',
      workspaces: {
        async resolveKeys(_conn, keys) {
          const found = new Map();
          for (const key of keys) {
            if (key === 'ambiguous') found.set(key, ['42', '43']);
            else if (key.startsWith('ticket-')) found.set(key, [key.slice(7)]);
          }
          return found;
        },
        async settled(_conn, ids) { return new Set(ids); },
      },
      sessionPolicy: claim => claim.inputs[0]?.text === 'Start over' ? 'fresh' : 'reuse',
      context: {
        async assemble(_conn, claim) {
          return {
            subject: { key: `ticket:${claim.run.subject.id}`, noun: 'ticket', title: 'Offline ticket', url: `/ticket/${claim.run.subject.id}` },
            task: ' Local repository ', data: { ticketId: claim.run.subject.id, status: claim.run.status, count: claim.inputs.length },
            scopes: [{ scope: 'team', scopeId: 'offline' }],
            context: claim.freshSession ? ' Complete ticket history ' : claim.resumeSessionId ? 'Session: ' + claim.resumeSessionId : 'Initial state',
            briefLayout: claim.inputs[0]?.text === 'Local grant check' ? 'stable-prefix' : undefined,
            guidance: { rules: ['Keep changes local.', 'Describe the result.'], whenBlocked: 'Report a missing dependency.' },
            turn: { prompt: claim.inputs.map(input => input.text).join('\n'), resumed: 'Continue.', fresh: 'Read first.' },
            dirs: [
              { kind: 'directory', path: '/offline/sample', runnerId: '91003', scopeId: 'resource-local', initPrompt: 'Local setup' },
              { kind: 'repo', url, path: 'source', branch: 'work', defaultBranch: 'main' },
            ],
          };
        },
      },
    });
  }
}

export default defineServerPlugin({
  packageName: '@local/app-plugin-ticket', baseDir: import.meta.dirname, serviceProviders: [Ticket],
});
