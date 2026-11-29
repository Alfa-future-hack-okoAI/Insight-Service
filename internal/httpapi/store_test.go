package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/conversation"
)

// handlerStore is intentionally test-only. Production wiring requires the
// PostgreSQL implementation and has no in-memory fallback.
type handlerStore struct {
	mu                sync.Mutex
	defaultCalls      int
	timelineCalls     int
	historyCalls      int
	conversations     map[string]conversation.Metadata
	owners            map[string]conversation.Owner
	turns             map[string][]conversation.Turn
	operations        map[string]handlerOperation
	defaults          map[conversation.Owner]string
	digests           map[string]handlerDigestRelease
	nextSequence      map[string]int64
	priorHistoryCalls int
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
	sequence            int64
}

type handlerDigestRelease struct {
	owner  conversation.Owner
	result conversation.DigestReleaseResult
	body   json.RawMessage
	item   conversation.TimelineItem
}

func newHandlerStore() *handlerStore {
	return &handlerStore{
		conversations: make(map[string]conversation.Metadata), owners: make(map[string]conversation.Owner),
		turns: make(map[string][]conversation.Turn), operations: make(map[string]handlerOperation),
		defaults: make(map[conversation.Owner]string), digests: make(map[string]handlerDigestRelease),
		nextSequence: make(map[string]int64),
	}
}

func (s *handlerStore) Ping(context.Context) error { return nil }

func (s *handlerStore) GetOrCreateDefault(_ context.Context, owner conversation.Owner) (conversation.Metadata, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.defaultCalls++
	return s.getOrCreateDefaultLocked(owner)
}

func (s *handlerStore) getOrCreateDefaultLocked(owner conversation.Owner) (conversation.Metadata, error) {
	if id := s.defaults[owner]; id != "" {
		return s.conversations[id], nil
	}
	var latest conversation.Metadata
	for id, item := range s.conversations {
		if s.owners[id] != owner {
			continue
		}
		if latest.ID == "" || item.UpdatedAt.After(latest.UpdatedAt) || item.UpdatedAt.Equal(latest.UpdatedAt) && (item.CreatedAt.After(latest.CreatedAt) || item.CreatedAt.Equal(latest.CreatedAt) && item.ID > latest.ID) {
			latest = item
		}
	}
	if latest.ID == "" {
		id, err := newRequestID()
		if err != nil {
			return conversation.Metadata{}, err
		}
		latest = s.addConversation(id, owner)
	}
	s.defaults[owner] = latest.ID
	return latest, nil
}

func (s *handlerStore) ReleaseDigest(_ context.Context, request conversation.DigestReleaseRequest) (conversation.DigestReleaseResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, found := s.digests[request.MessageID]; found {
		if existing.owner != request.Owner || string(existing.body) != string(request.Digest) {
			return conversation.DigestReleaseResult{}, conversation.ErrDigestConflict
		}
		return existing.result, nil
	}
	metadata, err := s.getOrCreateDefaultLocked(request.Owner)
	if err != nil {
		return conversation.DigestReleaseResult{}, err
	}
	sequence := s.nextSequence[metadata.ID]
	if sequence < 1 {
		sequence = 1
	}
	s.nextSequence[metadata.ID] = sequence + 1
	metadata.UpdatedAt = time.Now().UTC()
	s.conversations[metadata.ID] = metadata
	result := conversation.DigestReleaseResult{ConversationID: metadata.ID, Sequence: sequence, MessageID: request.MessageID}
	s.digests[request.MessageID] = handlerDigestRelease{
		owner: request.Owner, result: result, body: append(json.RawMessage(nil), request.Digest...),
		item: conversation.TimelineItem{Kind: "digest", Sequence: sequence, Digest: append(json.RawMessage(nil), request.Digest...)},
	}
	return result, nil
}

