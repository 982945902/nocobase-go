import { createServiceToken } from '@nocobase/service-provider';

export const databaseManagerToken = createServiceToken('@nocobase/db/manager');

function callHost(method, payload) {
  const result = __nocobaseHost(method, payload);
  if (Object.hasOwn(result, 'error')) throw new Error(result.error);
  return result.value;
}

function comparison(...args) {
  const [column, operator, value] = args;
  if (args.length !== 3 || typeof column !== 'string' || typeof operator !== 'string' || value === undefined) {
    throw new TypeError('A query comparison requires a column, operator, and value');
  }
  return { column, operator, value };
}

const expressionBuilder = Object.freeze(Object.assign(comparison, {
  or: (conditions) => ({ or: conditions }),
  and: (conditions) => ({ and: conditions }),
  fn: Object.freeze({ countAll: () => ({ as: (alias) => ({ count: alias }) }) }),
}));

const schedulerCount = Symbol('scheduler count');
const schedulerRef = Symbol('scheduler reference');
const schedulerExpressionBuilder = Object.freeze(Object.assign((...args) => {
  const [column, operator, value] = args;
  if (args.length === 3 && column?.[schedulerCount] && typeof operator === 'string' && value !== undefined) {
    return { count: true, operator, value };
  }
  if (args.length === 3 && typeof column === 'string' && typeof operator === 'string' && value?.[schedulerRef]) {
    return { column, operator, ref: value[schedulerRef] };
  }
  return comparison(...args);
}, expressionBuilder, {
  ref: (column) => ({ [schedulerRef]: column }),
  not: (condition) => ({ not: condition }),
  fn: Object.freeze({
    countAll: () => ({ [schedulerCount]: true, as: (alias) => ({ count: alias }) }),
  }),
}));

let schedulerDatabase = false;
let schedulerRead;

export function installSchedulerDatabase(read) {
  schedulerDatabase = true;
  schedulerRead = read;
}

function pageNumber(value) {
  if (!Number.isSafeInteger(value) || value < 0) throw new TypeError('Query bounds must be nonnegative safe integers');
  return value;
}

function queryBuilder(spec, executeQuery) {
  const extend = (fields) => queryBuilder({ ...spec, ...fields }, executeQuery);
  const execute = async () => executeQuery(spec);
  const isSchedulerQuery = schedulerDatabase && (
    spec.table === 'schedule_definitions' || spec.table === 'schedule_occurrences' ||
    spec.table === 'schedule_definitions as d' || spec.table === 'schedule_occurrences as o'
  );
  const builder = isSchedulerQuery ? schedulerExpressionBuilder : expressionBuilder;
  const where = (...args) => {
    const condition = args.length === 1 && typeof args[0] === 'function'
      ? args[0](builder)
      : comparison(...args);
    return extend({ where: [...(spec.where ?? []), condition] });
  };

  switch (spec.operation) {
    case 'select':
      return Object.freeze({
        select(columns) {
          if ((!isSchedulerQuery && spec.all) || spec.count) throw new Error('select cannot follow selectAll or countAll');
          if (typeof columns === 'function') columns = columns(builder);
          const items = Array.isArray(columns) ? columns : [columns];
          const counts = items.filter(item => typeof item?.count === 'string');
          if (counts.length) {
            if (counts.length !== 1 || !counts[0].count) throw new Error('Expected one count alias');
            const columns = [...(spec.columns ?? []), ...items.filter(item => item !== counts[0])];
            return extend({ count: counts[0].count, columns });
          }
          return extend({ columns: [...(spec.columns ?? []), ...items] });
        },
        selectAll(table) {
          if ((!isSchedulerQuery && spec.columns) || spec.count) throw new Error('selectAll cannot follow select or countAll');
          return isSchedulerQuery && table !== undefined ? extend({ allFrom: table }) : extend({ all: true });
        },
        ...(isSchedulerQuery && {
          innerJoin(table, left, right) {
            if (spec.join) throw new Error('Only one scheduler join is supported');
            return extend({ join: { table, left, right } });
          },
          having(callback) {
            if (spec.having || typeof callback !== 'function') throw new TypeError('Expected one scheduler having callback');
            return extend({ having: callback(builder) });
          },
          async pluck(column) {
            const { all, allFrom, count, ...rest } = spec;
            const rows = await executeQuery({ ...rest, columns: [column] });
            const key = column.split(' as ')[1] ?? column.split('.').at(-1);
            return rows.map(row => row[key]);
          },
        }),
        where,
        groupBy(columns) {
          return extend({ group: [...(spec.group ?? []), ...[columns].flat()] });
        },
        orderBy(column, direction = 'asc') {
          return extend({ order: [...(spec.order ?? []), { column, direction }] });
        },
        limit(limit) { return extend({ limit: pageNumber(limit) }); },
        offset(offset) { return extend({ offset: pageNumber(offset) }); },
        execute,
        async executeTakeFirst() { return (await extend({ limit: spec.limit === 0 ? 0 : 1 }).execute())[0]; },
      });
    case 'insert':
      return Object.freeze({ values: (values) => extend({ values }), execute });
    case 'update':
      return Object.freeze({ set: (values) => extend({ values }), where, execute });
    case 'delete':
      return Object.freeze({ where, allowAllRows: () => extend({ allowAllRows: true }), execute });
    default:
      throw new Error('Unsupported query operation');
  }
}

