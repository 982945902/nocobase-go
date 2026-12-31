import { defineMigration } from '@nocobase/db';
export default defineMigration({
  name: '202612270001_create_tickets',
  async up({ builder }) {
    await builder.createCollection('tickets', (t) => {
      t.increments('id');
      for (const field of [
        'title',
        'location',
        'priority',
        'reporter',
        'status',
        'assignee',
        'createdAt',
      ])
        t.string(field).notNull();
      t.integer('revision').notNull();
    });
    await builder.createCollection('ticketEvents', (t) => {
      t.increments('id');
      t.integer('ticketId').notNull();
      for (const field of ['status', 'note', 'createdAt'])
        t.string(field).notNull();
      t.belongsTo('ticket', 'tickets')
        .foreignKey('ticketId')
        .targetKey('id')
        .constraints(true);
    });
  },
  async down({ builder }) {
    await builder.dropCollection('ticketEvents');
    await builder.dropCollection('tickets');
  },
});
