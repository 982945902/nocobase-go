function personKind(kind) {
  if (kind !== undefined && kind !== 'person') {
    throw new TypeError('Users only administers person accounts');
  }
}

function account(row) {
  if (!row) return undefined;
  delete row.roleScopes;
  row.disabledAt = row.disabledAt === null ? null : new Date(row.disabledAt);
  row.createdAt = new Date(row.createdAt);
  row.updatedAt = new Date(row.updatedAt);
  return row;
}

function positiveInteger(value) {
  return Number.isSafeInteger(value) && value > 0 ? value : undefined;
}

export function userAccounts(call, connection, policyKey) {
  const users = {
    withConnection(candidate) {
      if (candidate !== connection) throw new Error('Unexpected Users connection');
      return users;
    },
    async list(input = {}, policy) {
      personKind(input.kind);
      const { search, status, userIds, sort, order } = input;
      const page = call('accounts.list', {
        page: positiveInteger(input.page),
        pageSize: positiveInteger(input.pageSize),
        search, status, userIds, sort, order,
        policy: policyKey(policy),
      });
      return { ...page, items: page.items.map(account) };
    },
    async get(userId, policy, kind) {
      personKind(kind);
      return account(call('accounts.get', { userId, policy: policyKey(policy) }));
    },
    async passwordPolicy() {
      return call('accounts.passwordPolicy', {});
    },
    async create({ name, username, email }) {
      return account(call('accounts.create', { name, username, email }));
    },
    async update(userId, { name, username, email }) {
      return account(call('accounts.update', { userId, profile: { name, username, email } }));
    },
    async disable(userId, kind) {
      personKind(kind);
      return account(call('accounts.disable', { userId }));
    },
    async enable(userId, kind) {
      personKind(kind);
      return account(call('accounts.enable', { userId }));
    },
    async revokeSessions(userId, kind) {
      personKind(kind);
      call('accounts.revokeSessions', { userId });
    },
    async resetPassword(userId) {
      call('accounts.resetPassword', { userId });
    },
    async remove(userId, actorId) {
      call('accounts.remove', { userId, actorId });
    },
  };
  return users;
}

const targetFilter = {
  and: filters => filters,
  string: field => ({ eq: value => ({ field, operation: 'eq', value }) }),
  date: field => ({ empty: () => ({ field, operation: 'empty' }) }),
};

export function userRepository(call, policyKey) {
  return {
    withPolicy(policy) {
      const key = policyKey(policy);
      return {
        async findOne({ filter }) {
          const terms = filter(targetFilter);
          const id = terms.find(term => term.field === 'id' && term.operation === 'eq')?.value;
          if (terms.length !== 3 || typeof id !== 'string' ||
              !terms.some(term => term.field === 'kind' && term.operation === 'eq' && term.value === 'person') ||
              !terms.some(term => term.field === 'deletedAt' && term.operation === 'empty')) {
            throw new Error('Unexpected Users target filter');
          }
          return call('accounts.exists', { userId: id, policy: key }) ?? undefined;
        },
      };
    },
  };
}
