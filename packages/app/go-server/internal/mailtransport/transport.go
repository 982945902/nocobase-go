package mailtransport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const MaxOriginalBytes = 40 << 20

var (
	ErrNotFound       = errors.New("provider message or attachment not found")
	ErrTooLarge       = errors.New("provider message exceeds the maximum size")
	ErrStaleLocator   = errors.New("the IMAP mailbox UID validity has changed")
	ErrHostNotAllowed = errors.New("mail server destination is not allowed")
	ErrCredentials    = errors.New("mail account credentials are unavailable or invalid")
	ErrInvalidCursor  = errors.New("mail sync cursor is invalid")
	ErrUnsupported    = errors.New("the mail provider does not support this operation")
)

type Endpoint struct {
	Host               string `json:"host"`
	Port               int    `json:"port"`
	Secure             bool   `json:"secure"`
	RejectUnauthorized *bool  `json:"rejectUnauthorized,omitempty"`
}

type OAuthConfig struct {
	ClientID              string       `json:"clientId"`
	ClientSecret          string       `json:"clientSecret"`
	TenantID              string       `json:"tenantId"`
	Tenant                string       `json:"tenant"`
	AuthorityBaseURL      string       `json:"authorityBaseUrl"`
	AuthorizationEndpoint string       `json:"authorizationEndpoint"`
	TokenEndpoint         string       `json:"tokenEndpoint"`
	APIBaseURL            string       `json:"apiBaseUrl"`
	Scopes                []string     `json:"scopes"`
	HTTPClient            *http.Client `json:"-"`
	// StoreCredential atomically replaces this account's previous OAuth credential when configured.
	StoreCredential func(context.Context, Account, Credential, Credential) error `json:"-"`
}

type Config struct {
	Provider      string      `json:"type"`
	IMAP          Endpoint    `json:"imap"`
	SMTP          Endpoint    `json:"smtp"`
	SentCopyMode  string      `json:"sentCopyMode"`
	SentFolder    string      `json:"sentFolder"`
	TrashFolder   string      `json:"trashFolder"`
	DraftsFolder  string      `json:"draftsFolder"`
	PushTopicName string      `json:"pushTopicName"`
	PushLabelIDs  []string    `json:"pushLabelIds"`
	OAuth         OAuthConfig `json:"-"`
	// The deployment supplies this policy independently of provider data.
	AllowPlaintext      bool     `json:"-"`
	AllowedPrivateHosts []string `json:"-"`
}

type Account struct{ ID, Address, CredentialReference, ProviderName string }

type Credential struct {
	Provider     string    `json:"provider,omitempty"`
	Username     string    `json:"username,omitempty"`
	Password     string    `json:"password,omitempty"`
	AccessToken  string    `json:"accessToken,omitempty"`
	RefreshToken string    `json:"refreshToken,omitempty"`
	ExpiresAt    time.Time `json:"expiresAt,omitempty"`
	Scopes       []string  `json:"scopes,omitempty"`
}

type CredentialResolver func(context.Context, Account) (Credential, error)

type Address struct {
	Address string `json:"address"`
	Name    string `json:"name,omitempty"`
}

type Folder struct {
	ProviderFolderID string `json:"providerFolderId"`
	Type             string `json:"type"`
	Name             string `json:"name"`
	Kind             string `json:"kind"`
	UnreadCount      *int   `json:"unreadCount,omitempty"`
}

type Attachment struct {
	ProviderAttachmentID string                        `json:"providerAttachmentId"`
	FileName             string                        `json:"fileName"`
	ContentType          string                        `json:"contentType"`
	ContentID            string                        `json:"contentId,omitempty"`
	Size                 int64                         `json:"size"`
	Inline               bool                          `json:"inline"`
	Content              []byte                        `json:"-"`
	Open                 func() (io.ReadCloser, error) `json:"-"`
}

type Message struct {
	ProviderMessageID      string       `json:"providerMessageId"`
	ProviderDraftID        string       `json:"providerDraftId,omitempty"`
	ProviderDraftMessageID string       `json:"providerDraftMessageId,omitempty"`
	InternetMessageID      string       `json:"internetMessageId,omitempty"`
	ProviderConversationID string       `json:"providerConversationId,omitempty"`
	ProviderFolderIDs      []string     `json:"providerFolderIds"`
	From                   *Address     `json:"from,omitempty"`
	To                     []Address    `json:"to"`
	CC                     []Address    `json:"cc"`
	BCC                    []Address    `json:"bcc"`
	ReplyTo                []Address    `json:"replyTo"`
	References             []string     `json:"references"`
	InReplyTo              string       `json:"inReplyTo,omitempty"`
	Subject                string       `json:"subject"`
	Preview                string       `json:"preview,omitempty"`
	Text                   string       `json:"text,omitempty"`
	HTML                   string       `json:"html,omitempty"`
	Size                   int64        `json:"size,omitempty"`
	ReceivedAt             string       `json:"receivedAt,omitempty"`
	SentAt                 string       `json:"sentAt,omitempty"`
	Read                   bool         `json:"read"`
	Starred                bool         `json:"starred"`
	Draft                  bool         `json:"draft"`
	ContentStatus          string       `json:"contentStatus,omitempty"`
	ContentError           string       `json:"contentError,omitempty"`
	Attachments            []Attachment `json:"attachments"`
}

