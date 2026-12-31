import { releaseTransactionConnection, transactionConnection } from '@nocobase/db';
import { installTableSettings } from 'nocobase-tsroutes:bridge';

function call(method, payload = {}) {
  const result = __nocobaseHost('tableSettings.' + method, payload);
  if (Object.hasOwn(result, 'error')) throw new Error(result.error);
  return result.value;
}

const access = Object.freeze({
  canRead: () => call('canRead'),
  canCustomize: () => call('canCustomize'),
  canPublish: () => call('canPublish'),
});

// The application owns registrations across plugin VMs. Pin the selected source for one request.
installTableSettings(async (registry, validated, run) => {
  const key = (validated.json ?? validated.query).table;
  const source = call('source', { key });
  if (!source) return run();
  const release = registry.register(source, access);
  try { return await run(); } finally { release(); }
});

export async function executeIdempotentMutation({ operation, input, authorize, authorizeReplay, execute }) {
  await authorize();
  const receipt = call('begin', { operation, input });
  if (receipt.replayed) {
    await authorizeReplay();
    return receipt;
  }
  const transaction = transactionConnection();
  try {
    const data = await execute(transaction);
    call('result', { result: data });
    return { data, replayed: false };
  } finally {
    releaseTransactionConnection(transaction);
  }
}
