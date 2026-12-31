import { DatabaseSync } from 'node:sqlite';

export function createQueue(filename, develop) {
  const db = new DatabaseSync(filename);
  try {
    db.exec(`
      CREATE TABLE IF NOT EXISTS tickets (
        id INTEGER PRIMARY KEY,
        title TEXT NOT NULL,
        status TEXT NOT NULL DEFAULT 'queued',
        detail TEXT NOT NULL DEFAULT ''
      );
      CREATE INDEX IF NOT EXISTS tickets_status_id ON tickets (status, id);
      UPDATE tickets SET status = 'queued', detail = '' WHERE status IN ('developing', 'testing');
    `);
  } catch (error) {
    db.close();
    throw error;
  }

  const listTickets = db.prepare('SELECT id, title, status, detail FROM tickets ORDER BY id');
  const nextTicket = db.prepare("SELECT id, title, status, detail FROM tickets WHERE status = 'queued' ORDER BY id LIMIT 1");
  const insert = db.prepare('INSERT INTO tickets (title) VALUES (?) RETURNING id, title, status, detail');
  const setTicketStatus = db.prepare('UPDATE tickets SET status = ?, detail = ? WHERE id = ?');
  let running = false;
  let closed = false;

  async function drain() {
    try {
      while (!closed) {
        const row = nextTicket.get();
        if (!row) return;

        const ticket = { ...row, status: 'developing' };
        const id = ticket.id;
        setTicketStatus.run('developing', '', id);
        let active = true;
        let status = 'deployed';
        let detail;
        try {
          detail = await develop(ticket, (nextStatus) => {
            if (!active || closed) return;
            if (nextStatus !== 'testing') throw new RangeError('Expected testing status');
            setTicketStatus.run(nextStatus, '', id);
          });
        } catch (error) {
          status = 'failed';
          detail = error instanceof Error ? error.message : String(error);
        } finally {
          active = false;
        }
        if (!closed) setTicketStatus.run(status, detail, id);
      }
    } finally {
      running = false;
    }
  }

  function schedule() {
    if (running) return;
    running = true;
    queueMicrotask(drain);
  }

  schedule();
  return {
    list() {
      return listTickets.all().map((ticket) => ({ ...ticket }));
    },
    submit(title) {
      if (typeof title !== 'string' || !title.trim()) {
        throw new TypeError('Ticket title must be a non-empty string');
      }
      const ticket = { ...insert.get(title.trim()) };
      schedule();
      return ticket;
    },
    close() {
      if (closed) return;
      closed = true;
      db.close();
    },
  };
}
