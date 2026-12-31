import { readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { deriveAllCliCommands } from '../../../../app-server/src/router/cli/derive.js';
import { CLI_MANIFEST_VERSION } from '../../../../app-server/src/router/cli/types.js';
import { buildCliCatalog } from '../../../../../plugins/app-plugin-agents/server/cli-access/catalog.js';
import { buildCatalog, isReadOnlyCommand } from '../../../../../plugins/app-plugin-agents/server/mcp/catalog.js';
import { RESERVED_CLI_BINS } from '../../../../../plugins/app-plugin-agents/shared/cli-access.js';
import { installScript } from '../../../../../plugins/app-plugin-agents/server/route-support/install.js';

const output = process.argv[2];
const document = JSON.parse(readFileSync(join(output, 'openapi.json'), 'utf8'));
const commands = deriveAllCliCommands(document, {
  identitySchemes: { runToken: 'run' },
  // The authentication provider exposes raw Better Auth paths only in the API document.
  exclude: [{ paths: ['/api/auth/'] }],
});
const cli = buildCliCatalog(document, commands);
const mcp = buildCatalog(document, commands);
const cliModules = [...cli.modules.values()].map((module) => ({
  ...module,
  commands: [...cli.commands.values()]
    .filter((command) => command.module === module.module)
    .map(({ path, module, source, ...command }) => command)
    .sort((a, b) => a.commandId.localeCompare(b.commandId)),
}));
const mcpModules = [...mcp.modules.values()].map((module) => ({
  ...module,
  actions: [...mcp.actions.values()]
    .filter((action) => action.module === module.module)
    .map(({ actionId, summary, description, method, readOnly, destructive }) => ({ actionId, summary, description, method, readOnly, destructive }))
    .sort((a, b) => a.actionId.localeCompare(b.actionId)),
}));
writeFileSync(join(output, 'agents-cli.json'), JSON.stringify({
  version: CLI_MANIFEST_VERSION, commands, cliModules, mcpModules,
  readCommands: commands.filter(isReadOnlyCommand).map((command) => command.id),
  reservedBins: [...RESERVED_CLI_BINS],
}));
for (const cliEnabled of [true, false]) {
  const filename = cliEnabled ? 'agents-install.sh' : 'agents-install-runner.sh';
  writeFileSync(join(output, filename), installScript({
    cli: 'go-template-cli', product: 'go-template-product',
    displayName: 'GO_TEMPLATE_DISPLAY', envPrefix: 'GO_TEMPLATE_PREFIX',
    server: 'http://go-template.invalid', cliEnabled,
  }));
}
