import { uiPlugin } from './ui.js';
import { DatabaseAuthorizationService } from './database/api.js';
import { writePolicyProblems } from 'nocobase-tsroutes:writable-fields';

export function startupAuthorization(access, snapshot) {
  const { ui } = uiPlugin().authorizationApi;
  const database = new DatabaseAuthorizationService();
  for (const { headings, placements, collections } of snapshot.declarations ?? []) {
    for (const section of headings?.sections ?? []) ui.sections.add(section);
    for (const group of headings?.groups ?? []) ui.groups.add(group);
    for (const { resource, placement } of placements) ui.place(resource, placement);
    for (const collection of collections) database.collections.add(collection);
  }
  const collections = new Map(Object.entries(snapshot.collections ?? {}));
  database.attach({ writePolicyProblems(name, policy) {
    const target = collections.get(name);
    if (target) return writePolicyProblems(collections, target, policy);
  } });
  const types = new Map();
  for (const definition of snapshot.actions) {
    const { type, id } = definition.resource;
    if (!types.has(type)) types.set(type, new Map());
    const items = types.get(type);
    if (!items.has(id)) items.set(id, { id, actions: new Map() });
    items.get(id).actions.set(definition.action, definition);
  }
  const resourceTypes = new Map(Array.from(types, ([type, items]) => [type, {
    type, items: { has: id => items.has(id), list: () => Array.from(items.values()) },
  }]));
  resourceTypes.list = () => Array.from(resourceTypes.values());
  const invalid = new WeakMap();
  for (const issue of snapshot.problems ?? []) {
    const grant = snapshot.sets[issue.set].grants[issue.grant];
    if (!invalid.has(grant.resource)) invalid.set(grant.resource, new Map());
    invalid.get(grant.resource).set(grant.actions[issue.action].action, issue);
  }
  function registry(type) {
    const items = types.get(type);
    return {
      getAction: (id, name) => items?.get(id)?.actions.get(name),
      explainGrant: ({ resource, action }) => invalid.get(resource)?.get(action),
      validate() {
        const problems = [];
        for (const { id, actions } of items?.values() ?? []) {
          for (const { action, requires } of actions.values()) {
            for (const name of requires ?? []) {
              if (!actions.has(name)) problems.push(type + ':' + id + '.' + action + ' requires unknown action ' + name);
            }
          }
        }
        return problems;
      },
    };
  }
  return { ...access, ui, database, resourceTypes, resources: registry('resource'), compositeResources: registry('composite'),
    permissionSets: { ...access.permissionSets, list: () => snapshot.sets } };
}
