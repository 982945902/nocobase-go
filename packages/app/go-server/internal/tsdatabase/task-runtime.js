export function callHost(method, payload) {
  const result = __nocobaseHost(method, payload);
  if (result.error !== undefined) throw new Error(result.error);
  return result.value;
}

const query = {
  selectFrom(table) {
    const request = { table };
    const select = {
      select(column) { request.column = column; return select; },
      where(field, operator, value) {
        request.where = { field, operator, value };
        return select;
      },
      async executeTakeFirst() {
        return callHost('first', request) ?? undefined;
      },
    };
    return select;
  },
  insertInto(table) {
    return {
      values(values) {
        return {
          async execute() {
            callHost('insert', { table, rows: Array.isArray(values) ? values : [values] });
            return [];
          },
        };
      },
    };
  },
};

export async function runSeed(seed) {
  await seed.run({
    query,
    repository(table) {
      return {
        async exists() {
          const { installed, exists } = callHost('exists', { table });
          if (!installed) {
            const error = new Error(`Collection ${table} is not installed`);
            error.code = 'COLLECTION_NOT_FOUND';
            throw error;
          }
          return exists;
        },
      };
    },
  });
  return null;
}

export async function runDown(migration) {
  await migration.down({
    query,
    builder: {
      async alterCollection(table, callback) {
        await callback({ alterField(field, spec) { callHost('alter', { table, field, spec }); } });
      },
    },
  });
  return null;
}
