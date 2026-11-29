package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

var ErrHistoryItemTooLarge = errors.New("a single history turn exceeds the configured response limit")
var ErrTimelineItemTooLarge = errors.New("a single timeline item exceeds the configured response limit")
var ErrDigestConflict = errors.New("digest message ID was already released with a different payload")

type Owner struct {
	UserID    string
	CompanyID string
	Role      string
}

type Metadata struct {
	ID        string    `json:"conversation_id"`
	CompanyID string    `json:"company_id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type TurnInput struct {
	Message        string
	CardID         *string
	Revision       *int64
	ContextVersion *string
}

type Turn struct {
	Sequence       int64           `json:"sequence"`
	Message        string          `json:"message"`
	CardID         *string         `json:"card_id,omitempty"`
	Revision       *int64          `json:"revision,omitempty"`
	ContextVersion *string         `json:"context_version,omitempty"`
	Status         string          `json:"status"`
	CreatedAt      time.Time       `json:"created_at"`
	Response       json.RawMessage `json:"response,omitempty"`
}

type Cursor struct {
	CreatedAt time.Time
	ID        string
}

type Page struct {
	Items      []Metadata `json:"items"`
	NextCursor string     `json:"next_cursor,omitempty"`
}

type HistoryPage struct {
	Conversation Metadata `json:"conversation"`
	Turns        []Turn   `json:"turns"`
	NextAfter    *int64   `json:"next_after_sequence,omitempty"`
}

type ChatHistoryPair struct {
	UserMessage      string
	AssistantMessage string
}

const MaxChatHistoryPairs = 10

type TimelineTurn struct {
	IdempotencyKey string          `json:"idempotency_key"`
	Message        string          `json:"message"`
	CreatedAt      time.Time       `json:"created_at"`
	Status         string          `json:"status"`
	Response       json.RawMessage `json:"response,omitempty"`
}

type TimelineItem struct {
	Kind     string          `json:"kind"`
	Sequence int64           `json:"sequence"`
	Turn     *TimelineTurn   `json:"turn,omitempty"`
	Digest   json.RawMessage `json:"digest,omitempty"`
}

type TimelineDirection string

const (
	TimelineLatest TimelineDirection = "latest"
	TimelineAfter  TimelineDirection = "after"
	TimelineBefore TimelineDirection = "before"
)

type TimelineQuery struct {
	Direction TimelineDirection
	Sequence  int64
	Limit     int
	MaxBytes  int64
}

type TimelinePage struct {
	Items    []TimelineItem
	HasMore  bool
	HasOlder bool
}

type DigestReleaseRequest struct {
	MessageID string
	Owner     Owner
	Digest    json.RawMessage
}

type DigestReleaseResult struct {
	ConversationID string `json:"conversation_id"`
	Sequence       int64  `json:"sequence"`
	MessageID      string `json:"messageId"`
}

type Kind string

const (
	KindCreate    Kind = "create_conversation"
	KindChat      Kind = "chat"
	KindReanalyze Kind = "reanalyze"
)

type State string

const (
	StatePending        State = "pending"
	StateSucceeded      State = "succeeded"
	StateOutcomeUnknown State = "outcome_unknown"
)

type Disposition uint8

const (
	Reserved Disposition = iota
	Replayed
	Conflict
	NotFound
	WaitTimeout
)

type Response struct {
	Status int
	Body   []byte
}

type OperationResult struct {
	Disposition         Disposition
	State               State
	Response            Response
	ConversationID      string
	ExecutionToken      string
	CreatedConversation bool
}

type OperationRequest struct {
	Key               string
	Owner             Owner
	Digest            string
	Kind              Kind
	ConversationID    string
	NewConversationID string
	Turn              *TurnInput
	Deadline          time.Duration
	Wait              time.Duration
	PendingResponse   Response
}

type CreateRequest struct {
	Key             string
	Owner           Owner
	Digest          string
	ConversationID  string
	Wait            time.Duration
	PendingResponse Response
}

type ConversationStore interface {
	Ping(context.Context) error
	CreateConversation(context.Context, CreateRequest) (OperationResult, error)
	GetOrCreateDefault(context.Context, Owner) (Metadata, error)
	ReleaseDigest(context.Context, DigestReleaseRequest) (DigestReleaseResult, error)
	Timeline(context.Context, string, Owner, TimelineQuery) (TimelinePage, error)
	Reserve(context.Context, OperationRequest) (OperationResult, error)
	Finalize(context.Context, string, string, Response, State) (bool, error)
	Abort(context.Context, string, string) (bool, error)
	Lookup(context.Context, string, Owner, string, Kind) (OperationResult, error)
	List(context.Context, Owner, Cursor, int) ([]Metadata, bool, error)
	Get(context.Context, string, Owner) (Metadata, bool, error)
	History(context.Context, string, Owner, int64, int, int64) (HistoryPage, error)
	// PriorChatHistory returns at most limit completed pairs before the reserved
	// turn identified by operationKey, in chronological order.
	PriorChatHistory(context.Context, string, Owner, string, int) ([]ChatHistoryPair, error)
}
