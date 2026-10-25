package httpapi

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"

	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/conversation"
)

// handlerStore is intentionally test-only. Production wiring requires the
// PostgreSQL implementation and has no in-memory fallback.
type handlerStore struct {
	mu            sync.Mutex
	conversations map[string]conversation.Metadata
	owners        map[string]conversation.Owner
	turns         map[string][]conversation.Turn
	operations    map[string]handlerOperation
}

type handlerOperation struct {
	owner               conversation.Owner
	digest              string
	kind                conversation.Kind
	conversationID      string
	createdConversation bool
	token               string
	state               conversation.State
	response            conversation.Response
}

func newHandlerStore() *handlerStore {
	return &handlerStore{
		conversations: make(map[string]conversation.Metadata), owners: make(map[string]conversation.Owner),
		turns: make(map[string][]conversation.Turn), operations: make(map[string]handlerOperation),
	}
}

func (s *handlerStore) Ping(context.Context) error { return nil }

func (s *handlerStore) CreateConversation(_ context.Context, request conversation.CreateRequest) (conversation.OperationResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if result, ok := s.existing(request.Key, request.Owner, request.Digest, conversation.KindCreate); ok {
		return result, nil
	}
	item := s.addConversation(request.ConversationID, request.Owner)
	body, _ := json.Marshal(item)
	response := conversation.Response{Status: 201, Body: body}
	s.operations[request.Key] = handlerOperation{owner: request.Owner, digest: request.Digest, kind: conversation.KindCreate, conversationID: item.ID, state: conversation.StateSucceeded, response: response}
	return conversation.OperationResult{Disposition: conversation.Reserved, State: conversation.StateSucceeded, Response: response, ConversationID: item.ID}, nil
}

func (s *handlerStore) Reserve(_ context.Context, request conversation.OperationRequest) (conversation.OperationResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if result, ok := s.existing(request.Key, request.Owner, request.Digest, request.Kind); ok {
		return result, nil
	}
	conversationID := request.ConversationID
	created := false
	if request.Kind == conversation.KindChat && conversationID == "" {
		conversationID, created = request.NewConversationID, true
		s.addConversation(conversationID, request.Owner)
	}
	if request.Kind == conversation.KindChat {
		if owner, found := s.owners[conversationID]; !found || owner != request.Owner {
			return conversation.OperationResult{Disposition: conversation.NotFound}, nil
		}
		turns := s.turns[conversationID]
		sequence := int64(len(turns) + 1)
		s.turns[conversationID] = append(turns, conversation.Turn{
			Sequence: sequence, Message: request.Turn.Message, CardID: request.Turn.CardID,
			Revision: request.Turn.Revision, ContextVersion: request.Turn.ContextVersion,
			Status: "pending", CreatedAt: time.Now().UTC(),
		})
	}
	s.operations[request.Key] = handlerOperation{
		owner: request.Owner, digest: request.Digest, kind: request.Kind, conversationID: conversationID,
		createdConversation: created, token: "test-execution-token", state: conversation.StatePending,
		response: request.PendingResponse,
	}
	return conversation.OperationResult{Disposition: conversation.Reserved, State: conversation.StatePending, ConversationID: conversationID, ExecutionToken: "test-execution-token", CreatedConversation: created}, nil
}

func (s *handlerStore) Finalize(_ context.Context, key, token string, response conversation.Response, state conversation.State) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	operation, ok := s.operations[key]
	if !ok || operation.token != token || operation.state != conversation.StatePending {
		return false, nil
	}
	operation.state, operation.response = state, response
	s.operations[key] = operation
	if operation.kind == conversation.KindChat {
		turns := s.turns[operation.conversationID]
		if len(turns) > 0 {
			turns[len(turns)-1].Status = "completed"
			turns[len(turns)-1].Response = append(json.RawMessage(nil), response.Body...)
			s.turns[operation.conversationID] = turns
		}
	}
	return true, nil
}

func (s *handlerStore) Abort(_ context.Context, key, token string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	operation, ok := s.operations[key]
	if !ok || operation.token != token || operation.state != conversation.StatePending {
		return false, nil
	}
	delete(s.operations, key)
	if operation.kind == conversation.KindChat {
		turns := s.turns[operation.conversationID]
		if len(turns) > 0 {
			s.turns[operation.conversationID] = turns[:len(turns)-1]
		}
		if operation.createdConversation && len(s.turns[operation.conversationID]) == 0 {
			delete(s.conversations, operation.conversationID)
			delete(s.owners, operation.conversationID)
		}
	}
	return true, nil
}

func (s *handlerStore) Lookup(_ context.Context, key string, owner conversation.Owner, digest string, kind conversation.Kind) (conversation.OperationResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	result, _ := s.existing(key, owner, digest, kind)
	return result, nil
}

func (s *handlerStore) List(_ context.Context, owner conversation.Owner, cursor conversation.Cursor, limit int) ([]conversation.Metadata, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := make([]conversation.Metadata, 0)
	for id, item := range s.conversations {
		if s.owners[id] == owner && (cursor.ID == "" || item.CreatedAt.Before(cursor.CreatedAt) || item.CreatedAt.Equal(cursor.CreatedAt) && item.ID < cursor.ID) {
			items = append(items, item)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].CreatedAt.Equal(items[j].CreatedAt) {
			return items[i].ID > items[j].ID
		}
		return items[i].CreatedAt.After(items[j].CreatedAt)
	})
	more := len(items) > limit
	if more {
		items = items[:limit]
	}
	return items, more, nil
}

func (s *handlerStore) Get(_ context.Context, id string, owner conversation.Owner) (conversation.Metadata, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, found := s.conversations[id]
	return item, found && s.owners[id] == owner, nil
}

func (s *handlerStore) History(_ context.Context, id string, owner conversation.Owner, after int64, limit int, _ int64) (conversation.HistoryPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, found := s.conversations[id]
	if !found || s.owners[id] != owner {
		return conversation.HistoryPage{}, nil
	}
	page := conversation.HistoryPage{Conversation: item, Turns: []conversation.Turn{}}
	turns := s.turns[id]
	for _, turn := range turns {
		if turn.Sequence > after && len(page.Turns) < limit {
			page.Turns = append(page.Turns, turn)
		}
	}
	if len(turns) > 0 && page.Turns[len(page.Turns)-1].Sequence < turns[len(turns)-1].Sequence {
		sequence := page.Turns[len(page.Turns)-1].Sequence
		page.NextAfter = &sequence
	}
	return page, nil
}

func (s *handlerStore) existing(key string, owner conversation.Owner, digest string, kind conversation.Kind) (conversation.OperationResult, bool) {
	operation, ok := s.operations[key]
	if !ok {
		return conversation.OperationResult{}, false
	}
	if operation.owner != owner || operation.digest != digest || operation.kind != kind {
		return conversation.OperationResult{Disposition: conversation.Conflict}, true
	}
	result := conversation.OperationResult{
		Disposition: conversation.Replayed, State: operation.state, Response: operation.response,
		ConversationID: operation.conversationID, ExecutionToken: operation.token,
		CreatedConversation: operation.createdConversation,
	}
	if operation.state == conversation.StatePending {
		result.Disposition = conversation.WaitTimeout
	}
	return result, true
}

func (s *handlerStore) addConversation(id string, owner conversation.Owner) conversation.Metadata {
	item := conversation.Metadata{ID: id, CompanyID: owner.CompanyID, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	s.conversations[id], s.owners[id] = item, owner
	return item
}
