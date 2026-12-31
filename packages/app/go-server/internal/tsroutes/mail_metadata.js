export function messageQuery(call, updateTable) {
  const list = value => Array.isArray(value) ? value : [value];
  const compare = (column, op, value) => value?.statement
    ? { column, op, query: value.statement } : { column, op, value };
  const aggregate = (column, distinct = false) => ({
    distinct: () => aggregate(column, true),
    as: alias => ({ column, distinct, alias }),
  });
  const expression = Object.assign(compare, {
    eb: compare,
    fn: { count: column => aggregate(column), countAll: () => aggregate('*') },
    and: terms => ({ op: 'and', terms }), or: terms => ({ op: 'or', terms }),
    exists: query => ({ op: 'exists', query: query.statement }),
    not: term => ({ op: 'not', terms: [term] }),
    selectFrom: table => select({ table }),
  });
  function select(statement) {
    const patch = changes => select({ ...statement, ...changes });
    const append = (field, ...values) => patch({ [field]: [...(statement[field] ?? []), ...values] });
    const execute = () => call(statement.deleting ? 'meta.prune' : 'meta.messages', statement);
    return {
      statement,
      set: data => patch({data}),
      selectAll: () => patch({ columns: undefined }),
      select(input) {
        const items = list(typeof input === 'function' ? input(expression) : input);
        return append('columns', ...items.map(item => typeof item === 'string' ? { column: item } : item));
      },
      where: (column, op, value) => append('filters', typeof column === 'function' ? column(expression) : compare(column, op, value)),
      whereRef: (column, op, ref) => append('filters', { column, op, ref }),
      orderBy: (column, direction = 'asc') => append('order', { column, direction }),
      limit: limit => patch({ limit }), offset: offset => patch({ offset }),
      distinct: () => patch({ distinct: true }), groupBy: group => patch({ group: list(group) }),
      async execute() { return execute(); },
      async executeTakeFirst() { return (await patch({limit: 1}).execute())[0]; },
      async pluck(column) {
        const name = column.split('.').at(-1);
        return (await this.select(column).execute()).map(row => row[name]);
      },
    };
  }
  const query = Object.freeze({selectFrom: expression.selectFrom, updateTable: updateTable ?? (table => select({ table })),
    deleteFrom: table => select({ table, deleting: true }),
  });
  return {query: () => query, connection: () => ({dialect: 'postgres', query})};
}

export function mailMetadata(call) {
  function request(method, input) {
    const result = call('meta.' + method, input);
    if (result.failure) {
      const error = new Error('Mail database operation failed.');
      error.code = result.failure.code;
      error.constraint = result.failure.constraint;
      throw error;
    }
    return result;
  }

  function query(transaction = false) {
    function statement(operation, table) {
      const conditions = [];
      const order = [];
      let columns, limit, data, locations;
      const execute = () => request('query', {
        operation: locations ? 'contentLocations' : operation, table, transaction, columns, conditions, order, limit,
        ...(Array.isArray(data) ? { batch: data } : { data }),
      });
      const builder = {
        leftJoin(name, build) {
          if (!transaction || operation !== 'select' || table !== 'mailMessages' || name !== 'mailMessageImapLocations' || locations) {
            throw new Error('Unsupported mail join');
          }
          const refs = new Map([['accountId', 'accountId'], ['messageId', 'id']]);
          const join = { onRef(left, op, right) {
            const key = left.slice(name.length + 1);
            if (left !== name + '.' + key || op !== '=' || !refs.has(key) || right !== table + '.' + refs.get(key)) throw new Error('Unsupported mail location reference');
            refs.delete(key);
            return join;
          }};
          build(join);
          if (refs.size) throw new Error('Incomplete mail location join');
          locations = true;
          return builder;
        },
        select(selection) {
          columns = Array.isArray(selection) ? selection : [selection];
          return builder;
        },
        selectAll() {
          columns = undefined;
          return builder;
        },
        where(column, operator, value) {
          conditions.push({ column, operator, value });
          return builder;
        },
        orderBy(column, direction) {
          order.push({ column, direction });
          return builder;
        },
        limit(value) {
          limit = value;
          return builder;
        },
        set(row) {
          data = row;
          return builder;
        },
        values(row) {
          data = row;
          return builder;
        },
        async execute() {
          const result = execute();
          return operation === 'select' ? result.rows : result;
        },
        async executeTakeFirst() {
          if (limit === undefined) limit = 1;
          return execute().rows[0];
        },
        async pluck(column) {
          columns = [column];
          return execute().rows.map((row) => row[column]);
        },
      };
      return builder;
    }

    return {
      selectFrom: (table) => statement('select', table),
      insertInto: (table) => statement('insert', table),
      updateTable: (table) => statement('update', table),
      deleteFrom: (table) => statement('delete', table),
    };
  }

  async function transaction(callback) {
    request('begin', {});
    let result;
    try {
      result = await callback({ query: query(true) });
    } catch (error) {
      request('rollback', {});
      throw error;
    }
    request('commit', {});
    return result;
  }
  return {query, transaction, messages: {...messageQuery(call, query().updateTable), transaction}};
}