func (s *handlerStore) Timeline(_ context.Context, id string, owner conversation.Owner, query conversation.TimelineQuery) (conversation.TimelinePage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.timelineCalls++
	if _, found := s.conversations[id]; !found || s.owners[id] != owner {
		return conversation.TimelinePage{}, nil
	}
	items := make([]conversation.TimelineItem, 0, len(s.turns[id])+len(s.digests))
	for _, turn := range s.turns[id] {
		var operationKey string
		var operation handlerOperation
		for key, candidate := range s.operations {
			if candidate.conversationID == id && candidate.sequence == turn.Sequence && candidate.kind == conversation.KindChat {
				operationKey, operation = key, candidate
				break
			}
		}
		response := json.RawMessage(nil)
		if operation.state == conversation.StateSucceeded {
			response = append(json.RawMessage(nil), operation.response.Body...)
		}
		items = append(items, conversation.TimelineItem{
			Kind: "turn", Sequence: turn.Sequence,
			Turn: &conversation.TimelineTurn{
				IdempotencyKey: operationKey, Message: turn.Message, CreatedAt: turn.CreatedAt,
				Status: turn.Status, Response: response,
			},
		})
	}
	for _, digest := range s.digests {
		if digest.result.ConversationID == id {
			item := digest.item
			item.Digest = append(json.RawMessage(nil), item.Digest...)
			items = append(items, item)
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Sequence < items[j].Sequence })
	filtered := make([]conversation.TimelineItem, 0, len(items))
	for _, item := range items {
		switch query.Direction {
		case conversation.TimelineAfter:
			if item.Sequence > query.Sequence {
				filtered = append(filtered, item)
			}
		case conversation.TimelineBefore:
			if item.Sequence < query.Sequence {
				filtered = append(filtered, item)
			}
		default:
			filtered = append(filtered, item)
		}
	}
	page := conversation.TimelinePage{}
	if query.Direction == conversation.TimelineLatest {
		page.HasMore = len(filtered) > query.Limit
		if page.HasMore {
			filtered = filtered[len(filtered)-query.Limit:]
		}
	} else if query.Direction == conversation.TimelineBefore {
		page.HasMore = len(filtered) > query.Limit
		if page.HasMore {
			filtered = filtered[len(filtered)-query.Limit:]
		}
	} else if len(filtered) > query.Limit {
		page.HasMore = true
		filtered = filtered[:query.Limit]
	}
	page.Items = append(page.Items, filtered...)
	if query.Direction != conversation.TimelineAfter {
		page.HasOlder = page.HasMore
	} else if len(page.Items) > 0 {
		for _, item := range items {
			if item.Sequence < page.Items[0].Sequence {
				page.HasOlder = true
				break
			}
		}
	}
	return page, nil
}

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
	var sequence int64
	if request.Kind == conversation.KindChat {
		if owner, found := s.owners[conversationID]; !found || owner != request.Owner {
			return conversation.OperationResult{Disposition: conversation.NotFound}, nil
		}
		turns := s.turns[conversationID]
		sequence = s.nextSequence[conversationID]
		if sequence < 1 {
			sequence = 1
		}
		s.nextSequence[conversationID] = sequence + 1
		s.turns[conversationID] = append(turns, conversation.Turn{
			Sequence: sequence, Message: request.Turn.Message, CardID: request.Turn.CardID,
			Revision: request.Turn.Revision, ContextVersion: request.Turn.ContextVersion,
			Status: "pending", CreatedAt: time.Now().UTC(),
		})
	}
	s.operations[request.Key] = handlerOperation{
		owner: request.Owner, digest: request.Digest, kind: request.Kind, conversationID: conversationID,
		createdConversation: created, token: "test-execution-token", state: conversation.StatePending,
		response: request.PendingResponse, sequence: sequence,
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
		for index := range turns {
			if turns[index].Sequence != operation.sequence {
				continue
			}
			turns[index].Status = "completed"
			if state == conversation.StateOutcomeUnknown {
				turns[index].Status = "outcome_unknown"
			} else {
				turns[index].Response = append(json.RawMessage(nil), response.Body...)
			}
			s.turns[operation.conversationID] = turns
			break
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
	s.historyCalls++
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

func (s *handlerStore) PriorChatHistory(_ context.Context, id string, owner conversation.Owner, operationKey string, limit int) ([]conversation.ChatHistoryPair, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.priorHistoryCalls++
	if limit < 1 || limit > conversation.MaxChatHistoryPairs {
		return nil, errors.New("invalid chat history limit")
	}
	current, found := s.operations[operationKey]
	if !found || current.kind != conversation.KindChat || current.state != conversation.StatePending || current.conversationID != id || current.owner != owner {
		return nil, errors.New("reserved chat turn not found")
	}
	if s.owners[id] != owner {
		return nil, errors.New("conversation not found")
	}
	pairs := make([]conversation.ChatHistoryPair, 0, limit)
	for _, turn := range s.turns[id] {
		if turn.Sequence >= current.sequence || turn.Status != "completed" || len(turn.Response) == 0 {
			continue
		}
		var response struct {
			Content *string `json:"content"`
		}
		if err := json.Unmarshal(turn.Response, &response); err != nil {
			return nil, err
		}
		if response.Content == nil {
			continue
		}
		pairs = append(pairs, conversation.ChatHistoryPair{UserMessage: turn.Message, AssistantMessage: *response.Content})
	}
	if len(pairs) > limit {
		pairs = pairs[len(pairs)-limit:]
	}
	return pairs, nil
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
	if s.nextSequence[id] < 1 {
		s.nextSequence[id] = 1
	}
	return item
}
