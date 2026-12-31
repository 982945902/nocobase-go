import { appendFileSync } from 'node:fs';
import { createRequire } from 'node:module';

// Observe the successful queries sent by the real upstream Oracle client,
// including Knex's PL/SQL blocks for autoincrement sequences and triggers.
const driverRequire = createRequire(process.env.STOCKORACLE_DRIVER);
const OracleClient = driverRequire('knex/lib/dialects/oracledb');
const query = OracleClient.prototype.query;
OracleClient.prototype.query = async function (connection, statement) {
  const { sql, bindings } = typeof statement === 'string' ? { sql: statement } : statement;
  const result = await query.call(this, connection, statement);
  const ddl = /^\s*(?:create|alter\s+(?!session\b)|drop|rename|comment|truncate)\b/i.test(sql) ||
    (/^\s*(?:declare|begin)\b/i.test(sql) && /\bexecute\s+immediate\b/i.test(sql));
  if (ddl) {
    if (bindings?.length) throw new Error('Cannot replay Oracle DDL with bound parameters');
    appendFileSync(process.env.STOCKORACLE_CAPTURE, JSON.stringify(sql) + '\n');
  }
  return result;
};
