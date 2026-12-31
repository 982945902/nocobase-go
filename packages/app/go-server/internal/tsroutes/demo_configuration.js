import { demoCall } from 'nocobase-tsroutes:demo';
import { DefaultDemoConfigurationService } from './configuration/service.js';

export function createConfiguration(_database, settings, guard, status) {
  const database = {
    connection() {
      let physical;
      return {
        get name() {
          return physical?.connection;
        },
        collections: {
          list: () => ({
            items: demoCall('configuration.collections').map((item) => ({ ...item, kind: 'table' })),
          }),
          get(name) {
            physical = demoCall('configuration.collection', { name });
            return physical ? { name, kind: 'table' } : undefined;
          },
          getPhysical: () => physical ? { tableName: physical.table } : undefined,
        },
      };
    },
  };
  return new DefaultDemoConfigurationService(database, {
    enabled: settings.enabled,
    allowCollections: new Set(settings.allowCollections),
    dailyReset: settings.dailyReset,
  }, guard, status);
}
