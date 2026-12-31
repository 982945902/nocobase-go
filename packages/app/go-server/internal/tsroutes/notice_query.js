const expressionNode = Symbol('NocoBaseQueryExpressionNode');

function expression(node) {
  return { [expressionNode]: node };
}

function getExpression(input, eb) {
  const value = typeof input === 'function' ? input(eb) : input;
  const node = value?.[expressionNode];
  if (!node) throw new Error('Invalid notification query expression.');
  return node;
}

function comparison(lhs, op, rhs) {
  return {
    type: 'binary',
    lhs: { type: 'ref', reference: lhs },
    op: op.trim().toLowerCase(),
    rhs,
  };
}

const list = (value) => Array.isArray(value) ? value : [value];

function expressionBuilder() {
  const eb = (lhs, op, value) => expression(
    comparison(lhs, op, { type: 'value', value }),
  );
  const group = (type, items) => expression({
    type,
    expressions: items.map((item) => getExpression(item, eb)),
  });
  eb.eb = eb;
  eb.and = (items) => group('and', items);
  eb.or = (items) => group('or', items);
  eb.fn = {
    countAll: () => ({
      as: (alias) => expression({
        type: 'aliasedExpression',
        alias,
        expression: { type: 'aggregate', fn: 'countAll', distinct: false },
      }),
    }),
  };
  return eb;
}

export function notificationQuery(call) {
  const eb = expressionBuilder();

  function builder(state) {
    const patch = (part) => builder({ ...state, ...part });
    const append = (key, ...items) => patch({ [key]: [...(state[key] ?? []), ...items] });
    const where = (...args) => append(
      'where',
      args.length === 1 ? getExpression(args[0], eb) : getExpression(eb(...args), eb),
    );
    const execute = async () => call('query', state);

    if (state.operation === 'insert') {
      return { values: (data) => patch({ values: list(data) }), execute };
    }
    if (state.operation === 'update') {
      return { set: (data) => patch({ set: data }), where, execute };
    }
    return {
      selectAll: () => append('selections', { type: 'all' }),
      select: (input) => {
        const selections = list(typeof input === 'function' ? input(eb) : input);
        return append('selections', ...selections.map((item) => ({
          type: 'selection',
          selection: typeof item === 'string' ? item : getExpression(item, eb),
        })));
      },
      where,
      innerJoin: (table, left, right) => append('joins', {
        type: 'inner',
        table,
        conditions: [comparison(left, '=', { type: 'ref', reference: right })],
      }),
      groupBy: (columns) => append('groupBy', ...list(columns)),
      orderBy: (column, direction = 'asc') => append('orderBy', { column, direction }),
      limit: (limit) => patch({ limit }),
      offset: (offset) => patch({ offset }),
      execute,
      executeTakeFirst: async () => call('query', { ...state, limit: 1 })[0],
    };
  }

  return {
    selectFrom: (table) => builder({ operation: 'select', table }),
    insertInto: (table) => builder({ operation: 'insert', table }),
    updateTable: (table) => builder({ operation: 'update', table }),
  };
}
