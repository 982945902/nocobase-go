import { createDatabaseManager, createMigrator } from '@nocobase/db';
import sqlite from '@nocobase/db-sqlite';
import { fileURLToPath } from 'node:url';
export class TicketError extends Error {}
function text(value) {
  if (typeof value !== 'string' || !value.trim() || value.trim().length > 200)
    throw new TicketError('请填写必填信息，每项最多 200 字');
  return value.trim();
}
export async function openDesk(filename) {
  const database = createDatabaseManager({
    default: 'desk',
    drivers: { sqlite },
    connections: {
      desk: { dialect: 'sqlite', filename, schemaManagement: 'managed' },
    },
  });
  await createMigrator({
    database,
    packageName: '@nocobase/repair-desk',
    directory: fileURLToPath(new URL('./migrations', import.meta.url)),
  }).latest();
  const conn = database.connection();
  return {
    close: () => database.destroy(),
    list: () =>
      conn.transaction(async (tx) => ({
        tickets: await tx.repository('tickets').findMany(),
        events: await tx.repository('ticketEvents').findMany(),
      })),
    save: (input) =>
      conn.transaction(async (tx) => {
        const tickets = tx.repository('tickets');
        let { id, status } = input;
        const createdAt = new Date().toISOString();
        let note;
        if (id === undefined) {
          if (!['普通', '紧急'].includes(input.priority))
            throw new TicketError('请选择优先级');
          status = '待接单';
          note = text(input.reporter);
          const row = await tickets.createOne({
            values: {
              title: text(input.title),
              location: text(input.location),
              priority: input.priority,
              reporter: note,
              status,
              assignee: '',
              revision: 1,
              createdAt,
            },
          });
          id = row.record.id;
        } else {
          if (!Number.isSafeInteger(id)) throw new TicketError('无效工单');
          const row = await tickets.findOne({ filter: { id } });
          if (!row || row.revision !== input.revision)
            throw new TicketError('工单已变化，请刷新');
          const next = {
            待接单: ['处理中'],
            处理中: ['待验收'],
            待验收: ['已关闭', '处理中'],
            已关闭: ['处理中'],
          };
          if (!next[row.status].includes(status))
            throw new TicketError('不能跳过处理步骤');
          note = text(input.note);
          const values = { status, revision: row.revision + 1 };
          if (row.status === '待接单') values.assignee = note;
          await tickets.updateOne({ filter: { id }, values });
        }
        await tx
          .repository('ticketEvents')
          .createOne({ values: { ticketId: id, status, note, createdAt } });
        return { id, status };
      }),
  };
}
