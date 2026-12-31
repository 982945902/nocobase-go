// Package messagebroker implements the transactional outbox, inbox and shared database transport.
package messagebroker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	goora "github.com/sijms/go-ora/v2"
	"nocobase.local/server/internal/database"
)

const MaxOutboxBodyBytes = 65_535

const schema = `
CREATE TABLE IF NOT EXISTS message_broker_outbox (
    id BIGINT NOT NULL PRIMARY KEY, publisher VARCHAR(255) NOT NULL, message_id VARCHAR(255) NOT NULL,
    body BLOB NOT NULL, content_type VARCHAR(255), headers JSON NOT NULL, "key" VARCHAR(255),
    correlation_id VARCHAR(255), reply_to VARCHAR(255), type VARCHAR(255), timestamp BIGINT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0, next_attempt_at BIGINT NOT NULL, last_error TEXT, sent_at BIGINT
);
CREATE INDEX IF NOT EXISTS idx_message_broker_outbox_pending ON message_broker_outbox(sent_at, next_attempt_at);
CREATE TABLE IF NOT EXISTS message_broker_inbox (
    subscription VARCHAR(255) NOT NULL, message_id VARCHAR(255) NOT NULL, processed_at BIGINT NOT NULL,
    PRIMARY KEY (subscription, message_id)
);
CREATE INDEX IF NOT EXISTS idx_message_broker_inbox_processed ON message_broker_inbox(processed_at);
CREATE TABLE IF NOT EXISTS message_broker_sqlite_identity (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1), token BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS message_broker_sqlite_messages (
    id INTEGER PRIMARY KEY AUTOINCREMENT, stream TEXT NOT NULL, kind INTEGER NOT NULL,
    body BLOB NOT NULL, expires_at INTEGER
);
CREATE INDEX IF NOT EXISTS idx_message_broker_sqlite_stream ON message_broker_sqlite_messages(stream, id);
CREATE INDEX IF NOT EXISTS idx_message_broker_sqlite_expiry ON message_broker_sqlite_messages(expires_at) WHERE expires_at IS NOT NULL;
CREATE TABLE IF NOT EXISTS message_broker_sqlite_offsets (
    subscription TEXT NOT NULL, publisher TEXT NOT NULL, position INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (subscription, publisher)
);`

const (
	businessMessage = iota
	realtimeEvent
	realtimeControl
)

// Message carries the encoded body and the portable broker metadata.
// Nil metadata pointers represent fields that were omitted.
type Message struct {
	Body          []byte            `json:"body"`
	Headers       map[string]string `json:"headers"`
	MessageID     string            `json:"messageId"`
	Timestamp     time.Time         `json:"timestamp"`
	ContentType   *string           `json:"contentType,omitempty"`
	Key           *string           `json:"key,omitempty"`
	CorrelationID *string           `json:"correlationId,omitempty"`
	ReplyTo       *string           `json:"replyTo,omitempty"`
	Type          *string           `json:"type,omitempty"`
	// Attempt is the one-based delivery attempt when consuming with a policy.
	Attempt int `json:"-"`
}

// Options controls relay polling and retention. Nil retention settings use the
// plugin defaults. A zero retention duration expires records on the next cleanup.
type Options struct {
	GenerateID           func() (int64, error)
	PublisherTopics      map[string]string
	PollInterval         time.Duration
	RealtimePollInterval time.Duration
	OutboxRetention      *time.Duration
	InboxRetention       *time.Duration
	OnError              func(error)
	// SkipSchemaInstall uses broker tables prepared outside this instance.
	SkipSchemaInstall bool
}

// Store owns transactional persistence and relay scheduling for a registered plugin.
type Store interface {
	Enqueue(context.Context, *sql.Tx, string, Message, bool) (string, error)
	Claim(context.Context, *sql.Tx, string, string) (bool, error)
	Finish(context.Context, []string, bool) error
}

func (b *Broker) BindStore(store Store) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.postgres || store == nil || b.store != nil || b.closed || b.done != nil {
		return errors.New("broker store must be registered once before startup on PostgreSQL")
	}
	b.store = store
	return nil
}

