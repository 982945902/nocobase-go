package tsroutes

import (
	"fmt"
	"path/filepath"
	"strings"
)

func usersSource(dir, base, text string) (string, error) {
	name := strings.TrimSuffix(strings.TrimSuffix(base, ".ts"), ".js")
	var start, end string
	switch {
	case pluginServer(dir, "app-plugin-authentication") && name == "auth":
		start, end = "export const credentialRouteSecurity", "export type CredentialResolver"
	case pluginServer(dir, "app-plugin-authentication") && name == "user-administration":
		start, end = "export class UserAdministrationError", "export interface CreateUserAdministrationServiceOptions"
	case filepath.Base(dir) == "config" && name == "store-config":
		start = "export function resolveConfigStoreType("
		end = "\n}"
	}
	if start != "" {
		i := strings.Index(text, start)
		if i >= 0 {
			if j := strings.Index(text[i:], end); j > 0 {
				if end == "\n}" {
					j += 2
				}
				return text[i : i+j], nil
			}
		}
		return "", fmt.Errorf("unrecognized Users dependency %s", base)
	}
	switch {
	case pluginServer(dir, "app-plugin-users") && name == "route-kit":
		start := strings.Index(text, "async function receiptInput(")
		end := strings.Index(text, "/** Options of ")
		if start < 0 || end <= start {
			return "", fmt.Errorf("unrecognized users receipt input")
		}
		text = strings.Replace(text[:start], "import { scrypt } from 'node:crypto';", "", 1) + text[end:]
		text = strings.Replace(text, "await receiptInput(input, key, principal, operation)", "input", 1)
	case !pluginServer(filepath.Dir(dir), "app-plugin-users"):
		return text, nil
	case filepath.Base(dir) == "invitations":
		switch name {
		case "notification-mailer":
			return "export { createNotificationMailer } from 'nocobase-tsroutes:users';", nil
		case "store":
			return "export * from 'nocobase-tsroutes:users_invitations';", nil
		case "service":
			text = strings.Replace(text, "import { randomUUID } from 'node:crypto';", "import { invitationUUID as randomUUID, buildInvitationEmail } from 'nocobase-tsroutes:users_invitations';", 1)
			text = strings.Replace(text, "  buildInvitationEmail,", "", 1)
			text = strings.ReplaceAll(text, "connection.query", "connection.invitationQuery")
		case "rules":
			start, end := strings.Index(text, "export function mintToken("), strings.Index(text, "function invalid(")
			if start < 0 || end <= start {
				return "", fmt.Errorf("unrecognized invitation token helpers")
			}
			text = strings.Replace(text[:start], "import { createHash, randomBytes } from 'node:crypto';", "export { mintToken, hashToken } from 'nocobase-tsroutes:users_invitations';", 1) + text[end:]
		}
	case filepath.Base(dir) == "services" && name == "users":
		text = strings.ReplaceAll(text, "connection.query", "connection.rolesQuery")
	case filepath.Base(dir) == "preferences" && name == "service":
		text = strings.ReplaceAll(text, ".query", ".preferencesQuery")
		text = strings.Replace(text, "if (!entries.length) return;", "entries = connection.preferencesQuery.stageVisitor(userId, entries); if (!entries.length) return;", 1)
		text = strings.Replace(text, "await lockUserForAdministration(connection, userId);", "await connection.preferencesQuery.lockOwner(userId);", 1)
	}
	return text, nil
}
