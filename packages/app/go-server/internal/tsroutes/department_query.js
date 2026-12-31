const dates = ['createdAt', 'updatedAt', 'deletedAt', 'startedAt', 'endedAt', 'disabledAt'];

function comparison(column, operator, value) {
  return { column, operator, value };
}

function count(column, distinct = false) {
  return {
    as: (alias) => ({ column, count: true, distinct, alias }),
    distinct: () => count(column, true),
  };
}

function selection(item) {
  if (typeof item !== 'string') return item;
  const [column, alias, extra] = item.split(' as ');
  if (extra !== undefined) throw new TypeError('Invalid department selection');
  return { column, alias };
}

function bound(value) {
  if (!Number.isSafeInteger(value) || value < 0) {
    throw new TypeError('Expected a nonnegative query bound');
  }
  return value;
}

export function departmentQuery(call) {
  const subqueries = new WeakMap();
  const expression = Object.freeze(Object.assign((...args) => comparison(...args), {
    or: (or) => ({ or }),
    exists(query) {
      const exists = subqueries.get(query);
      if (!exists) throw new TypeError('Expected a department subquery');
      return { exists };
    },
    selectFrom: (table) => builder({ operation: 'select', table }, true),
    fn: Object.freeze({ countAll: () => count('*'), count }),
  }));

  function builder(spec, subquery = false) {
    const extend = (fields) => builder({ ...spec, ...fields }, subquery);
    const where = (column, operator, value) => extend({
      where: [...(spec.where ?? []), typeof column === 'function'
        ? column(expression)
        : comparison(column, operator, value)],
    });
    const execute = async () => {
      const result = call('query', spec);
      if (spec.operation === 'select') {
        for (const row of result) {
          for (const key of dates) {
            if (typeof row[key] === 'string') row[key] = new Date(row[key]);
          }
        }
      }
      return result;
    };
    if (spec.operation === 'insert') {
      return Object.freeze({
        values: (rows) => extend({ rows: Array.isArray(rows) ? rows : [rows] }),
        execute,
      });
    }
    if (spec.operation === 'update') {
      return Object.freeze({ set: (values) => extend({ rows: [values] }), where, execute });
    }
    if (spec.operation === 'delete') return Object.freeze({ where, execute });

    const join = (kind, table, left, right) => extend({
      joins: [...(spec.joins ?? []), { kind, table, left, right }],
    });
    const select = Object.freeze({
      select(items) {
        const values = typeof items === 'function' ? items(expression) : items;
        const columns = (Array.isArray(values) ? values : [values]).map(selection);
        return extend({ columns: [...(spec.columns ?? []), ...columns] });
      },
      where,
      whereRef: (column, operator, ref) => extend({
        where: [...(spec.where ?? []), { column, operator, ref }],
      }),
      ...(subquery ? {} : {
        selectAll: () => extend({ all: true }),
        innerJoin: (table, left, right) => join('inner', table, left, right),
        leftJoin: (table, left, right) => join('left', table, left, right),
        distinct: () => extend({ distinct: true }),
        groupBy: (column) => extend({ group: column }),
        orderBy: (column, direction = 'asc') => extend({
          order: [...(spec.order ?? []), { column, direction }],
        }),
        limit: (limit) => extend({ limit: bound(limit) }),
        offset: (offset) => extend({ offset: bound(offset) }),
        execute,
        async executeTakeFirst() {
          const rows = await extend({ limit: spec.limit === 0 ? 0 : 1 }).execute();
          return rows[0];
        },
        async exists() {
          const { all, columns, ...rest } = spec;
          const rows = await builder({ ...rest, columns: [{ column: 'id' }], limit: 1 }).execute();
          return rows.length > 0;
        },
        async pluck(item) {
          const { all, columns, ...rest } = spec;
          const column = selection(item);
          const key = column.alias ?? column.column.split('.').at(-1);
          const rows = await builder({ ...rest, columns: [column] }).execute();
          return rows.map((row) => row[key]);
        },
      }),
    });
    if (subquery) subqueries.set(select, spec);
    return select;
  }

  const query = Object.freeze({
    selectFrom: (table) => builder({ operation: 'select', table }),
    insertInto: (table) => builder({ operation: 'insert', table }),
    updateTable: (table) => builder({ operation: 'update', table }),
    deleteFrom: (table) => builder({ operation: 'delete', table }),
  });
  return {
    query,
    repository(table) {
      if (table !== 'departments' && table !== 'departmentJobTitles') {
        throw new Error('Unsupported department repository');
      }
      return Object.freeze({
        findMany(...args) {
          if (args.length) throw new TypeError('Department findMany takes no options');
          return query.selectFrom(table).selectAll().orderBy('id').execute();
        },
      });
    },
  };
}