func (b *Broker) GenerateID() (int64, error) {
	if b.options.GenerateID == nil {
		return 0, errors.New("application ID generator unavailable")
	}
	return b.options.GenerateID()
}

// Broker uses a caller-owned database. Configure busy_timeout for SQLite so that
// writers from different processes can wait for brief transaction contention.
type Broker struct {
	store           Store
	pending         map[*sql.Tx][]string
	completions     []completion
	db              *sql.DB
	postgres        bool
	mysql           bool
	oracle          bool
	identity        []byte
	databaseName    string
	options         Options
	outboxRetention time.Duration
	inboxRetention  time.Duration
	wake            chan struct{}
	mu              sync.Mutex
	cancel          context.CancelFunc
	done            chan struct{}
	closed          bool
}

func New(ctx context.Context, db *sql.DB, options Options) (*Broker, error) {
	if db == nil {
		return nil, errors.New("message broker requires a database")
	}
	if options.PollInterval < 0 || options.RealtimePollInterval < 0 ||
		options.OutboxRetention != nil && *options.OutboxRetention < 0 ||
		options.InboxRetention != nil && *options.InboxRetention < 0 {
		return nil, errors.New("message broker intervals and retention must be nonnegative")
	}
	if options.PollInterval == 0 {
		options.PollInterval = 5 * time.Second
	}
	if options.RealtimePollInterval == 0 {
		options.RealtimePollInterval = 50 * time.Millisecond
	}
	b := &Broker{db: db, postgres: database.IsPostgres(db), mysql: database.IsMySQL(db), oracle: database.IsOracle(db), options: options,
		wake: make(chan struct{}, 1), outboxRetention: 24 * time.Hour, inboxRetention: 7 * 24 * time.Hour}
	if options.OutboxRetention != nil {
		b.outboxRetention = *options.OutboxRetention
	}
	if options.InboxRetention != nil {
		b.inboxRetention = *options.InboxRetention
	}
	if err := b.initialize(ctx); err != nil {
		return nil, fmt.Errorf("initialize message broker storage: %w", err)
	}
	return b, nil
}

func (b *Broker) initialize(ctx context.Context) error {
	install := !b.options.SkipSchemaInstall
	ddl := schema
	databaseName := `(SELECT file FROM pragma_database_list WHERE name = 'main')`
	if b.postgres {
		if install {
			ddl = strings.NewReplacer(
				"BLOB", "BYTEA",
				"INTEGER PRIMARY KEY AUTOINCREMENT", "BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY",
				"expires_at INTEGER", "expires_at BIGINT",
				"position INTEGER", "position BIGINT",
			).Replace(ddl) + subscriptionPolicySchema
		}
		databaseName = "current_database()"
	}
	if b.mysql {
		// MySQL DDL implicitly commits, so finish schema installation before
		// opening the identity transaction.
		if install {
			if err := b.installMySQL(ctx); err != nil {
				return err
			}
		}
		databaseName = "DATABASE()"
	}
	if b.oracle {
		if install {
			if err := b.installOracle(ctx); err != nil {
				return err
			}
		}
		databaseName = oracleDatabaseName
	}
	tx, err := b.begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if install && b.postgres {
		// IF NOT EXISTS alone does not serialize concurrent PostgreSQL DDL.
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(2146047712, 1)`); err != nil {
			return err
		}
	}
	if install && !b.mysql && !b.oracle {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	token, err := uuid.NewRandom()
	if err != nil {
		return err
	}
	insert := `INSERT INTO "message_broker_sqlite_identity" ("singleton", "token") VALUES (1, ?)`
	if b.oracle {
		insert = `INSERT INTO "message_broker_sqlite_identity" ("singleton", "token") SELECT 1, ? FROM dual
			WHERE NOT EXISTS (SELECT 1 FROM "message_broker_sqlite_identity" WHERE "singleton" = 1)`
	} else {
		insert += b.ignoreConflict("singleton")
	}
	if _, err := tx.ExecContext(ctx, insert, token[:]); err != nil && !(b.oracle && oracleDuplicate(err)) {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT "token", `+databaseName+`
		FROM "message_broker_sqlite_identity" WHERE "singleton" = 1`).Scan(&b.identity, &b.databaseName); err != nil {
		return err
	}
	return tx.Commit()
}

