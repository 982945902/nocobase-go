import { createSubjectRegistry } from './core/runs/ports.js';
import { agentsToken, installAgentSubjects } from 'nocobase-tsroutes:bridge';
export { agentsToken };

const subjects = createSubjectRegistry();
function declarations() {
  return subjects.list().map(binding => {
    for (const key of Object.keys(binding)) {
      if (!['kind', 'title', 'path', 'context', 'sessionPolicy', 'workspaces'].includes(key)) {
        throw new Error('Unsupported agent subject property: ' + key);
      }
    }
    if (typeof binding.context?.assemble !== 'function' ||
        Object.keys(binding.context).some(key => !['assemble', 'recoveryIndependent'].includes(key)) ||
        binding.workspaces && (typeof binding.workspaces.resolveKeys !== 'function' || typeof binding.workspaces.settled !== 'function')) {
      throw new Error('Unsupported agent subject callbacks');
    }
    return { kind: binding.kind, recoveryIndependent: binding.context.recoveryIndependent === true, workspaces: !!binding.workspaces };
  });
}

async function invoke({ kind, operation, claim, keys }) {
  const binding = subjects.get(kind);
  if (!binding) throw new Error('Unavailable agent subject');
  if (operation === 'resolveKeys') return Object.fromEntries(await binding.workspaces.resolveKeys(undefined, keys));
  if (operation === 'settled') return [...await binding.workspaces.settled(undefined, keys)];
  const spec = await binding.context.assemble(undefined, claim);
  const { subject, turn, effort, ...fields } = spec;
  if (typeof subject?.key !== 'string' || !subject.key || typeof subject.noun !== 'string' || typeof turn?.prompt !== 'string') {
    throw new Error('Invalid agent subject assembly');
  }
  return { ...fields, key: subject.key, noun: subject.noun, title: subject.title, url: subject.url,
    effort: effort === null ? '' : effort, turn: turn.prompt, fresh: turn.fresh, resumed: turn.resumed,
    previousSummary: turn.previousSummary, startFresh: !claim.freshSession && claim.resumeSessionId !== undefined && binding.sessionPolicy?.(claim) === 'fresh' };
}
installAgentSubjects({ subjects, declarations, invoke });
