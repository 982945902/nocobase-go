import { ApiError, installDemo } from 'nocobase-tsroutes:bridge';
import { createServiceToken } from '@nocobase/service-provider';

export function demoCall(method, payload = {}) {
  const result = __nocobaseHost('demo.' + method, payload);
  if (result.error !== undefined) throw Error('Demo capability unavailable');
  if (result.value.error) {
    const { code: httpStatus, ...problem } = result.value.error;
    throw new ApiError({ ...problem, httpStatus });
  }
  return result.value.data;
}

export const demoWriteGuardToken = createServiceToken('@nocobase/app-plugin-demo-mode/guard');
export class DemoWriteGuard {
  runDemoData(run) {
    demoCall('beginWrite');
    return run();
  }
}
export const hasResetPassphrase = () => demoCall('data.hasPassphrase');
export const verifyResetPassphrase = () => demoCall('data.verify');

installDemo(required => Object.freeze({
  required(options) {
    if (options && (options.scopedKeys !== true || Object.keys(options).length !== 1)) throw Error('Unsupported demo authentication options');
    return required;
  },
  optional: () => async (context, next) => {
    const session = demoCall('accounts.getSession');
    if (session) context.set('demoVisitor', session.user.id);
    await next();
  },
}));