func (b *Broker) installMySQL(ctx context.Context) error {
	// The first two tables also belong to the stock schema. Their indexes
	// are inline so this can initialize a standalone broker idempotently.
	const ddl = `
CREATE TABLE IF NOT EXISTS message_broker_outbox (
    id BIGINT NOT NULL PRIMARY KEY, publisher VARCHAR(255) NOT NULL, message_id VARCHAR(255) NOT NULL,
    body BLOB NOT NULL, content_type VARCHAR(255), headers JSON NOT NULL, "key" VARCHAR(255),
    correlation_id VARCHAR(255), reply_to VARCHAR(255), type VARCHAR(255), timestamp BIGINT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0, next_attempt_at BIGINT NOT NULL, last_error TEXT, sent_at BIGINT,
    INDEX idx_message_broker_outbox_pending (sent_at, next_attempt_at)
) ENGINE=InnoDB;
CREATE TABLE IF NOT EXISTS message_broker_inbox (
    subscription VARCHAR(255) NOT NULL, message_id VARCHAR(255) NOT NULL, processed_at BIGINT NOT NULL,
    PRIMARY KEY (subscription, message_id), INDEX idx_message_broker_inbox_processed (processed_at)
) ENGINE=InnoDB;
CREATE TABLE IF NOT EXISTS message_broker_sqlite_identity (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1), token BINARY(16) NOT NULL
) ENGINE=InnoDB;
CREATE TABLE IF NOT EXISTS message_broker_sqlite_messages (
    id BIGINT AUTO_INCREMENT PRIMARY KEY, stream BLOB NOT NULL, kind INTEGER NOT NULL,
    body LONGBLOB NOT NULL, expires_at BIGINT,
    INDEX idx_message_broker_sqlite_stream (stream(191), id), INDEX idx_message_broker_sqlite_expiry (expires_at)
) ENGINE=InnoDB;
CREATE TABLE IF NOT EXISTS message_broker_sqlite_offsets (
    subscription VARBINARY(1020) NOT NULL, publisher VARBINARY(1020) NOT NULL, position BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (subscription, publisher)
) ENGINE=InnoDB;`
	for _, statement := range strings.Split(strings.TrimSpace(ddl), ";") {
		if statement = strings.TrimSpace(statement); statement != "" {
			if _, err := b.db.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *Broker) ignoreConflict(column string) string {
	if b.mysql {
		return ` ON DUPLICATE KEY UPDATE ` + column + ` = ` + column
	}
	return ` ON CONFLICT DO NOTHING`
}

func (b *Broker) begin(ctx context.Context) (*sql.Tx, error) {
	if b.mysql {
		return b.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	}
	return b.db.BeginTx(ctx, nil)
}

// Start runs an immediate relay round followed by scheduled and explicit wakes.
// The startup context is checked at entry. Close owns the relay's lifetime.
func (b *Broker) Start(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.closed {
		return errors.New("message broker is closed")
	}
	if b.done == nil {
		ctx, cancel := context.WithCancel(context.Background())
		b.cancel = cancel
		b.done = make(chan struct{})
		go b.run(ctx, b.done)
	}
	return nil
}

// Close stops the relay. Close realtime adapters before closing the database.
func (b *Broker) Close(ctx context.Context) error {
	b.mu.Lock()
	b.closed = true
	done := b.done
	if b.cancel != nil {
		b.cancel()
	}
	b.mu.Unlock()
	return await(ctx, done)
}

func await(ctx context.Context, done <-chan struct{}) error {
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Track gives transactions owned by the host a completion queue. External
// transactions use Wake after commit or rely on the relay's regular poll.
func (b *Broker) Track(tx *sql.Tx) {
	if b.store == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pending == nil {
		b.pending = make(map[*sql.Tx][]string)
	}
	if _, ok := b.pending[tx]; !ok {
		b.pending[tx] = nil
	}
}

// Dispatch plugin completion callbacks outside the transaction and the caller's VM.
func (b *Broker) Finish(tx *sql.Tx, committed bool) {
	if b.store == nil {
		if committed {
			b.Wake()
		}
		return
	}
	b.mu.Lock()
	ids := b.pending[tx]
	delete(b.pending, tx)
	if len(ids) > 0 {
		b.completions = append(b.completions, completion{ids, committed})
	}
	b.mu.Unlock()
	if len(ids) > 0 {
		signal(b.wake)
	}
}

type completion struct {
	ids       []string
	committed bool
}

func (b *Broker) flush(ctx context.Context) {
	b.mu.Lock()
	batch := b.completions
	b.completions = nil
	b.mu.Unlock()
	if len(batch) == 0 {
		batch = []completion{{[]string{}, true}}
	}
	for _, c := range batch {
		if err := b.store.Finish(ctx, c.ids, c.committed); err != nil && ctx.Err() == nil {
			b.report(err)
		}
	}
}

// Wake schedules a relay round. Call after committing externally managed outbox transactions
// to avoid waiting for the next fallback poll.
func (b *Broker) Wake() { signal(b.wake) }

func signal(wake chan struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}

func (b *Broker) report(err error) {
	if b.options.OnError != nil {
		b.options.OnError(err)
		return
	}
	slog.Warn("Message broker operation failed", "error", err)
}

func (b *Broker) topic(publisher string) string {
	if topic := b.options.PublisherTopics[publisher]; topic != "" {
		return topic
	}
	return publisher
}

// Publish persists an already encoded message and returns its stable message ID.
func (b *Broker) Publish(ctx context.Context, publisher string, message Message) (string, error) {
	if publisher == "" {
		return "", errors.New("message broker publisher is required")
	}
	message = normalize(message)
	if err := b.publish(ctx, b.topic(publisher), businessMessage, message, nil); err != nil {
		return "", err
	}
	return message.MessageID, nil
}

func normalize(message Message) Message {
	if message.MessageID == "" {
		message.MessageID = uuid.NewString()
	}
	if message.Timestamp.IsZero() {
		message.Timestamp = time.Now()
	}
	message.Timestamp = time.UnixMilli(message.Timestamp.UnixMilli()).UTC()
	if message.Body == nil {
		message.Body = []byte{}
	}
	if message.Headers == nil {
		message.Headers = map[string]string{}
	}
	return message
}

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (b *Broker) publish(ctx context.Context, stream string, kind int, value any, expiresAt *int64) error {
	if !b.postgres && !b.mysql && !b.oracle {
		return b.insertMessage(ctx, b.db, stream, kind, value, expiresAt)
	}
	tx, err := b.begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := b.lockTransport(ctx, tx); err != nil {
		return err
	}
	if err := b.insertMessage(ctx, tx, stream, kind, value, expiresAt); err != nil {
		return err
	}
	return tx.Commit()
}

func (b *Broker) lockTransport(ctx context.Context, tx *sql.Tx) error {
	// Serialize sequence allocation and commit. A cursor could otherwise advance
	// past a higher, already visible ID before an earlier insert commits.
	if b.mysql || b.oracle {
		var singleton int
		return tx.QueryRowContext(ctx, `SELECT "singleton" FROM "message_broker_sqlite_identity" WHERE "singleton" = 1 FOR UPDATE`).Scan(&singleton)
	}
	_, err := tx.ExecContext(ctx, `LOCK TABLE message_broker_sqlite_messages IN SHARE ROW EXCLUSIVE MODE`)
	return err
}

func (b *Broker) insertMessage(ctx context.Context, db executor, stream string, kind int, value any, expiresAt *int64) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var payload any = body
	var expiry any = expiresAt
	if b.oracle {
		payload = goora.Blob{Data: body, Valid: true}
		if expiresAt == nil {
			expiry = nil
		} else {
			expiry = *expiresAt
		}
	}
	_, err = db.ExecContext(ctx, `INSERT INTO "message_broker_sqlite_messages" ("stream", "kind", "body", "expires_at") VALUES (?, ?, ?, ?)`, stream, kind, payload, expiry)
	return err
}
