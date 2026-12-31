import { json } from 'zod';
import { $ZodRegistry, globalRegistry, toJSONSchema } from 'zod/v4/core';
import { schemaHash } from 'nocobase-tsroutes:schema-hash';

// Keep the Zod conversion equivalent to app-server/src/router/openapi/schema.ts.
const componentsPrefix = '#/components/schemas/';
const generatedDefinitionName = /^__schema\d+$/;
const componentName = /^[A-Za-z0-9._-]+$/;
const jsonValueName = 'JsonValue';
const encodePointer = (name) => name.replaceAll('~', '~0').replaceAll('/', '~1');
const decodePointer = (name) => name.replaceAll('~1', '/').replaceAll('~0', '~');
const componentRef = (name) => componentsPrefix + encodePointer(name);

class ApiMetadataRegistry extends $ZodRegistry {
  claims = new Map();
  cache = new WeakMap();

  get(schema) {
    if (this.cache.has(schema)) return this.cache.get(schema);
    const meta = this.resolve(schema);
    this.cache.set(schema, meta);
    return meta;
  }

  resolve(schema) {
    const meta = globalRegistry.get(schema);
    if (!meta) return undefined;
    const { ref, ...rest } = meta;
    const bare = Object.keys(rest).length > 0 ? rest : undefined;
    if (typeof ref !== 'string' || rest.id !== undefined) return bare;
    const parent = schema._zod.parent;
    // A metadata-only copy keeps its own description but shares the parent's reference.
    if (parent && globalRegistry.get(parent)?.ref === ref) return bare;
    // Only the first schema to claim a name in this conversion is extracted under that name.
    const owner = this.claims.get(ref);
    if (owner && owner !== schema) return bare;
    this.claims.set(ref, schema);
    return { ...rest, id: ref };
  }
}

function zodJsonSchema(schema, direction) {
  return toJSONSchema(schema, {
    target: 'draft-2020-12', io: direction, unrepresentable: 'any', cycles: 'ref', reused: 'inline',
    metadata: new ApiMetadataRegistry(),
    override: ({ zodSchema, jsonSchema }) => {
      const def = zodSchema._zod.def;
      if (def.type === 'date') {
        jsonSchema.type = 'string';
        jsonSchema.format = 'date-time';
      }
      if (direction === 'output' && def.type === 'object' && def.catchall === undefined && jsonSchema.additionalProperties === false) {
        delete jsonSchema.additionalProperties;
      }
    },
  });
}

function definitionName(ref) {
  for (const prefix of ['#/$defs/', '#/definitions/', componentsPrefix]) {
    if (ref.startsWith(prefix)) return decodePointer(ref.slice(prefix.length));
  }
  return undefined;
}

function canonicalize(definition, self, anonymous) {
  return JSON.stringify(definition, (key, value) => {
    if (key !== '$ref' || typeof value !== 'string') return value;
    const name = definitionName(value);
    if (name === self) return '#';
    if (anonymous.has(name)) return '#anonymous';
    return value;
  });
}

let jsonValueCanonical;
function canonicalJsonValue() {
  if (jsonValueCanonical === undefined) {
    const { $schema, ...root } = zodJsonSchema(json(), 'output');
    jsonValueCanonical = canonicalize(root, '', new Set());
  }
  return jsonValueCanonical;
}

function nameAnonymous(canonical, used) {
  if (canonical === canonicalJsonValue() && !used.has(jsonValueName)) return jsonValueName;
  return 'Recursive' + schemaHash(canonical);
}

function rewrite(value, refFor) {
  if (Array.isArray(value)) return value.map((item) => rewrite(item, refFor));
  if (value === null || typeof value !== 'object') return value;
  return Object.fromEntries(Object.entries(value).map(([key, child]) => [
    key, key === '$ref' && typeof child === 'string' ? refFor(child) : rewrite(child, refFor),
  ]));
}

function hoistDefinitions(root, definitions) {
  const names = new Map();
  const anonymous = new Set();
  const used = new Set();
  for (const name of Object.keys(definitions)) {
    if (generatedDefinitionName.test(name)) anonymous.add(name);
    else used.add(name);
  }
  // The named copy of a recursive definition takes the content of the generated target.
  const aliases = new Map();
  for (const name of used) {
    const { $ref } = definitions[name];
    const target = typeof $ref === 'string' ? definitionName($ref) : undefined;
    if (!anonymous.has(target) || names.has(target)) continue;
    names.set(target, name);
    aliases.set(name, target);
  }
  for (const name of anonymous) {
    if (names.has(name)) continue;
    const assigned = nameAnonymous(canonicalize(definitions[name], name, anonymous), used);
    names.set(name, assigned);
    used.add(assigned);
  }

  // A root referring to # must become a component because # refers to the entire OpenAPI document.
  const rootName = JSON.stringify(root).includes('"$ref":"#"')
    ? nameAnonymous(canonicalize(root, '', anonymous), used)
    : undefined;
  const refFor = (ref) => {
    if (ref === '#' && rootName) return componentRef(rootName);
    const name = definitionName(ref);
    if (name === undefined) return ref;
    if (!ref.startsWith(componentsPrefix) && !Object.hasOwn(definitions, name)) {
      throw new Error('unresolved JSON Schema definition: ' + name);
    }
    return componentRef(names.get(name) ?? name);
  };
  const schemas = Object.create(null);
  for (const [name, definition] of Object.entries(definitions)) {
    const assigned = names.get(name) ?? name;
    if (anonymous.has(name) && aliases.has(assigned)) continue;
    const target = aliases.get(name);
    let content = definition;
    if (target !== undefined) {
      const { $ref, ...metadata } = definition;
      content = { ...definitions[target], ...metadata };
    }
    schemas[assigned] = rewrite(content, refFor);
  }
  const schema = rewrite(root, refFor);
  if (!rootName) return { schema, schemas };
  schemas[rootName] = schema;
  return { schema: { $ref: componentRef(rootName) }, schemas };
}

export function convertSchema(zodSchema, direction, components) {
  const { $schema, $defs = {}, ...root } = zodJsonSchema(zodSchema, direction);
  const { schema, schemas } = hoistDefinitions(root, $defs);
  for (const [name, definition] of Object.entries(schemas)) {
    if (!componentName.test(name)) throw new Error('invalid OpenAPI schema component name: ' + name);
    if (Object.hasOwn(components, name) && JSON.stringify(components[name]) !== JSON.stringify(definition)) {
      throw new Error('duplicate OpenAPI schema: ' + name);
    }
    components[name] = definition;
  }
  return schema;
}
