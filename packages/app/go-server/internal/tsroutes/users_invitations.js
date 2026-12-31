import { userCall as call } from 'nocobase-tsroutes:users';

export function findInvitation(_connection, filter) {
  return call('invitation.find', filter) ?? undefined;
}

export function listPending(_connection, filter = {}) {
  return call('invitation.listPending', filter);
}

export function insertInvitation(_connection, values) {
  call('invitation.insert', values);
}

export function updateInvitation(_connection, id, values) {
  call('invitation.update', { id, values });
}

export function recordInvitationDelivery(_connection, row, error) {
  call('invitation.recordDelivery', { id: row.id, tokenHash: row.tokenHash, error });
}

export function claimInvitation(_connection, id, userId, tokenHash) {
  return call('invitation.claim', { id, userId, tokenHash });
}

export function invitationUUID() {
  return call('invitation.uuid');
}

export function mintToken() {
  return call('invitation.mint');
}

export function hashToken(token) {
  return call('invitation.hash', { token });
}

export function invitationQuery(userCall = call) {
  return {
    selectFrom(table) {
      if (table !== 'user') throw new Error('Unsupported invitation query table.');
      return {
        select(columns) {
          return {
            where(field, operator, value) {
              if (field !== 'email') throw new Error('Unsupported invitation query field.');
              if (operator === 'in' && Array.isArray(columns) &&
                  columns.join(',') === 'id,email,deletedAt,kind') {
                return {
                  execute: () => userCall('invitation.usersByEmail', { emails: value }),
                };
              }
              if (operator === '=' && columns === 'id') {
                return {
                  executeTakeFirst: () => userCall('invitation.usersByEmail', { emails: [value] })[0],
                };
              }
              throw new Error('Unsupported invitation query.');
            },
          };
        },
      };
    },
  };
}

// Go's configured mail callback owns rendering. Pass its inputs with the link
// still sealed so neither rendered mail nor plaintext credentials enter the guest.
export async function buildInvitationEmail({ to, inviterName, summary, url, expiresAt, locale, defaultLocale }) {
  return {
    to,
    inviterName,
    summary,
    url,
    expiresAt: expiresAt.toISOString(),
    locale: locale ?? defaultLocale ?? '',
  };
}

export const invitationMailer = {
  async send(email) {
    const failure = call('invitation.send', email);
    if (failure) throw new Error(failure);
  },
  async close() {},
};