export function queryInterface(execute) {
  return Object.freeze({
    selectFrom: (table) => queryBuilder({ operation: 'select', table }, execute),
    insertInto: (table) => queryBuilder({ operation: 'insert', table }, execute),
    updateTable: (table) => queryBuilder({ operation: 'update', table }, execute),
    deleteFrom: (table) => queryBuilder({ operation: 'delete', table }, execute),
  });
}
const defaultConnectionName = 'default';
const connection = Object.freeze({
  name: defaultConnectionName,
  repository: table => directRepository(table),
  query: queryInterface(spec => schedulerRead?.(spec) ?? callHost('tsquery.execute', spec)),
  transaction: callback => runTransaction(callback),
  afterCommit: runAfterCommitNow,
  afterRollback() {},
});

const transactionConnections = new WeakMap();

export function transactionHandle(connection) {
  if (!isTransactionConnection(connection)) throw new Error('The database transaction is no longer active');
  return transactionConnections.get(connection);
}

export function isTransactionConnection(connection) {
  return transactionConnections.has(connection);
}

export function releaseTransactionConnection(connection) {
  transactionConnections.delete(connection);
}

function mutationValues(values) {
  if (values == null) return { values };
  const literals = [];
  const increments = [];
  for (const [column, value] of Object.entries(values)) {
    if (typeof value !== 'function') {
      literals.push([column, value]);
      continue;
    }
    const expressions = new WeakMap();
    const expression = value(Object.freeze({
      increment(amount) {
        if (typeof amount !== 'number' || !Number.isFinite(amount)) {
          throw new TypeError('A repository increment requires a finite number');
        }
        const token = Object.freeze({});
        expressions.set(token, amount);
        return token;
      },
    }));
    if (!expressions.has(expression)) throw new TypeError('Expected a repository increment');
    increments.push([column, expressions.get(expression)]);
  }
  return { values: Object.fromEntries(literals), increments: Object.fromEntries(increments) };
}

export function transactionConnection() {
  return transactionScope();
}

function transactionScope(state) {
  const transaction = state?.transaction ?? '';
  function assertActive() {
    if (!isTransactionConnection(scope)) throw new Error('The database transaction is no longer active');
  }
  const client = Object.freeze({ isTransaction: true, isCompleted: () => !isTransactionConnection(scope) });
  let nested = Promise.resolve();
  const scope = Object.freeze({
    name: defaultConnectionName,
    client: async () => client,
    // Borrowed connections finish in the caller and cannot own completion hooks.
    ...(state && {
      afterCommit(callback) {
        assertActive();
        assertTransactionCallback(callback);
        state.commit.push(callback);
      },
      afterRollback(callback) {
        assertActive();
        assertTransactionCallback(callback);
        state.rollback.push(callback);
      },
      transaction(callback) {
        assertActive();
        assertTransactionCallback(callback);
        const result = nested.then(() => {
          assertActive();
          return runTransaction(callback, state);
        });
        nested = result.then(() => {}, () => {});
        return result;
      },
    }),
    ...(workflowDatabase ? {} : { query: queryInterface(spec => {
      assertActive();
      return callHost('tsquery.transactionQuery', { transaction, input: spec });
    }) }),
    repository(table) {
      assertActive();
      return directRepository(table, assertActive, transaction);
    },
  });
  transactionConnections.set(scope, transaction);
  return scope;
}

export class RepositoryError extends Error {
  constructor(problem) {
    super(problem.message);
    this.code = problem.reason;
    this.problem = problem;
  }
}

let builders;
let policyDatabase = false;
export function installRepositoryInput(input) {
  builders = input;
}

export function installPolicyDatabase() {
  policyDatabase = true;
}

function policyRepository(table, policy) {
  async function execute(action, options = {}) {
    const input = { ...options };
    if (input.filter !== undefined) input.filter = builders.buildFilter(input.filter);
    if (input.select !== undefined) input.select = builders.buildSelect(input.select);
    if (input.sort !== undefined) input.sort = builders.buildSort(input.sort);
    const response = callHost('repository.execute', { table, policy, action, input });
    if (response.problem) throw new RepositoryError(response.problem);
    return response.value;
  }
  return Object.freeze({
    findMany: options => execute('findMany', options),
    findOne: options => execute('findOne', options),
    count: options => execute('count', options),
    exists: options => execute('exists', options),
    aggregate: options => execute('aggregate', options),
    groupBy: options => execute('groupBy', options),
    createOne: options => execute('createOne', options),
    updateOne: options => execute('updateOne', options),
    deleteOne: options => execute('deleteOne', options),
  });
}

