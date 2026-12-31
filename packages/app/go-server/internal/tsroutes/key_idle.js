const keyColumns = ['id', 'name', 'referenceId', 'enabled', 'createdAt', 'expiresAt', 'lastRequest', 'metadata'];
const systemColumns = ['identityId', 'keyId', 'ownerId', 'remindedAt'];

const invalid = () => new Error('invalid API key idle query');
const host = (method, payload) => {
  const result = __nocobaseHost('apiKeys.idle.' + method, payload);
  if (Object.hasOwn(result, 'error')) throw new Error(result.error);
  return result.value;
};

function stamp(value) {
  if (!(value instanceof Date) || !Number.isFinite(value.getTime())) throw invalid();
  return value.toISOString();
}

function snapshot({ id, createdAt, lastRequest }) {
  if (typeof id !== 'string' || typeof createdAt !== 'string' ||
      (lastRequest !== null && typeof lastRequest !== 'string')) throw invalid();
  return { id, createdAt, lastRequest };
}

export async function disableIfIdle(identityId, key, days, now) {
  return host('disableIfIdle', { identityId, key: snapshot(key), days, now: stamp(now) });
}

export async function deliverNotices(noticeId) {
  return host('deliverNotices', noticeId === undefined ? {} : { noticeId });
}

function sameColumns(columns, expected) {
  return Array.isArray(columns) && columns.length === expected.length &&
    expected.every(column => columns.includes(column));
}

function selectIdleRows(table) {
  const expected = table === 'apikey' ? keyColumns : systemColumns;
  let selected = false;
  let configFilter = false;
  const query = {
    select(columns) {
      if (selected || !sameColumns(columns, expected)) throw invalid();
      selected = true;
      return query;
    },
    where(column, op, value) {
      if (table !== 'apikey' || configFilter || column !== 'configId' || op !== '=' || value !== 'default') throw invalid();
      configFilter = true;
      return query;
    },
    async execute() {
      if (!selected || (table === 'apikey' && !configFilter)) throw invalid();
      return host(table === 'apikey' ? 'selectKeys' : 'selectSystemKeys', {});
    },
  };
  return query;
}

function updateIdleRows(table) {
  const conditions = new Map();
  let changes;
  const query = {
    where(column, op, value) {
      if (conditions.has(column)) throw invalid();
      conditions.set(column, { op, value });
      return query;
    },
    set(values) {
      if (changes !== undefined || !values || typeof values !== 'object') throw invalid();
      changes = values;
      return query;
    },
    async execute() {
      if (!changes) throw invalid();
      const fields = Object.keys(changes);
      if (table === 'apiKeySystemKeys') {
        if (fields.length !== 1 || fields[0] !== 'remindedAt' || conditions.size !== 1) throw invalid();
        const identity = conditions.get('identityId');
        if (identity?.op !== '=' || typeof identity.value !== 'string') throw invalid();
        return host('remindSystemKey', { identityId: identity.value, remindedAt: stamp(changes.remindedAt) });
      }

      const id = conditions.get('id');
      const enabled = conditions.get('enabled');
      const created = conditions.get('createdAt');
      const last = conditions.get('lastRequest');
      if (conditions.size !== 4 || id?.op !== '=' || enabled?.op !== '=' || enabled.value !== true ||
          created?.op !== '=' || !last || last.op !== (last.value === null ? 'is' : '=')) throw invalid();
      const key = snapshot({ id: id.value, createdAt: created.value, lastRequest: last.value });
      if (fields.length === 2 && fields.includes('enabled') && fields.includes('updatedAt') && changes.enabled === false) {
        return host('updateKey', { key, updatedAt: stamp(changes.updatedAt) });
      }
      if (fields.length !== 1 || fields[0] !== 'metadata' || typeof changes.metadata !== 'string') throw invalid();
      let parsed;
      try {
        parsed = JSON.parse(changes.metadata);
      } catch {
        throw invalid();
      }
      if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed) ||
          Object.keys(parsed).some(field => !['idleDisableDays', 'idleRemindedAt', 'expiryRemindedFor'].includes(field))) throw invalid();
      const { idleRemindedAt, expiryRemindedFor } = parsed;
      return host('updateKey', { key, metadata: { idleRemindedAt, expiryRemindedFor } });
    },
  };
  return query;
}

export function idleConnection() {
  return {
    query: {
      selectFrom(table) {
        if (table !== 'apikey' && table !== 'apiKeySystemKeys') throw invalid();
        return selectIdleRows(table);
      },
      updateTable(table) {
        if (table !== 'apikey' && table !== 'apiKeySystemKeys') throw invalid();
        return updateIdleRows(table);
      },
    },
  };
}
