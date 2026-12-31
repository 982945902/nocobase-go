export function userRoles(call, connection) {
  const notifyAssignmentsChanged = async (subject) => {
    call('notify', subject);
  };
  const reads = {
    async list() {
      return call('roles.list', {});
    },
    async get(key) {
      return call('roles.get', { key }) ?? undefined;
    },
    protection(key) {
      return call('roles.protection', { key }) ?? undefined;
    },
    async listAssignments(key) {
      return call('roles.listAssignments', { key });
    },
    async getEffective(input) {
      return call('roles.getEffective', input);
    },
  };
  const transaction = Object.freeze({
    ...reads,
    async replaceSubjectAssignments(input) {
      return call('roles.replaceSubjectAssignments', input);
    },
    async assertSubjectRemovable(subject) {
      call('roles.assertSubjectRemovable', { subject });
    },
    async notifyAssignmentsChanged(subject) {
      connection.afterCommit(() => notifyAssignmentsChanged(subject));
    },
  });
  return Object.freeze({
    ...reads,
    notifyAssignmentsChanged,
    withTransaction(db) {
      if (db !== connection) throw new TypeError('Invalid Users role transaction');
      return transaction;
    },
  });
}

function expectRoleQuery(actual, expected) {
  if (actual.length !== expected.length || expected.some((value, index) => actual[index] !== value)) {
    throw new TypeError('Unsupported Users role query');
  }
}

export function userRolesQuery(call) {
  return Object.freeze({
    selectFrom(table) {
      expectRoleQuery([table], ['user']);
      return {
        select(column) {
          expectRoleQuery([column], ['id']);
          return {
            where(column, operator, ids) {
              expectRoleQuery([column, operator], ['id', 'in']);
              if (!Array.isArray(ids)) throw new TypeError('Invalid Users role projection IDs');
              return {
                where(...condition) {
                  expectRoleQuery(condition, ['deletedAt', 'is', null]);
                  return {
                    async execute() {
                      return call('roles.liveUserIds', { ids });
                    },
                  };
                },
              };
            },
          };
        },
      };
    },
    deleteFrom(table) {
      expectRoleQuery([table], ['authorizationPermissionSetAssignments']);
      return {
        where(...condition) {
          expectRoleQuery(condition, ['subjectType', '=', 'user']);
          return {
            where(column, operator, id) {
              expectRoleQuery([column, operator], ['subjectId', '=']);
              return {
                async execute() {
                  return call('roles.deleteUserAssignments', { subject: { type: 'user', id } });
                },
              };
            },
          };
        },
      };
    },
  });
}
