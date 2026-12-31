const preferenceTable = 'userPreferences';

function preferenceFilter(filters, field, operator) {
  const condition = filters.get(field);
  if (condition?.operator !== operator) {
    throw new Error(`Unsupported preference filter on ${field}`);
  }
  return condition.value;
}

function preferenceWhere(builder, filters) {
  return Object.assign(builder, {
    where(field, operator, value) {
      if (filters.has(field)) throw new Error(`Duplicate preference filter on ${field}`);
      filters.set(field, { operator, value });
      return builder;
    },
  });
}

export function preferenceQuery(call) {
  return {
    lockOwner(userId) {
      return call('preferences.lockOwner', { userId });
    },
    stageVisitor(userId, entries) {
      if (!entries.length) return entries;
      const keys = call('preferences.stageVisitor', { userId, entries });
      if (!keys?.length) return entries;
      const isolated = new Set(keys);
      return entries.filter(([key]) => !isolated.has(key));
    },
    selectFrom(table) {
      const filters = new Map();
      let selection;
      function execute() {
        if (table === 'user' && selection === 'id' && filters.size === 2 && preferenceFilter(filters, 'deletedAt', 'is') === null) {
          const userId = preferenceFilter(filters, 'id', '=');
          const owner = call('preferences.owner', { userId });
          return owner ? [owner] : [];
        }
        if (table !== preferenceTable) throw new Error(`Unsupported preference table ${table}`);
        if (filters.size === 1 && (selection === 'key,value' || selection === 'key,id,createdAt')) {
          const userId = preferenceFilter(filters, 'userId', '=');
          const projection = selection === 'key,value' ? 'list' : 'held';
          return call('preferences.load', { userId, projection });
        }
        if (filters.size === 2 && selection === 'key,value') {
          const userId = preferenceFilter(filters, 'userId', '=');
          const key = preferenceFilter(filters, 'key', '=');
          const row = call('preferences.load', { userId, key, projection: 'value' });
          return row ? [row] : [];
        }
        if (filters.size === 2 && selection === 'userId,value') {
          const userIds = preferenceFilter(filters, 'userId', 'in');
          const key = preferenceFilter(filters, 'key', '=');
          // Locale reads are limited to the verified account by the host.
          const userId = userIds.length === 1 ? userIds[0] : '';
          const row = call('preferences.load', { userId, key, projection: 'locale' });
          return row ? [row] : [];
        }
        throw new Error(`Unsupported preference selection ${selection}`);
      }
      const builder = {
        select(columns) {
          selection = Array.isArray(columns) ? columns.join(',') : columns;
          return builder;
        },
        orderBy(field, order) {
          if (field !== 'key' || order !== 'asc') throw new Error('Unsupported preference ordering');
          return builder;
        },
        execute,
        executeTakeFirst() {
          return execute()[0];
        },
      };
      return preferenceWhere(builder, filters);
    },
    updateTable(table) {
      if (table !== preferenceTable) throw new Error(`Unsupported preference table ${table}`);
      const filters = new Map();
      let values;
      const builder = {
        set(input) {
          values = input;
          return builder;
        },
        execute() {
          if (filters.size !== 2) throw new Error('Unsupported preference update');
          const userId = preferenceFilter(filters, 'userId', '=');
          const key = preferenceFilter(filters, 'key', '=');
          return call('preferences.update', { userId, key, value: values.value, updatedAt: values.updatedAt });
        },
      };
      return preferenceWhere(builder, filters);
    },
    insertInto(table) {
      if (table !== preferenceTable) throw new Error(`Unsupported preference table ${table}`);
      return {
        values(rows) {
          return {
            execute() {
              return call('preferences.insert', { userId: rows[0].userId, rows });
            },
          };
        },
      };
    },
    deleteFrom(table) {
      if (table !== preferenceTable) throw new Error(`Unsupported preference table ${table}`);
      const filters = new Map();
      return preferenceWhere({
        execute() {
          const userId = preferenceFilter(filters, 'userId', '=');
          if (filters.size === 1) return call('preferences.remove', { userId });
          if (filters.size !== 2) throw new Error('Unsupported preference deletion');
          const keys = filters.get('key')?.operator === '='
            ? [preferenceFilter(filters, 'key', '=')]
            : preferenceFilter(filters, 'key', 'in');
          return call('preferences.remove', { userId, keys });
        },
      }, filters);
    },
  };
}
