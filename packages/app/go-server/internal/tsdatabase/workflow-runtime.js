export function callHost(method, payload) {
  const result = __nocobaseHost(method, payload);
  if (result.error !== undefined) throw new Error(result.error);
  return result.value;
}

function statement(operation, table) {
  const request = { table, where: [], order: [] };
  const chain = {
    select(columns) { request.columns = Array.isArray(columns) ? columns : [columns]; return chain; },
    selectAll() { return chain; },
    where(field, operator, value) {
      if (typeof field === 'function') {
        const expression = (field, operator, value) => ({ field, operator, value });
        expression.or = or => ({ or });
        request.where.push(field(expression));
      } else request.where.push({ field, operator, value });
      return chain;
    },
    values(values) { request.rows = Array.isArray(values) ? values : [values]; return chain; },
    distinct() { request.distinct = true; return chain; },
    orderBy(field, direction = 'asc') { request.order.push({ field, direction }); return chain; },
    limit(limit) { request.limit = limit; return chain; },
    set(values) { request.rows = [values]; return chain; },
    async execute() { return callHost(operation, request); },
    async executeTakeFirst() { return callHost(operation, { ...request, limit: 1 })[0]; },
  };
  return chain;
}

const query = {
  selectFrom: table => statement('select', table),
  updateTable: table => statement('update', table),
  insertInto: table => statement('insert', table),
  deleteFrom: table => statement('delete', table),
};

function repository(table) {
  const where = filter => Object.entries(filter ?? {}).map(([field, value]) => ({ field, operator: value === null ? 'is' : '=', value }));
  return {
    async count() {
      if (!callHost('hasCollection', { table })) throw Object.assign(new Error('Missing collection'), { code: 'COLLECTION_NOT_FOUND' });
      return callHost('count', { table });
    },
    async findOne({ filter }) { return callHost('select', { table, where: where(filter), limit: 1 })[0]; },
    async findMany({ filter }) { return callHost('select', { table, where: where(filter) }); },
    async exists({ filter }) { return callHost('select', { table, where: where(filter), columns: [], limit: 1 }).length > 0; },
    async createOne({ values }) { return callHost('insert', { table, rows: [values] }); },
    async createMany({ values }) { return callHost('insert', { table, rows: values }); },
    async updateMany({ filter, values }) { return callHost('update', { table, where: where(filter), rows: [values] }); },
  };
}

const builder = {
  // The upstream builder compiles these callbacks at packaging time.
  createCollection: async table => callHost('createCollection', { table }),
  alterCollection: async table => callHost('alterCollection', { table }),
  alterField: async (table, name) => callHost('alterField', { table, name }),
  dropCollection: async table => callHost('dropCollection', { table }),
  hasCollection: async table => callHost('hasCollection', { table }),
  getCollection: async table => callHost('getCollection', { table }),
  dropConstraint: async (table, name) => callHost('dropConstraint', { table, name }),
  dropIndex: async (table, name) => callHost('dropIndex', { table, name }),
};

export async function runWorkflow(task, mode) {
  try {
    await task[mode]({ builder, query, repository });
  } catch (error) {
    callHost('finish', { error: error instanceof Error ? error.message : String(error) });
    return;
  }
  callHost('finish', {});
}
