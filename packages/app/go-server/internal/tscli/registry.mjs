import plugin from 'nbcli:plugin';
import owner from 'nbcli:owner';

if (plugin?.packageName !== owner || !plugin.topic || !plugin.commands) {
  throw new Error(`The ./cli export must declare a CLI plugin owned by ${owner}.`);
}

const entries = Object.entries(plugin.commands);
if (plugin.rootCommand) entries.push(['', plugin.rootCommand]);
export default {
  topic: plugin.extendsTopic ?? plugin.topic,
  description: plugin.description,
  entries,
};