type ListOptions struct {
	FolderIDs               []string
	Cursor                  string
	BaselineCursor          string
	Limit                   int
	ReceivedAfter           string
	KnownProviderMessageIDs []string
}

type FolderRemoval struct {
	ProviderMessageID string `json:"providerMessageId"`
	ProviderFolderID  string `json:"providerFolderId"`
}

type FlagChange struct {
	ProviderMessageID    string
	Read, Starred, Draft bool
}

type Page struct {
	Messages                  []Message
	FlagChanges               []FlagChange
	NextCursor                string
	SyncCursor                string
	DeletedProviderMessageIDs []string
	RemovedFromFolders        []FolderRemoval
}

type Submission struct {
	TrackingID                                                           string
	Identity                                                             Address
	To, CC, BCC                                                          []Address
	Subject, Text, HTML                                                  string
	Attachments                                                          []Attachment
	InternetMessageID, InReplyTo                                         string
	References                                                           []string
	ProviderConversationID, DraftProviderMessageID, DraftProviderDraftID string
	ReplyToProviderMessageID, ForwardOfProviderMessageID                 string
	RetainedProviderAttachmentIDs                                        []string
	ForwardBodyIncluded, ReplyBodyIncluded                               bool
}

type SendResult struct {
	Status            string
	ProviderMessageID string
	InternetMessageID string
	SentCopyError     error
	RecipientError    error
}

type Client struct {
	config   Config
	provider *Provider
	resolve  CredentialResolver
	http     *http.Client
	dialTCP  func(context.Context, string, string) (net.Conn, error)
}

func New(config Config, resolver CredentialResolver) (*Client, error) {
	dialer := net.Dialer{Timeout: 15 * time.Second}
	c := &Client{config: config, resolve: resolver, dialTCP: dialer.DialContext}
	c.config.AllowedPrivateHosts = append([]string(nil), config.AllowedPrivateHosts...)
	c.config.OAuth.Scopes = append([]string(nil), config.OAuth.Scopes...)
	c.config.PushLabelIDs = append([]string(nil), config.PushLabelIDs...)
	switch config.Provider {
	case "imap-smtp":
		for _, endpoint := range []Endpoint{config.IMAP, config.SMTP} {
			if err := c.validateEndpoint(endpoint); err != nil {
				return nil, err
			}
		}
		switch config.SentCopyMode {
		case "", "client", "server":
		default:
			return nil, errors.New("invalid IMAP sent copy mode")
		}
	case "gmail", "microsoft":
		if err := c.configureOAuth(); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("unsupported mail provider")
	}
	return c, nil
}

func (c *Client) credential(ctx context.Context, account Account) (Credential, error) {
	if c.resolve == nil || account.ID == "" || account.CredentialReference == "" {
		return Credential{}, ErrCredentials
	}
	credential, err := c.resolve(ctx, account)
	if err != nil {
		if ctx.Err() != nil {
			return Credential{}, ctx.Err()
		}
		return Credential{}, ErrCredentials
	}
	if c.config.Provider == "imap-smtp" && !passwordValid(credential) {
		return Credential{}, ErrCredentials
	}
	return credential, nil
}

func passwordValid(credential Credential) bool {
	return strings.TrimSpace(credential.Username) != "" && credential.Password != ""
}

func (c *Client) Connect(ctx context.Context, credential Credential) error {
	if c.config.Provider != "imap-smtp" {
		return ErrUnsupported
	}
	if !passwordValid(credential) {
		return ErrCredentials
	}
	client, closeIMAP, err := c.openIMAP(ctx, credential)
	if err != nil {
		return err
	}
	err = client.Noop().Wait()
	closeIMAP()
	if err != nil {
		return protocolError(ctx, "IMAP", err)
	}
	smtp, closeSMTP, err := c.openSMTP(ctx, credential)
	if err != nil {
		return err
	}
	defer closeSMTP()
	return protocolError(ctx, "SMTP", smtp.Noop())
}

func pageLimit(limit int) int {
	if limit <= 0 {
		return 50
	}
	return min(limit, 100)
}

// Protocol replies may echo credential or mailbox content. Return only a stable operation error.
func protocolError(ctx context.Context, protocol string, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	for _, known := range []error{ErrNotFound, ErrTooLarge, ErrStaleLocator, ErrHostNotAllowed, ErrCredentials, ErrInvalidCursor, ErrUnsupported} {
		if errors.Is(err, known) {
			return known
		}
	}
	return fmt.Errorf("%s mail operation failed", protocol)
}

func emptyMessage() Message {
	return Message{ProviderFolderIDs: []string{}, To: []Address{}, CC: []Address{}, BCC: []Address{}, ReplyTo: []Address{}, References: []string{}, Attachments: []Attachment{}}
}

func iso(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}
