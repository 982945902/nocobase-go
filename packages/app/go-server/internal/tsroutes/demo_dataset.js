import { installDemoDataset } from 'nocobase-tsroutes:bridge';
import { demoDataToken, demoModeServiceToken } from './tokens.js';
import { createDemoClock } from './data/clock.js';
export { demoDataToken, demoModeServiceToken };

let dataset, sealed = false;
const steps = new Map();

function call(name, payload) {
  const result = __nocobaseHost('dataset.' + name, payload);
  if (Object.hasOwn(result, 'error')) throw Error('Demo dataset operation refused: ' + name);
  return result.value;
}

function register(value) {
  if (sealed || (dataset && dataset.id !== value.id)) throw Error('A demo dataset is already registered');
  if ((typeof value.generate === 'function') === (typeof value.steps === 'function') ||
      typeof value.clear !== 'function' || typeof value.accounts !== 'function' || !value.languages.length) {
    throw Error('Invalid demo dataset');
  }
  dataset = value;
}

function describe() {
  sealed = true;
  if (!dataset) return;
  const variants = dataset.languages.map(language => {
    const list = dataset.generate ? [{ key: 'generate', run: context => dataset.generate(context) }] : dataset.steps(language);
    if (list.some(step => typeof step.run !== 'function')) throw Error('Invalid demo dataset step');
    steps.set(language, list);
    return { language, timeZone: dataset.timeZone?.(language) ?? 'UTC',
      steps: list.map(({ key, weight }) => ({ key, weight: weight ?? 1 })) };
  });
  return { id: dataset.id, variants, counts: !!dataset.counts, answers: dataset.answers?.map(answer => answer.id) };
}

async function invoke({ method, language, actorId, startedAt, step, data, records, request }) {
  if (method === 'accounts') return dataset.languages.map(lang => dataset.accounts(lang));
  if (method === 'answer') {
    const model = { model: request.Model, system: request.System, prompt: request.Prompt, language: request.Language,
      messages: (request.Messages ?? []).map(m => ({ role: m.Role, content: m.Content,
        ...(m.ToolCallID && { toolCallId: m.ToolCallID }),
        ...(m.ToolCalls?.length && { toolCalls: m.ToolCalls.map(c => ({ id: c.ID, name: c.Name, arguments: c.Arguments })) }) })),
      tools: (request.Tools ?? []).map(t => ({ name: t.Name, description: t.Description, parameters: t.Parameters })),
      toolResults: (request.ToolResults ?? []).map(t => ({ name: t.Name, content: t.Content })) };
    const answer = dataset.answers.find(item => item.match(model));
    if (!answer) return null;
    const reply = await answer.reply(model);
    return typeof reply === 'string' ? { text: reply } : reply;
  }
  const common = { datasetId: dataset.id, language, actorId, progress: async fraction => call('progress', { fraction }) };
  if (method === 'counts' || method === 'clear') {
    const context = { ...common, data, records };
    if (method === 'counts') return dataset.counts(context);
    await dataset.clear(context);
    return true;
  }
  if (method !== 'run') throw Error('Unsupported demo operation');
  const clock = createDemoClock(new Date(startedAt), dataset.timeZone?.(language) ?? 'UTC', dataset.id + ':' + language);
  await steps.get(language)[step].run({ ...common, clock,
    get data() { return data; },
    async setData(patch) { call('setData', patch); data = { ...data, ...patch }; },
    async track(collection, ids, options) { call('track', { collection, ids: [ids].flat(), key: options?.key ?? 'id' }); },
    async createAccount(spec) { return call('createAccount', spec); },
    async createPermissionSet(spec) { call('createPermissionSet', spec); },
    async assignPermissionSet(userId, permissionSet) { call('assignPermissionSet', { userId, permissionSet }); },
  });
  return true;
}

installDemoDataset({ describe, invoke, bind(container, mode) {
  container.instance(demoModeServiceToken, Object.freeze(mode ?? { enabled: false, allowCollections: [] }));
  container.instance(demoDataToken, Object.freeze({ register }));
} });
