package tsroutes

import (
	"errors"
	"path/filepath"
	"strings"
)

// Compile only the routes whose store capabilities are available to Mail.
func mailSource(directory, path, text string) (string, error) {
	name, err := filepath.Rel(directory, path)
	if err != nil {
		return "", err
	}
	name = strings.TrimSuffix(filepath.ToSlash(name), filepath.Ext(name))
	var invalid bool
	cut := func(start, end, replacement string) {
		before, tail, found := strings.Cut(text, start)
		_, after, last := strings.Cut(tail, end)
		if !found || !last {
			invalid = true
			return
		}
		text = before + replacement + end + after
	}
	switch name {
	case "routes/index":
		var imports, routes []string
		for _, line := range strings.Split(text, "\n") {
			fields := strings.Fields(line)
			if len(fields) != 4 || fields[0] != "import" {
				continue
			}
			switch fields[1] {
			case "mailListProviders", "mailListAccounts", "mailListFolders", "mailListIdentities", "mailUpdateIdentity", "mailListSignatures", "mailCreateSignature", "mailUpdateSignature", "mailDeleteSignature", "mailListTemplates", "mailCreateTemplate", "mailUpdateTemplate", "mailDeleteTemplate", "mailListLabels", "mailCreateLabel", "mailUpdateLabel", "mailDeleteLabel",
				"mailListMessages", "mailCountMessages", "mailCountUnreadMessages", "mailListConversations", "mailListConversationMessages", "mailGetMessage",
				"mailGetSyncRun", "mailListSyncRuns", "mailListSubmissions",
				"mailSyncAccount", "mailRetrySyncRun", "mailCancelSyncRun", "mailRetrySubmission", "mailCancelSubmission", "mailModifyMessageLabels",
				"mailListAdminAccounts", "mailListAdminSyncRuns", "mailRetryAdminSyncRun", "mailCancelAdminSyncRun",
				"mailListAdminSubmissions", "mailRetryAdminSubmission", "mailCancelAdminSubmission",
				"mailListManagedAccounts", "mailListManagedFolders", "mailListManagedMessages", "mailGetManagedMessage",
				"mailUpdateMessage", "mailBatchApplyManagedMessages", "mailMoveMessage", "mailDeleteMessage",
				"mailSaveDraft", "mailResolveDraftConflict", "mailUpdateAccount", "mailPreviewSyncFolders", "mailDeleteAccount",
				"mailUploadAttachment", "mailDownloadAttachment", "mailDownloadMessageAttachment", "mailDownloadManagedMessageAttachment", "mailDownloadOriginalMessage", "mailRetryMessageContent",
				"mailGetSettingsOverview", "mailCreateSettingsProvider", "mailUpdateSettingsProvider", "mailDeleteSettingsProvider", "mailUpdateRuntimeSettings", "mailConnectAccount", "mailCreateAuthorization", "mailSendBulkMessages", "mailSendMessage":
				imports = append(imports, line)
				routes = append(routes, fields[1])
			}
		}
		if len(routes) != 67 {
			invalid = true
		}
		text = strings.Join(imports, "\n") + "\nexport default [" + strings.Join(routes, ",") + "];"
	case "service":

		cut("  public async listManagedAccounts(", "  public listAdminAccounts(", "")

	case "outbound-attachments":
		cut("import { Readable }", "import type {", "")
		cut("      Readable.fromWeb(", "      {\n        contentType: input.contentType,", "      input.stream,\n")
		cut("  public async open(", "function safeFileName(", "}\n\n")
	case "services/authorization":
		cut("import { mailLogCode,", "import { type MailService }", "import { randomUUID } from 'node:crypto';\n")
		cut("import { hashState,", "export class MailAuthorizationService", "import { hashState, normalizeAddress, normalizeMailSyncDate } from './input.js';\nimport { hashMailOAuthBrowserBinding } from '../oauth-browser-binding.js';\nimport { mailSyncDateMonthsAgo } from '../../shared/mail-sync-date.js';\nimport { prepareAuthorization } from 'nocobase-tsroutes:mail-core';\n")
		cut("    const state = randomBytes(32)", "    try {\n      const result = await definition.authorization.start(", "    const { state, codeChallenge, expiresAt, verifierCredentialReference } = prepareAuthorization(input);\n")
		cut("    } catch (error) {\n      const underlyingCode", "    } finally {\n      await credentials.delete(transaction.verifierCredentialReference);", "")
	case "services/management":
		cut("      try {\n        await this.executeManagedMessageAction", "(context, target, input);", "      try {\n        bindMessageTarget(target);\n        await this.executeManagedMessageAction")
		text = "import { bindMessageTarget } from 'nocobase-tsroutes:mail-core';\n" + text
	case "adapters/imap-smtp/locators":
		text = "import { utf8Buffer as Buffer } from 'nocobase-tsroutes:binary';\n" + text
	case "services/attachments":
		cut("        stream: finalizeStream(", "      };\n    } catch", "        stream: content.stream,\n")
	case "services/original-message":
		cut("  const deadline = AbortSignal.timeout(", "  const { account, message }", "  const signal = context.signal ?? new AbortController().signal;\n")
		cut("      stream: boundOriginalStream(", "    };\n  } catch", "      stream: content.stream,\n")
	case "operations/send-mail":
		cut("    let renewal: Promise<void>", "      let adapter;", "    {\n")
		cut("    } finally {\n      clearInterval(timer);", "  private async snapshotDelivery(", "    }\n  }\n\n")
	case "operations/message-mutations":
		cut("import { ImapSmtpAdapter }", "/** The built-in IMAP adapter", "import { ImapSmtpAdapter } from 'nocobase-tsroutes:mail-core';\n\n")
	case "store/message-participants":
		cut("    process.emitWarning(", "      { code: 'MAIL_PARTICIPANT_INDEX_SKIPPED' },", "    console.warn(\n      \x60Mail participant indexing skipped values: malformedValues=${malformedValues}, invalidAddresses=${invalidAddresses}.\x60,\n")
	case "runtime/account-removals":
		cut("import { performance }", "export class MailAccountRemovals", "")
		cut("  /** Bound each relay sweep", "  public async runBatch()", "")
		cut("    let renewal:", "    try {", "")
		cut("      timer = setInterval(", "    } catch (error) {\n      await store.releaseAccountRemoval(task, true);", `      if (!(await this.options.cleanup())) {
        await store.releaseAccountRemoval(task, false);
        return false;
      }
      await store.finishAccountRemoval(task);
`)
		cut("      writeMailLog(", "    return true;\n  }", "      throw error;\n    }\n")
	case "store/accounts":
		cut("    const rows = await this.database\n      .query()\n      .selectFrom<AccountRow>('mailAccounts')\n      .select(({ fn })", " => [", "    const rows = await this.database.messages.query().selectFrom<AccountRow>('mailAccounts').select(({ fn })")
		cut("    return countMessagesOutsideSyncFolders(\n      this.database.query(),", "      accountId,", "    return countMessagesOutsideSyncFolders(\n      this.database.messages.query(),\n")
	case "store/messages":
		text = "import { MailError } from '../services/errors.js';\n" + text
		cut("    if (!row) throw new Error('Saved mail message was not found.');", "    return (await loadMailMessages(this.database.query(), [row]))[0];", `    if (!row) throw new MailError({status:'ABORTED', reason:'MAIL_DRAFT_REVISION_OUTDATED', message:'The draft revision is outdated.'});
`)
	case "store":
		cut("    return this.attachments.getOutboundAttachment(", "  public async extendOutboundAttachments(", "    return draftAttachment(attachmentId);\n  }\n\n")
		cut("    return this.messages.saveMessage(accountId, message);", "  public async listMessages(", "    if (!message.draft) return saveSentCopy(accountId, message);\n    return this.messages.saveMessage(accountId, message);\n  }\n\n")
		text = "import { draftAttachment, saveSentCopy } from 'nocobase-tsroutes:mail-core';\n" + text
		cut("new MailMessagesStore(database,", " this.accounts);", "new MailMessagesStore(database.messages,")
		cut("new MailPushStore(database,", " this.accounts);", "new MailPushStore(database.messages,")
		cut("new MailSyncStore(database,", " this.accounts);", "new MailSyncStore(database.messages,")
		cut("new MailSubmissionsStore(database,", " this.accounts);", "new MailSubmissionsStore(database.messages,")
	case "callbacks/oauth-callback":
		cut("import { authenticationToken }", "import type { AppIdentityConfig", "import { browserActor } from 'nocobase-tsroutes:mail-core';\n")
		text = strings.Replace(text, "  getRequestId,", "", 1)
		text = strings.Replace(text, "getRequestId(context)", "context.req.header('x-request-id')", 1)
		cut("  if (!container.has(authenticationToken))", "\n}", "  return browserActor();")
	case "callbacks/push-webhook":
		cut("import { createHash,", "import type { AppPluginApplication", "")
		cut("import { bodyLimit }", "import {\n  activeMailPush,", "import { webhookLimit as bodyLimit, createGooglePushTokenVerifier } from 'nocobase-tsroutes:mail-core';\n")
		cut("import {\n  createGooglePushTokenVerifier,", "const MAX_WEBHOOK_BYTES", "")
		head, _, found := strings.Cut(text, "  return timingSafeEqual(hash(left), hash(right));")
		invalid = invalid || !found
		text = head + "  return left === right;\n}"
	case "oauth-browser-binding":
		text = strings.Replace(text, ", timingSafeEqual }", " }", 1)
		cut("  const actual = Buffer.from(", "export function mailOAuthBrowserBindingCookieName(", "  return hashMailOAuthBrowserBinding(binding) === expectedHash;\n}\n\n")
	case "providers/mail-core":
		cut("import { withProviderLock }", "import {\n  ServiceProvider,", "import { mailRuntime, listProviderConfigs, mailBatchSize, mailOwners, mailAdapters, mailStorage, mailAuthorization, mailInterval } from 'nocobase-tsroutes:mail-core';\n")
		cut("import { userAdministrationServiceToken }", "import { databaseManagerToken }", "")
		cut("import { secretsServiceToken }", "import {\n  realtimeServiceToken,", "")
		cut("import { createMailProviderAdapterResolver }", "import {\n  activeMailPush,", "")
		cut("import {\n  createDatabaseMailCredentialVault,", "import { createMailProviderRegistry }", "")
		cut("import { createMailRuntime }", "import { DefaultMailService }", "")
		cut("import { DriveMailOutboundAttachmentStorage }", "import {\n  MAIL_REALTIME_TOPIC,", "")
		cut("    this.app.container.instance(mailAssemblyInfoToken", "    this.app.container.singleton(\n      mailServiceToken,", `    this.app.container.singleton(mailRuntimeToken, mailRuntime);
`)
		cut("          users: container.resolve(", "          store: container.resolve(mailStoreToken)", "          users: mailOwners,\n")
		cut("          adapters: container.resolve(", "          outbox: container.resolve(mailRuntimeToken)", "          adapters: mailAdapters,\n")
		cut("          syncBatchSize: () =>", "          defaultAutomaticSyncIntervalMinutes:", "          syncBatchSize: () => mailBatchSize(() => this.getMailConfig().syncBatchSize),\n")
		cut("          defaultAutomaticSyncIntervalMinutes: () =>", "          registry,", "          defaultAutomaticSyncIntervalMinutes: () => mailInterval(() => resolveMailAutomaticSyncIntervalFromMs(this.getMailConfig().automaticSyncIntervalMs)),\n")
		cut("          providerContext: {", "          messageChangeNotifier: this.messageChangeNotifier,", "          ...mailAuthorization,\n          listProviderConfigs,\n          outboundAttachments: mailStorage(container.resolve(mailStoreToken)),\n")
		cut("  private resolveJobExecutor(", "  public override boot()", "")
		cut("  private listProviderConfigs(", "  private getMailConfig()", "")
	case "providers/mail-builtins":
		cut("import { ImapConnectionPool }", "import { mailProviderRegistryToken", "")
		cut("  private readonly imapPool", "  public override boot()", "")
		cut("        createImapSmtpMailProviderDefinition(", "      );\n    return Promise.resolve();", "        createImapSmtpMailProviderDefinition(),\n")
	case "adapters/gmail/definition", "adapters/microsoft/definition":
		typ := filepath.Base(filepath.Dir(name))
		capability := strings.ToUpper(typ) + "_CAPABILITIES"
		cut("import type {", "export const "+typ+"MailProviderDefinition", "import { "+capability+" } from './constants.js';\nimport { createAuthorization } from './auth.js';\nimport { invalidPushNotification, record } from './errors.js';\nimport { utf8Buffer as Buffer } from 'nocobase-tsroutes:binary';\n")
		head, _, found := strings.Cut(text, "    async createAdapter(")
		invalid = invalid || !found
		text = head + "};"
	case "adapters/gmail/auth", "adapters/microsoft/auth":
		cut("import { expiry,", "export function createAuthorization()", "import { exchangeCode } from 'nocobase-tsroutes:mail-core';\nimport { DEFAULT_SCOPES } from './constants.js';\nimport { failure } from '../provider-errors.js';\n")
		if name == "adapters/microsoft/auth" {
			cut("    async complete(", "export function authority(", "    complete: exchangeCode,\n  };\n}\n\n")
		} else {
			head, _, found := strings.Cut(text, "    async complete(")
			invalid = invalid || !found
			text = head + "    complete: exchangeCode,\n  };\n}"
		}
	case "adapters/imap-smtp/definition":
		cut("import type {", "    type: 'imap-smtp',", `import { mailConnection } from 'nocobase-tsroutes:mail-core';
import { IMAP_SMTP_LOCATION_CAPABILITIES } from './constants.js';
import { failure } from './errors.js';
export function createImapSmtpMailProviderDefinition(){ return {
`)
		cut("    capabilities:", "function createConnection()", "    capabilities: IMAP_SMTP_LOCATION_CAPABILITIES, connection: createConnection(),\n  };\n}\n\n")
		cut("      const startedAt = Date.now();", "        return {\n          ok: true,", `      const verified = await mailConnection.connect(context, config, input);
      if (!verified.ok) return verified;
      const credentialReference = verified.value.credentialReference;
`)
		cut("      } catch (error) {", "    },\n  };\n}", "")
	case "adapters/imap-smtp/errors":
		cut("import {\n  connectionCause,", "export function failure<T>(", "")
		text, _, _ = strings.Cut(text, "\n/**\n * Classify an IMAP")
	case "config":
		cut("import {\n  isAllowedLiteralHost,", "export interface MailProviderConfigEntry", "")
		cut("const PROVIDER_API_HOSTS", "export const MAIL_PROVIDER_NAME_PATTERN", "")
		cut("export const mailConfig:", "export function resolveMailConfig(", "")
		cut("  const imapSmtpIssue =", "  return {\n    oauthCallbackUrl,", `  if (value.imapSmtp !== undefined) throw new Error('Mail transport policy is host-only');
  const imapSmtp = undefined;
`)
		cut("function imapSmtpProblem(", "function isRecord(", "")
	case "index":
		cut("export {\n  DEFAULT_MAIL_CONFIG,", "export { MAIL_PROVIDER_PRESETS }", "export { DEFAULT_MAIL_CONFIG, resolveMailConfig } from './config.js';\n")
	default:
		return "", nil
	}
	if invalid {
		return "", errors.New("unsupported upstream Mail source: " + name)
	}
	return text, nil
}