function directRepository(table, assertActive, transaction) {
  async function execute(operation, options = {}) {
    assertActive?.();
    const input = { ...options };
    if (typeof input.filter === 'function') input.filter = builders.buildFilter(input.filter);
    if (input.sort !== undefined && builders) input.sort = builders.buildSort(input.sort);
    if (input.select !== undefined && builders) input.select = builders.buildSelect(input.select);
    input.operation = operation;
    input.table = table;
    if (workflowDatabase) input.inTransaction = transaction !== undefined;
    try {
      return callHost(workflowDatabase ? 'workflow.repository' : 'tsquery.repository', { transaction, input });
    } catch (error) {
      const state = /\(SQLSTATE ([0-9A-Z]{5})\)$/.exec(error.message);
      if (state) error.code = state[1];
      throw error;
    }
  }
  function update(operation, { values, ...options }) {
    assertActive?.();
    return execute(operation, { ...options, ...mutationValues(values) });
  }
  return Object.freeze({
    findMany: options => execute('findMany', options),
    async findOne(options) { return (await execute('findOne', options)) ?? undefined; },
    count: options => execute('count', options),
    exists: options => execute('exists', options),
    createOne: options => execute('createOne', options),
    updateOne: options => update('updateOne', options),
    updateMany: options => update('updateMany', options),
    deleteOne: options => execute('deleteOne', options),
    deleteMany: options => execute('deleteMany', options),
    upsertOne({ update, ...options }) {
      assertActive?.();
      const { values, increments } = mutationValues(update);
      return execute('upsertOne', { ...options, update: values, increments });
    },
  });
}

let workflowDatabase = false;

export function installWorkflowDatabase() {
  workflowDatabase = true;
}

function assertDefaultConnection(name) {
  if (name !== undefined && name !== defaultConnectionName) {
    throw new Error('Only the default database connection is supported');
  }
}

function assertTransactionCallback(callback) {
  if (typeof callback !== 'function') throw new TypeError('A transaction requires a callback');
}

async function runTransaction(callback, parent) {
  assertTransactionCallback(callback);
  const prefix = workflowDatabase ? 'workflow.' : 'tsquery.';
  const transaction = parent ? parent.transaction : callHost(prefix + 'begin', {});
  const handle = { transaction };
  if (parent) callHost(prefix + 'savepoint', handle);
  const state = { transaction, commit: [], rollback: [] };
  const scope = transactionScope(state);
  let value;
  try {
    value = await callback(scope);
    callHost(prefix + (parent ? 'release' : 'commit'), handle);
  } catch (error) {
    const action = workflowDatabase ? (parent ? 'rollback' : 'abort') : (parent ? 'rollbackSavepoint' : 'rollback');
    try {
      callHost(prefix + action, handle);
    } catch {
      // Preserve the failure that caused the rollback.
    }
    releaseTransactionConnection(scope);
    for (const fn of state.rollback) await runCallback(fn, 'afterRollback', error);
    throw error;
  }
  releaseTransactionConnection(scope);
  if (parent) {
    parent.commit.push(...state.commit);
    parent.rollback.push(...state.rollback);
  } else {
    for (const fn of state.commit) await runCallback(fn, 'afterCommit');
  }
  return value;
}

async function runCallback(callback, phase, error) {
  try {
    if (phase === 'afterRollback') await callback(error);
    else await callback();
  } catch (cause) {
    console.error(`Transaction ${phase} callback failed`, cause);
  }
}

function runAfterCommitNow(callback) {
  assertTransactionCallback(callback);
  void runCallback(callback, 'afterCommit');
}

const workflowConnection = Object.freeze({
  name: defaultConnectionName,
  client: async () => null,
  repository: table => directRepository(table),
  afterCommit: runAfterCommitNow,
  afterRollback() {},
  transaction: callback => runTransaction(callback),
});

export const databaseManager = Object.freeze({
  query(name) {
    assertDefaultConnection(name);
    return connection.query;
  },
  repository(table, name) {
    assertDefaultConnection(name);
    const repository = policyDatabase && !workflowDatabase ? policyRepository(table) : directRepository(table);
    return Object.freeze({ ...repository, withPolicy: policy => policyRepository(table, policy) });
  },
  connection(...args) {
    assertDefaultConnection(args[0]);
    if (args.length > 1) throw new Error('Only the default database connection is supported');
    return workflowDatabase ? workflowConnection : connection;
  },
  async transaction(callback, name) {
    assertDefaultConnection(name);
    return runTransaction(callback);
  },
});
