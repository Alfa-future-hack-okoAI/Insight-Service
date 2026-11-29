package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/conversation"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	migrationVersion = 2
	advisoryLockKey  = int64(0x494e5349474854)
)

var migrationFiles = []string{
	"migrations/0001_conversation_history.sql",
	"migrations/0002_conversation_timeline.sql",
}

//go:embed migrations/*.sql
var migrations embed.FS

type PoolConfig struct {
	MinConns int32
	MaxConns int32
	Timeout  time.Duration
}

type Postgres struct {
	pool *pgxpool.Pool
}

func Open(ctx context.Context, databaseURL string, limits PoolConfig) (*Postgres, error) {
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, errors.New("DATABASE_URL is invalid")
	}
	if limits.MinConns < 0 {
		limits.MinConns = 0
	}
	if limits.MaxConns < 1 {
		limits.MaxConns = 10
	}
	if limits.MinConns > limits.MaxConns {
		return nil, errors.New("database pool limits are invalid")
	}
	config.MinConns = limits.MinConns
	config.MaxConns = limits.MaxConns
	if limits.Timeout <= 0 {
		limits.Timeout = 3 * time.Second
	}
	config.ConnConfig.ConnectTimeout = limits.Timeout
	if config.ConnConfig.RuntimeParams == nil {
		config.ConnConfig.RuntimeParams = make(map[string]string)
	}
	statementTimeout := max(int64(1), limits.Timeout.Milliseconds())
	config.ConnConfig.RuntimeParams["statement_timeout"] = strconv.FormatInt(statementTimeout, 10)
	config.ConnConfig.RuntimeParams["lock_timeout"] = strconv.FormatInt(min(statementTimeout, int64(2000)), 10)
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, errors.New("database connection could not be configured")
	}
	result := &Postgres{pool: pool}
	if err := result.Migrate(ctx); err != nil {
		pool.Close()
		return nil, errors.New("database migration failed")
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, errors.New("database is unavailable")
	}
	return result, nil
}

func (p *Postgres) Close() { p.pool.Close() }

func (p *Postgres) Ping(ctx context.Context) error { return p.pool.Ping(ctx) }

