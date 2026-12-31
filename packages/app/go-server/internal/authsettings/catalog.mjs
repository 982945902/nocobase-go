import { readdir, writeFile } from 'node:fs/promises';

const plugins = new URL('../../../../plugins/', import.meta.url);
const auth = new URL('app-plugin-authentication/locales/', plugins);
const keys = new URL('app-plugin-api-keys/locales/', plugins);
const resources = {};
for (const file of (await readdir(auth)).sort()) {
  if (!/^[a-z]{2}-[A-Z]{2}\.ts$/.test(file)) continue;
  const { types, fields, signUp, hints, errors } = (await import(new URL(file, auth))).default.authenticators;
  const apiKey = (await import(new URL(file, keys))).default.authenticator.label;
  const { deviceAuthorization, twoFactor, ...rest } = types;
  resources[file.slice(0, -3)] = {
    types: { ...rest, 'device-authorization': deviceAuthorization, 'two-factor': twoFactor, 'api-key': apiKey },
    fields, signUp, callback: hints.callbackUrl, lastSignInMethod: errors.lastSignInMethod,
  };
}
await writeFile(new URL('catalog.json', import.meta.url), JSON.stringify(resources, null, 2) + '\n');
