import { createServiceToken } from '@nocobase/service-provider';
import { installOrganization, protectedRuleGuard } from 'nocobase-tsroutes:bridge';

export const userAdministrationServiceToken = createServiceToken('organization.users');
export const setPrimaryDepartmentToken = createServiceToken('organization.primary');
export const beforeUserRemovalToken = createServiceToken('organization.beforeRemoval');
const scopes = new Map();
const pending = new Map();
let subject, output, authentication, authorization;

function call(method, input = {}) {
  const result = __nocobaseHost('organization.' + method, input);
  if (Object.hasOwn(result, 'error')) throw new Error('Organization operation failed: ' + method);
  return result.value;
}

// Authentication and authorization context are established by the Go route guard.
export function every(auth, authz, requirePermission) {
  if (auth !== authentication || authz !== authorization || typeof requirePermission !== 'function') throw Error('Invalid organization route guard');
  return protectedRuleGuard(requirePermission);
}

export function lockOrganization(session) {
  if (session !== connection) throw Error('Invalid organization connection');
  const id = call('lock');
  return new Promise((resolve, reject) => pending.set(id, { output: output(), resolve, reject }));
}

function resume({ id, failed }) {
  const item = pending.get(id);
  if (!item) throw Error('Expired organization lock');
  pending.delete(id);
  if (failed) item.reject(new Error('Organization transaction aborted'));
  else item.resolve();
  return item.output;
}

const query = {
  selectFrom(table) {
    return { select(columns) { return { where(field, op, value) {
      if (op !== '=') throw Error('Unsupported organization predicate');
      if (table === 'organizationRevision' && columns === 'revision' && field === 'id' && value === 1) {
        return { async execute() { return [{ revision: call('revision') }]; } };
      }
      if (table === 'organizationAssignments' && Array.isArray(columns) && field === 'status' && value === 'active') {
        return { async execute() { return call('load', { table, activeOnly: true }); } };
      }
      throw Error('Unknown organization lookup');
    } }; } };
  },
  insertInto(table) {
    return { values(rows) { return { async execute() { call('create', { table, rows }); return { insertedCount: rows.length }; } }; } };
  },
  updateTable(table) {
    return { set({ revision }) { return { where(field, op, id) {
      if (table !== 'organizationRevision' || field !== 'id' || op !== '=' || id !== 1) throw Error('Invalid revision update');
      return { async execute() { call('bump', { revision }); return { updatedCount: 1 }; } };
    } }; } };
  },
};

const connection = {
  dialect: 'postgres', query,
  repository(table) {
    return {
      async findMany() { return call('load', { table }); },
      async deleteOne({ filter: { id } }) { call('delete', { table, id }); },
      async updateOne({ filter: { id }, values }) { call('update', { table, id, values }); },
    };
  },
  async transaction(run) {
    call('begin');
    const value = await run(connection);
    call('complete');
    return value;
  },
};
const people = {
  withConnection(session) {
    if (session !== connection) throw Error('Invalid user directory connection');
    return this;
  },
  async findPeopleByIds(userIds) { return call('findPeopleByIds', { userIds }); },
  async listPeople(options) { return call('listPeople', options); },
  async countPeople(options) { return call('countPeople', options); },
  async list(options) { return call('list', options); },
};

installOrganization({
  database: { connection: () => connection },
  register(container, active, auth, authz) {
    output = active;
    authentication = auth;
    authorization = authz;
    container.instance(userAdministrationServiceToken, people);
    container.instance(setPrimaryDepartmentToken, async (session, ids, departmentId) => {
      if (session !== connection) throw Error('Invalid projection connection');
      call('primary', { ids, departmentId });
    });
  },
  authorization(base) {
    return {
      ...base,
      recordAccess: { define(scope) {
        if (!['organization.myDepartments', 'organization.myDepartmentsAndBelow'].includes(scope.key) || scopes.has(scope.key)) throw Error('Invalid organization scope');
        scopes.set(scope.key, scope);
      } },
      subjects: { add(key, entry) {
        if (key !== 'organization.department' || subject) throw Error('Unexpected organization subject');
        subject = entry;
        return () => { subject = undefined; };
      } },
      permissionSets: { withTransaction(session) {
        if (session !== connection) throw Error('Invalid notification connection');
        return { async notifyAssignmentsChanged(change) { call('notify', change); } };
      } },
    };
  },
  async resolve({ key, id }) {
    const principal = { type: 'user', id };
    if (key === 'organization.department') return subject.resolveFor(principal);
    const filter = await scopes.get(key).resolve({ principal });
    if (filter === false) return [];
    if (filter.kind !== 'group' || filter.items.length !== 2) throw Error('Invalid organization data scope');
    const [owner, departments] = filter.items;
    if (filter.logic !== 'or' || owner.path[0] !== 'ownerId' || owner.operator !== '$eq' || owner.value !== id ||
        departments.path[0] !== 'departmentId' || departments.operator !== '$in') throw Error('Invalid organization data scope');
    return departments.value;
  },
  resume,
});
