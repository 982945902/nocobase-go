import { userAdministrationServiceToken } from '@nocobase/app-plugin-authentication';
import {
  createUserRoleScopeRegistry,
  createUserScopeService,
  UserScopeError,
  userScopeServiceToken,
} from '@nocobase/app-plugin-users/server';
import { databaseManagerToken } from '@nocobase/db';

const noIDs = Object.freeze([]);

export function departmentPeople(container) {
  return createUserScopeService({
    get database() {
      return container.resolve(databaseManagerToken);
    },
    get users() {
      return container.resolve(userAdministrationServiceToken);
    },
    roleScopes: createUserRoleScopeRegistry(),
  });
}

export function departmentDirectory(container, queriesToken) {
  return async function (input) {
    const queries = container.resolve(queriesToken);
    const ids = input.ids ?? noIDs;
    switch (input.method) {
      case 'departmentsById':
        return queries.departmentsById(ids);
      case 'departmentsOf':
        return queries.departmentsOf(ids);
      case 'membersOf':
        return queries.membersOf(ids, {
          includeDescendants: input.includeDescendants,
        });
      case 'leadersOf':
        return queries.leadersOf(ids);
      case 'superiorsOf': {
        const { userId, levels, type } = input;
        const groups = await queries.superiorsOf([userId], { levels, type });
        return groups[userId];
      }
      case 'resolveCondition': {
        const people = container.resolve(userScopeServiceToken);
        try {
          const { conditions } = await people.explain([input.condition], {
            subjectId: input.subjectId,
            policy: { read: true, create: false, update: false, delete: false },
          });
          return conditions[0];
        } catch (error) {
          if (!(error instanceof UserScopeError)) throw error;
          const { code, field, message } = error;
          return { problem: { code, field, message } };
        }
      }
      default:
        throw new Error('Unknown department directory method');
    }
  };
}