func (p *Postgres) GetOrCreateDefault(ctx context.Context, owner conversation.Owner) (conversation.Metadata, error) {
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return conversation.Metadata{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := lockOwnerScope(ctx, tx, owner); err != nil {
		return conversation.Metadata{}, err
	}
	item, _, err := getOrCreateDefaultTx(ctx, tx, owner)
	if err != nil {
		return conversation.Metadata{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return conversation.Metadata{}, err
	}
	return item, nil
}

func (p *Postgres) ReleaseDigest(ctx context.Context, request conversation.DigestReleaseRequest) (conversation.DigestReleaseResult, error) {
	if request.MessageID == "" || request.Owner.CompanyID == "" || request.Owner.UserID == "" || request.Owner.Role == "" || len(request.Digest) == 0 || !json.Valid(request.Digest) {
		return conversation.DigestReleaseResult{}, errors.New("invalid digest release request")
	}
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return conversation.DigestReleaseResult{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "digest-message:"+request.MessageID); err != nil {
		return conversation.DigestReleaseResult{}, err
	}
	var existing conversation.DigestReleaseResult
	var companyID, userID, role string
	var sameDigest bool
	err = tx.QueryRow(ctx, `SELECT conversation_id::text, sequence, message_id::text, company_id::text,
		owner_user_id, owner_role, digest = $2::jsonb
		FROM digest_releases WHERE message_id=$1`, request.MessageID, string(request.Digest)).Scan(
		&existing.ConversationID, &existing.Sequence, &existing.MessageID, &companyID, &userID, &role, &sameDigest)
	if err == nil {
		if companyID != request.Owner.CompanyID || userID != request.Owner.UserID || role != request.Owner.Role || !sameDigest {
			return conversation.DigestReleaseResult{}, conversation.ErrDigestConflict
		}
		if err := tx.Commit(ctx); err != nil {
			return conversation.DigestReleaseResult{}, err
		}
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return conversation.DigestReleaseResult{}, err
	}
	if err := lockOwnerScope(ctx, tx, request.Owner); err != nil {
		return conversation.DigestReleaseResult{}, err
	}
	metadata, _, err := getOrCreateDefaultTx(ctx, tx, request.Owner)
	if err != nil {
		return conversation.DigestReleaseResult{}, err
	}
	var sequence int64
	err = tx.QueryRow(ctx, `UPDATE conversations
		SET next_sequence=next_sequence+1, updated_at=clock_timestamp()
		WHERE id=$1 AND company_id=$2 AND owner_user_id=$3 AND owner_role=$4
		RETURNING next_sequence-1`, metadata.ID, request.Owner.CompanyID, request.Owner.UserID, request.Owner.Role).Scan(&sequence)
	if err != nil {
		return conversation.DigestReleaseResult{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO digest_releases (
		message_id, conversation_id, company_id, owner_user_id, owner_role, sequence, digest
	) VALUES ($1,$2,$3,$4,$5,$6,$7::jsonb)`, request.MessageID, metadata.ID, request.Owner.CompanyID, request.Owner.UserID, request.Owner.Role, sequence, string(request.Digest)); err != nil {
		return conversation.DigestReleaseResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return conversation.DigestReleaseResult{}, err
	}
	return conversation.DigestReleaseResult{ConversationID: metadata.ID, Sequence: sequence, MessageID: request.MessageID}, nil
}

func lockOwnerScope(ctx context.Context, tx pgx.Tx, owner conversation.Owner) error {
	key := fmt.Sprintf("conversation-default:%d:%s%d:%s%d:%s", len(owner.CompanyID), owner.CompanyID, len(owner.UserID), owner.UserID, len(owner.Role), owner.Role)
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key)
	return err
}

func getOrCreateDefaultTx(ctx context.Context, tx pgx.Tx, owner conversation.Owner) (conversation.Metadata, bool, error) {
	var item conversation.Metadata
	err := tx.QueryRow(ctx, `SELECT c.id::text, c.company_id::text, c.created_at, c.updated_at
		FROM conversation_defaults d JOIN conversations c ON c.id=d.conversation_id
		WHERE d.company_id=$1 AND d.owner_user_id=$2 AND d.owner_role=$3`, owner.CompanyID, owner.UserID, owner.Role).
		Scan(&item.ID, &item.CompanyID, &item.CreatedAt, &item.UpdatedAt)
	if err == nil {
		return item, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return conversation.Metadata{}, false, err
	}
	err = tx.QueryRow(ctx, `SELECT id::text, company_id::text, created_at, updated_at
		FROM conversations WHERE company_id=$1 AND owner_user_id=$2 AND owner_role=$3
		ORDER BY updated_at DESC, created_at DESC, id DESC LIMIT 1 FOR UPDATE`, owner.CompanyID, owner.UserID, owner.Role).
		Scan(&item.ID, &item.CompanyID, &item.CreatedAt, &item.UpdatedAt)
	created := false
	if errors.Is(err, pgx.ErrNoRows) {
		id, idErr := newUUID()
		if idErr != nil {
			return conversation.Metadata{}, false, idErr
		}
		item, err = insertConversation(ctx, tx, id, owner)
		if err != nil {
			return conversation.Metadata{}, false, err
		}
		created = true
	} else if err != nil {
		return conversation.Metadata{}, false, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO conversation_defaults (company_id, owner_user_id, owner_role, conversation_id)
		VALUES ($1,$2,$3,$4)`, owner.CompanyID, owner.UserID, owner.Role, item.ID)
	if err != nil {
		return conversation.Metadata{}, false, err
	}
	return item, created, nil
}

func (p *Postgres) Timeline(ctx context.Context, id string, owner conversation.Owner, query conversation.TimelineQuery) (conversation.TimelinePage, error) {
	if query.Limit < 1 || query.Limit > 100 || query.MaxBytes < 1 || query.Sequence < 0 {
		return conversation.TimelinePage{}, errors.New("invalid timeline page bounds")
	}
	if query.Direction != conversation.TimelineLatest && query.Direction != conversation.TimelineAfter && query.Direction != conversation.TimelineBefore {
		return conversation.TimelinePage{}, errors.New("invalid timeline direction")
	}
	_, found, err := p.Get(ctx, id, owner)
	if err != nil {
		return conversation.TimelinePage{}, err
	}
	if !found {
		return conversation.TimelinePage{}, nil
	}
	if err := p.recoverExpiredTurns(ctx, id, owner); err != nil {
		return conversation.TimelinePage{}, err
	}
	filter := "WHERE sequence > $2"
	order := "ASC"
	switch query.Direction {
	case conversation.TimelineAfter:
	case conversation.TimelineBefore:
		filter = "WHERE sequence < $2"
		order = "DESC"
	case conversation.TimelineLatest:
		order = "DESC"
	}
	rows, err := p.pool.Query(ctx, `SELECT sequence, kind, turn, digest FROM (
		SELECT t.sequence, 'turn'::text AS kind,
			jsonb_strip_nulls(jsonb_build_object(
				'idempotency_key', o.idempotency_key::text,
				'message', t.message,
				'created_at', t.created_at,
				'status', t.status,
				'response', CASE WHEN o.state='succeeded' THEN convert_from(o.response_body, 'UTF8')::jsonb END
			)) AS turn,
			NULL::jsonb AS digest
		FROM chat_turns t JOIN operations o ON o.idempotency_key=t.operation_key
		WHERE t.conversation_id=$1
		UNION ALL
		SELECT d.sequence, 'digest'::text AS kind, NULL::jsonb AS turn, d.digest
		FROM digest_releases d WHERE d.conversation_id=$1
	) events `+filter+` ORDER BY sequence `+order+` LIMIT $3`, id, query.Sequence, query.Limit+1)
	if err != nil {
		return conversation.TimelinePage{}, err
	}
	defer rows.Close()
	page := conversation.TimelinePage{Items: make([]conversation.TimelineItem, 0, query.Limit)}
	for rows.Next() {
		var sequence int64
		var kind string
		var turnBody, digestBody []byte
		if err := rows.Scan(&sequence, &kind, &turnBody, &digestBody); err != nil {
			return conversation.TimelinePage{}, err
		}
		if len(page.Items) == query.Limit {
			page.HasMore = true
			break
		}
		item := conversation.TimelineItem{Kind: kind, Sequence: sequence}
		switch kind {
		case "turn":
			var turn conversation.TimelineTurn
			if err := json.Unmarshal(turnBody, &turn); err != nil {
				return conversation.TimelinePage{}, errors.New("stored timeline turn is invalid JSON")
			}
			item.Turn = &turn
		case "digest":
			if !json.Valid(digestBody) {
				return conversation.TimelinePage{}, errors.New("stored digest snapshot is invalid JSON")
			}
			item.Digest = append(json.RawMessage(nil), digestBody...)
		default:
			return conversation.TimelinePage{}, errors.New("stored timeline item has an unknown kind")
		}
		candidate := append(page.Items, item)
		encoded, err := encodeJSONNoEscape(candidate)
		if err != nil {
			return conversation.TimelinePage{}, err
		}
		if int64(len(encoded))+2048 > query.MaxBytes {
			if len(page.Items) == 0 {
				return conversation.TimelinePage{}, conversation.ErrTimelineItemTooLarge
			}
			page.HasMore = true
			break
		}
		page.Items = append(page.Items, item)
	}
	if err := rows.Err(); err != nil {
		return conversation.TimelinePage{}, err
	}
	if query.Direction == conversation.TimelineLatest || query.Direction == conversation.TimelineBefore {
		for left, right := 0, len(page.Items)-1; left < right; left, right = left+1, right-1 {
			page.Items[left], page.Items[right] = page.Items[right], page.Items[left]
		}
		page.HasOlder = page.HasMore
	} else if len(page.Items) > 0 {
		first := page.Items[0].Sequence
		err := p.pool.QueryRow(ctx, `SELECT
			EXISTS (SELECT 1 FROM chat_turns WHERE conversation_id=$1 AND sequence<$2)
			OR EXISTS (SELECT 1 FROM digest_releases WHERE conversation_id=$1 AND sequence<$2)`, id, first).Scan(&page.HasOlder)
		if err != nil {
			return conversation.TimelinePage{}, err
		}
	}
	return page, nil
}

func (p *Postgres) Migrate(ctx context.Context) error {
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, advisoryLockKey); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS insight_schema_migrations (
		version integer PRIMARY KEY,
		applied_at timestamptz NOT NULL DEFAULT clock_timestamp()
	)`); err != nil {
		return err
	}
	var current int
	err = tx.QueryRow(ctx, `SELECT version FROM insight_schema_migrations ORDER BY version DESC LIMIT 1`).Scan(&current)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if current > migrationVersion {
		return fmt.Errorf("database schema version %d is newer than this service", current)
	}
	if current == migrationVersion {
		return tx.Commit(ctx)
	}
	for version := current + 1; version <= migrationVersion; version++ {
		if version < 1 || version > len(migrationFiles) {
			return fmt.Errorf("migration %d is not available", version)
		}
		source, err := migrations.ReadFile(migrationFiles[version-1])
		if err != nil {
			return err
		}
		for _, statement := range strings.Split(string(source), ";") {
			statement = strings.TrimSpace(statement)
			if statement == "" {
				continue
			}
			if _, err := tx.Exec(ctx, statement); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO insight_schema_migrations (version) VALUES ($1)`, version); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (p *Postgres) CreateConversation(ctx context.Context, request conversation.CreateRequest) (conversation.OperationResult, error) {
	if err := validateCreateRequest(request); err != nil {
		return conversation.OperationResult{}, err
	}
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return conversation.OperationResult{}, err
	}
	_, inserted, err := p.insertOperation(ctx, tx, request.Key, request.Owner, request.Digest, conversation.KindCreate, request.ConversationID, true, request.PendingResponse, 30*time.Second)
	if err != nil {
		_ = tx.Rollback(context.Background())
		return conversation.OperationResult{}, err
	}
	if inserted {
		metadata, err := insertConversation(ctx, tx, request.ConversationID, request.Owner)
		if err != nil {
			_ = tx.Rollback(context.Background())
			return conversation.OperationResult{}, err
		}
		body, err := json.Marshal(metadata)
		if err != nil {
			_ = tx.Rollback(context.Background())
			return conversation.OperationResult{}, err
		}
		if _, err := tx.Exec(ctx, `UPDATE operations SET state='succeeded', completed_at=clock_timestamp(), http_status=201, response_body=$2 WHERE idempotency_key=$1`, request.Key, body); err != nil {
			_ = tx.Rollback(context.Background())
			return conversation.OperationResult{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return conversation.OperationResult{}, err
		}
		return conversation.OperationResult{Disposition: conversation.Reserved, State: conversation.StateSucceeded, Response: conversation.Response{Status: 201, Body: body}, ConversationID: metadata.ID, CreatedConversation: true}, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return conversation.OperationResult{}, err
	}
	return p.existingOperation(ctx, request.Key, request.Owner, request.Digest, conversation.KindCreate, request.Wait)
}

func (p *Postgres) Reserve(ctx context.Context, request conversation.OperationRequest) (conversation.OperationResult, error) {
	if err := validateOperationRequest(request); err != nil {
		return conversation.OperationResult{}, err
	}
	conversationID := request.ConversationID
	createdConversation := false
	if request.Kind == conversation.KindChat && conversationID == "" {
		conversationID = request.NewConversationID
		createdConversation = true
	}
	if request.Kind != conversation.KindChat {
		conversationID = ""
	}
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return conversation.OperationResult{}, err
	}
	result, inserted, err := p.insertOperation(ctx, tx, request.Key, request.Owner, request.Digest, request.Kind, conversationID, createdConversation, request.PendingResponse, request.Deadline)
	if err != nil {
		_ = tx.Rollback(context.Background())
		return conversation.OperationResult{}, err
	}
	if inserted {
		if request.Kind == conversation.KindChat {
			if createdConversation {
				if _, err := insertConversation(ctx, tx, conversationID, request.Owner); err != nil {
					_ = tx.Rollback(context.Background())
					return conversation.OperationResult{}, err
				}
			} else {
				var found bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (
					SELECT 1 FROM conversations WHERE id=$1 AND company_id=$2 AND owner_user_id=$3 AND owner_role=$4
					)`, request.ConversationID, request.Owner.CompanyID, request.Owner.UserID, request.Owner.Role).Scan(&found); err != nil {
					_ = tx.Rollback(context.Background())
					return conversation.OperationResult{}, err
				}
				if !found {
					_ = tx.Rollback(context.Background())
					return conversation.OperationResult{Disposition: conversation.NotFound}, nil
				}
			}
			var sequence int64
			if err := tx.QueryRow(ctx, `UPDATE conversations SET next_sequence=next_sequence+1, updated_at=clock_timestamp() WHERE id=$1 RETURNING next_sequence-1`, conversationID).Scan(&sequence); err != nil {
				_ = tx.Rollback(context.Background())
				return conversation.OperationResult{}, err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO chat_turns (conversation_id, sequence, message, card_id, revision, context_version, status, operation_key)
				VALUES ($1,$2,$3,$4,$5,$6,'pending',$7)`, conversationID, sequence, request.Turn.Message, request.Turn.CardID, request.Turn.Revision, request.Turn.ContextVersion, request.Key); err != nil {
				_ = tx.Rollback(context.Background())
				return conversation.OperationResult{}, err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return conversation.OperationResult{}, err
		}
		result.Disposition = conversation.Reserved
		result.ConversationID = conversationID
		result.CreatedConversation = createdConversation
		return result, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return conversation.OperationResult{}, err
	}
	return p.existingOperation(ctx, request.Key, request.Owner, request.Digest, request.Kind, request.Wait)
}

func (p *Postgres) insertOperation(ctx context.Context, tx pgx.Tx, key string, owner conversation.Owner, digest string, kind conversation.Kind, conversationID string, createdConversation bool, pending conversation.Response, deadline time.Duration) (conversation.OperationResult, bool, error) {
	token, err := newUUID()
	if err != nil {
		return conversation.OperationResult{}, false, err
	}
	if deadline <= 0 {
		deadline = 3 * time.Minute
	}
	var insertedKey string
	err = tx.QueryRow(ctx, `INSERT INTO operations (
		idempotency_key, owner_user_id, company_id, owner_role, request_digest, kind, conversation_id,
		created_conversation, state, execution_token, deadline_at, http_status, response_body
	) VALUES ($1,$2,$3,$4,$5,$6,NULLIF($7,'')::uuid,$8,'pending',$9,clock_timestamp()+($10*interval '1 second'),$11,$12)
	ON CONFLICT (idempotency_key) DO NOTHING RETURNING idempotency_key::text`, key, owner.UserID, owner.CompanyID, owner.Role, digest, string(kind), conversationID, createdConversation, token, deadline.Seconds(), pending.Status, pending.Body).Scan(&insertedKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return conversation.OperationResult{}, false, nil
	}
	if err != nil {
		return conversation.OperationResult{}, false, err
	}
	return conversation.OperationResult{Disposition: conversation.Reserved, State: conversation.StatePending, Response: pending, ConversationID: conversationID, ExecutionToken: token, CreatedConversation: createdConversation}, true, nil
}

func (p *Postgres) existingOperation(ctx context.Context, key string, owner conversation.Owner, digest string, kind conversation.Kind, wait time.Duration) (conversation.OperationResult, error) {
	deadline := time.Now().Add(wait)
	for {
		tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return conversation.OperationResult{}, err
		}
		var found operationRow
		err = tx.QueryRow(ctx, `SELECT owner_user_id, company_id::text, owner_role, request_digest, kind,
			COALESCE(conversation_id::text,''), created_conversation, state, execution_token::text,
			http_status, response_body, deadline_at <= clock_timestamp()
			FROM operations WHERE idempotency_key=$1 FOR UPDATE`, key).Scan(
			&found.userID, &found.companyID, &found.role, &found.digest, &found.kind, &found.conversationID,
			&found.createdConversation, &found.state, &found.executionToken, &found.status, &found.body, &found.expired)
		if errors.Is(err, pgx.ErrNoRows) {
			_ = tx.Rollback(context.Background())
			return conversation.OperationResult{Disposition: conversation.NotFound}, nil
		}
		if err != nil {
			_ = tx.Rollback(context.Background())
			return conversation.OperationResult{}, err
		}
		if found.userID != owner.UserID || found.companyID != owner.CompanyID || found.role != owner.Role || found.digest != digest || found.kind != string(kind) {
			_ = tx.Rollback(context.Background())
			return conversation.OperationResult{Disposition: conversation.Conflict}, nil
		}
		if found.state == string(conversation.StatePending) && found.expired {
			_, err = tx.Exec(ctx, `UPDATE operations SET state='outcome_unknown', completed_at=clock_timestamp()
				WHERE idempotency_key=$1 AND state='pending' AND deadline_at <= clock_timestamp()`, key)
			if err != nil {
				_ = tx.Rollback(context.Background())
				return conversation.OperationResult{}, err
			}
			if kind == conversation.KindChat {
				if _, err := tx.Exec(ctx, `UPDATE chat_turns SET status='outcome_unknown' WHERE operation_key=$1 AND status='pending'`, key); err != nil {
					_ = tx.Rollback(context.Background())
					return conversation.OperationResult{}, err
				}
			}
			found.state = string(conversation.StateOutcomeUnknown)
		}
		if err := tx.Commit(ctx); err != nil {
			return conversation.OperationResult{}, err
		}
		result := operationResult(found)
		if found.state != string(conversation.StatePending) {
			result.Disposition = conversation.Replayed
			return result, nil
		}
		if wait <= 0 || !time.Now().Before(deadline) {
			return conversation.OperationResult{Disposition: conversation.WaitTimeout, State: conversation.StatePending, Response: conversation.Response{Status: found.status, Body: append([]byte(nil), found.body...)}, ConversationID: found.conversationID, ExecutionToken: found.executionToken, CreatedConversation: found.createdConversation}, nil
		}
		remaining := time.Until(deadline)
		if remaining > 100*time.Millisecond {
			remaining = 100 * time.Millisecond
		}
		timer := time.NewTimer(remaining)
		select {
		case <-ctx.Done():
			timer.Stop()
			return conversation.OperationResult{Disposition: conversation.WaitTimeout, State: conversation.StatePending, Response: conversation.Response{Status: found.status, Body: append([]byte(nil), found.body...)}, ConversationID: found.conversationID, ExecutionToken: found.executionToken, CreatedConversation: found.createdConversation}, nil
		case <-timer.C:
		}
	}
}

type operationRow struct {
	userID, companyID, role, digest, kind, conversationID, state, executionToken string
	createdConversation, expired                                                 bool
	status                                                                       int
	body                                                                         []byte
}

func operationResult(row operationRow) conversation.OperationResult {
	state := conversation.State(row.state)
	return conversation.OperationResult{
		Disposition:         conversation.Replayed,
		State:               state,
		Response:            conversation.Response{Status: row.status, Body: append([]byte(nil), row.body...)},
		ConversationID:      row.conversationID,
		ExecutionToken:      row.executionToken,
		CreatedConversation: row.createdConversation,
	}
}

func (p *Postgres) Finalize(ctx context.Context, key, executionToken string, response conversation.Response, state conversation.State) (bool, error) {
	if state != conversation.StateSucceeded && state != conversation.StateOutcomeUnknown {
		return false, errors.New("invalid terminal operation state")
	}
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var kind string
	var expired bool
	if err := tx.QueryRow(ctx, `SELECT kind, deadline_at <= clock_timestamp() FROM operations WHERE idempotency_key=$1 AND execution_token=$2 AND state='pending' FOR UPDATE`, key, executionToken).Scan(&kind, &expired); errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	command, err := tx.Exec(ctx, `UPDATE operations SET state=$3, completed_at=clock_timestamp(), http_status=$4, response_body=$5
		WHERE idempotency_key=$1 AND execution_token=$2 AND state='pending' AND deadline_at > clock_timestamp()`, key, executionToken, string(state), response.Status, response.Body)
	if err != nil || command.RowsAffected() != 1 {
		if err != nil {
			return false, err
		}
		if expired || command.RowsAffected() == 0 {
			if err := markOutcomeUnknown(ctx, tx, key, kind); err != nil {
				return false, err
			}
			if err := tx.Commit(ctx); err != nil {
				return false, err
			}
		}
		return false, nil
	}
	if kind == string(conversation.KindChat) {
		turnStatus := "completed"
		if state == conversation.StateOutcomeUnknown {
			turnStatus = "outcome_unknown"
		}
		if _, err := tx.Exec(ctx, `UPDATE chat_turns SET status=$2 WHERE operation_key=$1`, key, turnStatus); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func (p *Postgres) Abort(ctx context.Context, key, executionToken string) (bool, error) {
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var conversationID string
	var created bool
	var kind string
	var expired bool
	err = tx.QueryRow(ctx, `SELECT COALESCE(conversation_id::text,''), created_conversation, kind, deadline_at <= clock_timestamp() FROM operations
		WHERE idempotency_key=$1 AND execution_token=$2 AND state='pending' FOR UPDATE`, key, executionToken).Scan(&conversationID, &created, &kind, &expired)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if expired {
		if err := markOutcomeUnknown(ctx, tx, key, kind); err != nil {
			return false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return false, err
		}
		return false, nil
	}
	command, err := tx.Exec(ctx, `DELETE FROM operations WHERE idempotency_key=$1 AND execution_token=$2 AND state='pending'
		AND deadline_at > clock_timestamp()`, key, executionToken)
	if err != nil {
		return false, err
	}
	if command.RowsAffected() != 1 {
		if err := markOutcomeUnknown(ctx, tx, key, kind); err != nil {
			return false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return false, err
		}
		return false, nil
	}
	if created && conversationID != "" {
		if _, err := tx.Exec(ctx, `DELETE FROM conversations c WHERE id=$1 AND NOT EXISTS (SELECT 1 FROM chat_turns t WHERE t.conversation_id=c.id)`, conversationID); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func markOutcomeUnknown(ctx context.Context, tx pgx.Tx, key, kind string) error {
	if _, err := tx.Exec(ctx, `UPDATE operations SET state='outcome_unknown', completed_at=clock_timestamp()
		WHERE idempotency_key=$1 AND state='pending' AND deadline_at <= clock_timestamp()`, key); err != nil {
		return err
	}
	if kind == string(conversation.KindChat) {
		if _, err := tx.Exec(ctx, `UPDATE chat_turns SET status='outcome_unknown' WHERE operation_key=$1 AND status='pending'`, key); err != nil {
			return err
		}
	}
	return nil
}

func (p *Postgres) Lookup(ctx context.Context, key string, owner conversation.Owner, digest string, kind conversation.Kind) (conversation.OperationResult, error) {
	return p.existingOperation(ctx, key, owner, digest, kind, 0)
}

func (p *Postgres) List(ctx context.Context, owner conversation.Owner, cursor conversation.Cursor, limit int) ([]conversation.Metadata, bool, error) {
	if limit < 1 || limit > 100 {
		return nil, false, errors.New("invalid conversation page size")
	}
	var rows pgx.Rows
	var err error
	if cursor.ID == "" {
		rows, err = p.pool.Query(ctx, `SELECT id::text, company_id::text, created_at, updated_at FROM conversations
			WHERE owner_user_id=$1 AND company_id=$2 AND owner_role=$3
			ORDER BY created_at DESC, id DESC LIMIT $4`, owner.UserID, owner.CompanyID, owner.Role, limit+1)
	} else {
		rows, err = p.pool.Query(ctx, `SELECT id::text, company_id::text, created_at, updated_at FROM conversations
			WHERE owner_user_id=$1 AND company_id=$2 AND owner_role=$3
			AND (created_at,id) < ($4,$5::uuid)
			ORDER BY created_at DESC, id DESC LIMIT $6`, owner.UserID, owner.CompanyID, owner.Role, cursor.CreatedAt, cursor.ID, limit+1)
	}
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	items := make([]conversation.Metadata, 0, limit)
	more := false
	for rows.Next() {
		var item conversation.Metadata
		if err := rows.Scan(&item.ID, &item.CompanyID, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return nil, false, err
		}
		if len(items) == limit {
			more = true
			break
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return items, more, nil
}

func (p *Postgres) Get(ctx context.Context, id string, owner conversation.Owner) (conversation.Metadata, bool, error) {
	var item conversation.Metadata
	err := p.pool.QueryRow(ctx, `SELECT id::text, company_id::text, created_at, updated_at FROM conversations
		WHERE id=$1 AND company_id=$2 AND owner_user_id=$3 AND owner_role=$4`, id, owner.CompanyID, owner.UserID, owner.Role).
		Scan(&item.ID, &item.CompanyID, &item.CreatedAt, &item.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return conversation.Metadata{}, false, nil
	}
	return item, err == nil, err
}

func (p *Postgres) History(ctx context.Context, id string, owner conversation.Owner, afterSequence int64, limit int, maxBytes int64) (conversation.HistoryPage, error) {
	if afterSequence < 0 || limit < 1 || limit > 100 || maxBytes < 1 {
		return conversation.HistoryPage{}, errors.New("invalid history page bounds")
	}
	metadata, found, err := p.Get(ctx, id, owner)
	if err != nil {
		return conversation.HistoryPage{}, err
	}
	if !found {
		return conversation.HistoryPage{}, nil
	}
	if err := p.recoverExpiredTurns(ctx, id, owner); err != nil {
		return conversation.HistoryPage{}, err
	}
	page := conversation.HistoryPage{Conversation: metadata, Turns: make([]conversation.Turn, 0, limit)}
	rows, err := p.pool.Query(ctx, `WITH candidates AS MATERIALIZED (
		SELECT t.sequence, t.message, t.card_id, t.revision, t.context_version, t.status, t.created_at,
			o.state, o.idempotency_key, o.response_bytes
		FROM chat_turns t JOIN operations o ON o.idempotency_key=t.operation_key
		WHERE t.conversation_id=$1 AND t.sequence>$2
		ORDER BY t.sequence ASC LIMIT $3
	), sized AS (
		SELECT *, row_number() OVER (ORDER BY sequence) AS page_number,
			sum(octet_length(message) + CASE WHEN state='pending' THEN 0 ELSE response_bytes END + 512)
				OVER (ORDER BY sequence) AS cumulative_bytes
		FROM candidates
	), selected AS MATERIALIZED (
		SELECT * FROM sized
		WHERE page_number = $4 + 1 OR page_number = 1 OR cumulative_bytes <= $5 OR
			(page_number <= $4 AND cumulative_bytes > $5 AND page_number = (SELECT min(page_number) FROM sized WHERE cumulative_bytes > $5 AND page_number <= $4))
	)
	SELECT s.sequence, s.message, s.card_id, s.revision, s.context_version, s.status, s.created_at, s.state,
		CASE WHEN s.page_number <= $4 AND (s.page_number = 1 OR s.cumulative_bytes <= $5)
			THEN CASE WHEN s.state='pending' THEN NULL ELSE o.response_body END ELSE NULL END,
		s.page_number, s.cumulative_bytes
	FROM selected s JOIN operations o ON o.idempotency_key=s.idempotency_key
	ORDER BY s.sequence`, id, afterSequence, limit+1, limit, maxBytes)
	if err != nil {
		return conversation.HistoryPage{}, err
	}
	defer rows.Close()
	more := false
	for rows.Next() {
		var turn conversation.Turn
		var state string
		var body []byte
		var pageNumber int
		var cumulativeBytes int64
		if err := rows.Scan(&turn.Sequence, &turn.Message, &turn.CardID, &turn.Revision, &turn.ContextVersion, &turn.Status, &turn.CreatedAt, &state, &body, &pageNumber, &cumulativeBytes); err != nil {
			return conversation.HistoryPage{}, err
		}
		if pageNumber > limit {
			more = true
			break
		}
		if pageNumber > 1 && cumulativeBytes > maxBytes {
			more = true
			break
		}
		if pageNumber > len(page.Turns)+1 {
			more = true
			break
		}
		if state != string(conversation.StatePending) {
			if body == nil {
				more = true
				break
			}
			if !json.Valid(body) {
				return conversation.HistoryPage{}, errors.New("stored chat response is invalid JSON")
			}
			turn.Response = json.RawMessage(append([]byte(nil), body...))
		}
		page.Turns = append(page.Turns, turn)
		encoded, err := encodeJSONNoEscape(page)
		if err != nil {
			return conversation.HistoryPage{}, err
		}
		if int64(len(encoded)) > maxBytes {
			page.Turns = page.Turns[:len(page.Turns)-1]
			if len(page.Turns) == 0 {
				return conversation.HistoryPage{}, conversation.ErrHistoryItemTooLarge
			}
			more = true
			break
		}
	}
	if err := rows.Err(); err != nil {
		return conversation.HistoryPage{}, err
	}
	if more && len(page.Turns) > 0 {
		sequence := page.Turns[len(page.Turns)-1].Sequence
		page.NextAfter = &sequence
	}
	encoded, err := encodeJSONNoEscape(page)
	if err != nil {
		return conversation.HistoryPage{}, err
	}
	for int64(len(encoded)) > maxBytes && len(page.Turns) > 0 {
		if len(page.Turns) == 1 {
			return conversation.HistoryPage{}, conversation.ErrHistoryItemTooLarge
		}
		page.Turns = page.Turns[:len(page.Turns)-1]
		sequence := page.Turns[len(page.Turns)-1].Sequence
		page.NextAfter = &sequence
		encoded, err = encodeJSONNoEscape(page)
		if err != nil {
			return conversation.HistoryPage{}, err
		}
	}
	if int64(len(encoded)) > maxBytes {
		return conversation.HistoryPage{}, conversation.ErrHistoryItemTooLarge
	}
	return page, nil
}

// PriorChatHistory reads only completed user/assistant pairs before the chat
// operation that reserved the current turn. The reservation key gives the
// cutoff a stable sequence even if later turns are reserved concurrently.
func (p *Postgres) PriorChatHistory(ctx context.Context, id string, owner conversation.Owner, operationKey string, limit int) ([]conversation.ChatHistoryPair, error) {
	if limit < 1 || limit > conversation.MaxChatHistoryPairs {
		return nil, errors.New("invalid chat history limit")
	}
	var beforeSequence int64
	err := p.pool.QueryRow(ctx, `SELECT t.sequence
		FROM chat_turns t
		JOIN operations current_operation ON current_operation.idempotency_key=t.operation_key
		JOIN conversations c ON c.id=t.conversation_id
		WHERE t.operation_key=$1 AND t.conversation_id=$2
			AND c.company_id=$3 AND c.owner_user_id=$4 AND c.owner_role=$5
			AND current_operation.kind='chat' AND current_operation.state='pending' AND t.status='pending'`,
		operationKey, id, owner.CompanyID, owner.UserID, owner.Role).Scan(&beforeSequence)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errors.New("reserved chat turn not found")
	}
	if err != nil {
		return nil, err
	}
	rows, err := p.pool.Query(ctx, `SELECT left(t.message, 4000),
			left(convert_from(o.response_body, 'UTF8')::jsonb ->> 'content', 4000)
		FROM chat_turns t
		JOIN operations o ON o.idempotency_key=t.operation_key
		JOIN conversations c ON c.id=t.conversation_id
		WHERE t.conversation_id=$1 AND c.company_id=$2 AND c.owner_user_id=$3 AND c.owner_role=$4
			AND t.sequence<$5 AND t.status='completed' AND o.kind='chat' AND o.state='succeeded'
			AND jsonb_typeof(convert_from(o.response_body, 'UTF8')::jsonb -> 'content')='string'
		ORDER BY t.sequence DESC LIMIT $6`,
		id, owner.CompanyID, owner.UserID, owner.Role, beforeSequence, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pairs := make([]conversation.ChatHistoryPair, 0, limit)
	for rows.Next() {
		var pair conversation.ChatHistoryPair
		if err := rows.Scan(&pair.UserMessage, &pair.AssistantMessage); err != nil {
			return nil, err
		}
		pairs = append(pairs, pair)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for left, right := 0, len(pairs)-1; left < right; left, right = left+1, right-1 {
		pairs[left], pairs[right] = pairs[right], pairs[left]
	}
	return pairs, nil
}

// recoverExpiredTurns makes abandoned operations visible to history without
// restarting their ML calls. The operation and transcript status transition in
// one transaction, scoped to the already-authorized owner.
func (p *Postgres) recoverExpiredTurns(ctx context.Context, conversationID string, owner conversation.Owner) error {
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(ctx, `WITH expired AS MATERIALIZED (
		SELECT o.idempotency_key
		FROM operations o
		JOIN chat_turns t ON t.operation_key=o.idempotency_key
		JOIN conversations c ON c.id=t.conversation_id
		WHERE c.id=$1 AND c.company_id=$2 AND c.owner_user_id=$3 AND c.owner_role=$4
			AND o.kind='chat' AND o.state='pending' AND o.deadline_at <= clock_timestamp()
			AND t.status='pending'
		FOR UPDATE OF o SKIP LOCKED
	), changed AS (
		UPDATE operations o SET state='outcome_unknown', completed_at=clock_timestamp()
		FROM expired e
		WHERE o.idempotency_key=e.idempotency_key AND o.state='pending' AND o.deadline_at <= clock_timestamp()
		RETURNING o.idempotency_key
	)
	UPDATE chat_turns t SET status='outcome_unknown'
	FROM changed c
	WHERE t.operation_key=c.idempotency_key AND t.status='pending'`, conversationID, owner.CompanyID, owner.UserID, owner.Role)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func insertConversation(ctx context.Context, tx pgx.Tx, id string, owner conversation.Owner) (conversation.Metadata, error) {
	var item conversation.Metadata
	err := tx.QueryRow(ctx, `INSERT INTO conversations (id, company_id, owner_user_id, owner_role)
		VALUES ($1,$2,$3,$4) RETURNING id::text, company_id::text, created_at, updated_at`, id, owner.CompanyID, owner.UserID, owner.Role).
		Scan(&item.ID, &item.CompanyID, &item.CreatedAt, &item.UpdatedAt)
	return item, err
}

func encodeJSONNoEscape(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func validateCreateRequest(request conversation.CreateRequest) error {
	if request.Key == "" || request.Owner.UserID == "" || request.Owner.CompanyID == "" || request.Owner.Role == "" || request.Digest == "" || request.ConversationID == "" || request.PendingResponse.Status != 504 || len(request.PendingResponse.Body) == 0 {
		return errors.New("invalid conversation creation request")
	}
	return nil
}

func validateOperationRequest(request conversation.OperationRequest) error {
	if request.Key == "" || request.Owner.UserID == "" || request.Owner.CompanyID == "" || request.Owner.Role == "" || request.Digest == "" || request.Deadline <= 0 || request.Wait < 0 || request.PendingResponse.Status != 504 || len(request.PendingResponse.Body) == 0 {
		return errors.New("invalid durable operation request")
	}
	switch request.Kind {
	case conversation.KindChat:
		if request.Turn == nil || request.Turn.Message == "" || request.ConversationID == "" && request.NewConversationID == "" {
			return errors.New("invalid chat operation request")
		}
	case conversation.KindReanalyze:
		if request.Turn != nil {
			return errors.New("invalid reanalysis operation request")
		}
	default:
		return errors.New("unsupported operation kind")
	}
	return nil
}

func newUUID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	value[6] = value[6]&0x0f | 0x40
	value[8] = value[8]&0x3f | 0x80
	encoded := hex.EncodeToString(value[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s", encoded[:8], encoded[8:12], encoded[12:16], encoded[16:20], encoded[20:]), nil
}
