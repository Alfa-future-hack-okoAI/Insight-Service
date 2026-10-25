package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

var ErrHistoryItemTooLarge = errors.New("a single history turn exceeds the configured response limit")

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
	Reserve(context.Context, OperationRequest) (OperationResult, error)
	Finalize(context.Context, string, string, Response, State) (bool, error)
	Abort(context.Context, string, string) (bool, error)
	Lookup(context.Context, string, Owner, string, Kind) (OperationResult, error)
	List(context.Context, Owner, Cursor, int) ([]Metadata, bool, error)
	Get(context.Context, string, Owner) (Metadata, bool, error)
	History(context.Context, string, Owner, int64, int, int64) (HistoryPage, error)
}
