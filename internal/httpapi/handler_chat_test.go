package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/app"
	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/bi"
	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/conversation"
	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/ml"
)

const (
	chatCompanyID = "00000000-0000-4000-8000-000000000001"
	chatUserID    = "00000000-0000-4000-8000-000000000002"
	chatContext   = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	chatCardID    = "opaque:1"
	chatKey       = "10000000-0000-4000-8000-000000000001"
)

type chatBI struct {
	feed           bi.FeedResult
	card           bi.CardResult
	snapshot       json.RawMessage
	feedErr        error
	feedCalls      int
	cardCalls      int
	contextCalls   int
	lastFeedParams bi.FeedParams
	lastCardID     string
	lastRevision   *int64
	lastToken      string
}

func newChatBI() *chatBI {
	feedRaw := json.RawMessage(`{"company_id":"` + chatCompanyID + `","role":"финансовый директор","analysis":{"context_version":"` + chatContext + `"},"company":{"id":"` + chatCompanyID + `","external_id":"U_100"}}`)
	cardRaw := json.RawMessage(`{"card_id":"` + chatCardID + `","revision":1,"company_id":"` + chatCompanyID + `","company_external_id":"U_100","context_version":"` + chatContext + `","ml_card":{"card_id":"` + chatCardID + `","company_id":"` + chatCompanyID + `","version":4,"context_version":"` + chatContext + `","event_id":"event-1"}}`)
	var feedData bi.FeedView
	var cardData bi.ImpactCard
	_ = json.Unmarshal(feedRaw, &feedData)
	_ = json.Unmarshal(cardRaw, &cardData)
	return &chatBI{
		feed:     bi.FeedResult{Data: feedData, Raw: feedRaw},
		card:     bi.CardResult{Data: cardData, Raw: cardRaw},
		snapshot: json.RawMessage(`{"company":{"id":"` + chatCompanyID + `","external_id":"U_100"}}`),
	}
}

func (f *chatBI) Feed(_ context.Context, token string, params bi.FeedParams, _ string) (bi.FeedResult, error) {
	f.feedCalls++
	f.lastToken, f.lastFeedParams = token, params
	if f.feedErr != nil {
		return bi.FeedResult{}, f.feedErr
	}
	return f.feed, nil
}

func (f *chatBI) Card(_ context.Context, token, cardID string, revision *int64, _ string) (bi.CardResult, error) {
	f.cardCalls++
	f.lastToken, f.lastCardID, f.lastRevision = token, cardID, revision
	return f.card, nil
}

func (f *chatBI) CompanyContext(_ context.Context, token, companyID, _ string, _ string) (json.RawMessage, error) {
	f.contextCalls++
	f.lastToken, f.lastCardID = token, companyID
	return f.snapshot, nil
}

func (f *chatBI) Ready(context.Context, string) error { return nil }

type stateML struct {
	version      int64
	contextCalls int
	cardCalls    int
	chatCalls    int
	rebuildCalls int
	rebuildErr   error
	chatInput    ml.ChatRequest
}

func newStateML(version int64) *stateML { return &stateML{version: version} }

func (f *stateML) CompanyContext(context.Context, string, string) (json.RawMessage, error) {
	f.contextCalls++
	return json.RawMessage(`{"origin":"account","context_version":"` + chatContext + `","raw":{"external_id":"U_100"},"overrides":[]}`), nil
}

func (f *stateML) Card(_ context.Context, _ string, _ string) (json.RawMessage, error) {
	f.cardCalls++
	return stateCard(f.version), nil
}

func (f *stateML) Chat(_ context.Context, input ml.ChatRequest, _ string) (json.RawMessage, error) {
	f.chatCalls++
	f.chatInput = input
	return json.RawMessage(`{"replyId":"reply-1","createdAt":"2026-10-25T00:00:00Z","content":"готово","citations":[],"trace":{"status":"completed"}}`), nil
}

func (f *stateML) Rebuild(_ context.Context, _ string, _ *string, _ string) (json.RawMessage, error) {
	f.rebuildCalls++
	if f.rebuildErr != nil {
		return nil, f.rebuildErr
	}
	f.version++
	return stateCard(f.version), nil
}

func (f *stateML) Ready(context.Context, string) error { return nil }

func stateCard(version int64) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"card_id":%q,"company_id":%q,"version":%d,"context_version":%q,"event_id":"event-1"}`, chatCardID, chatCompanyID, version, chatContext))
}

func chatHandler(t *testing.T, maxBytes int64) (*Handler, *chatBI, *stateML) {
	t.Helper()
	biReader, mlReader := newChatBI(), newStateML(4)
	handler := NewWithStore(biReader, mlReader, newHandlerStore(), maxBytes, defaultMaxHistoryBytes, defaultStoreTimeout, 3*time.Minute)
	return handler, biReader, mlReader
}

func requestToken() string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + chatUserID + `"}`))
	return "header." + payload + ".signature"
}

func post(t *testing.T, handler http.Handler, path, body, key string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+requestToken())
	request.Header.Set("Content-Type", "application/json")
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	request.Header.Set("X-User-Role", "owner")
	request.Header.Set("X-User-ID", "00000000-0000-4000-8000-000000000099")
	request.Header.Set("X-Request-ID", "spoofed-request")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestChatStrictInputValidationStopsBeforeBI(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		body        string
		key         string
		query       string
		maxBytes    int64
	}{
		{name: "missing content type", contentType: "", body: `{"company_id":"` + chatCompanyID + `","message":"hello"}`, key: chatKey},
		{name: "unknown field", contentType: "application/json", body: `{"company_id":"` + chatCompanyID + `","message":"hello","role":"CEO"}`, key: chatKey},
		{name: "wrong case field", contentType: "application/json", body: `{"Company_ID":"` + chatCompanyID + `","message":"hello"}`, key: chatKey},
		{name: "duplicate field", contentType: "application/json", body: `{"company_id":"` + chatCompanyID + `","company_id":"` + chatCompanyID + `","message":"hello"}`, key: chatKey},
		{name: "trailing JSON", contentType: "application/json", body: `{"company_id":"` + chatCompanyID + `","message":"hello"}{}`, key: chatKey},
		{name: "missing idempotency key", contentType: "application/json", body: `{"company_id":"` + chatCompanyID + `","message":"hello"}`},
		{name: "invalid idempotency key", contentType: "application/json", body: `{"company_id":"` + chatCompanyID + `","message":"hello"}`, key: "not-a-uuid"},
		{name: "arbitrary query", contentType: "application/json", body: `{"company_id":"` + chatCompanyID + `","message":"hello"}`, key: chatKey, query: "?role=CEO"},
		{name: "invalid history role", contentType: "application/json", body: `{"company_id":"` + chatCompanyID + `","message":"hello","history":[{"role":"system","content":"hello"}]}`, key: chatKey},
		{name: "invalid news context", contentType: "application/json", body: `{"company_id":"` + chatCompanyID + `","message":"hello","context_feed_item_id":"not-a-uuid"}`, key: chatKey},
		{name: "oversize", contentType: "application/json", body: `{"company_id":"` + chatCompanyID + `","message":"hello"}`, key: chatKey, maxBytes: 8},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			limit := tc.maxBytes
			if limit == 0 {
				limit = 1 << 20
			}
			handler, biReader, mlReader := chatHandler(t, limit)
			request := httptest.NewRequest(http.MethodPost, "/v1/chat"+tc.query, strings.NewReader(tc.body))
			request.Header.Set("Authorization", "Bearer "+requestToken())
			if tc.contentType != "" {
				request.Header.Set("Content-Type", tc.contentType)
			}
			if tc.key != "" {
				request.Header.Set("Idempotency-Key", tc.key)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code < 400 || biReader.feedCalls != 0 || mlReader.chatCalls+mlReader.rebuildCalls+mlReader.contextCalls+mlReader.cardCalls != 0 {
				t.Fatalf("invalid input reached BI/ML: status=%d BI=%d ML=%+v", response.Code, biReader.feedCalls, mlReader)
			}
		})
	}
}

func TestChatRequiresExactlyOneBearerAndRejectsHeaderSpoofing(t *testing.T) {
	handler, biReader, mlReader := chatHandler(t, 1<<20)
	body := `{"company_id":"` + chatCompanyID + `","message":"hello"}`
	request := httptest.NewRequest(http.MethodPost, "/v1/chat", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+requestToken())
	request.Header.Add("Authorization", "Bearer another")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", chatKey)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized || biReader.feedCalls != 0 {
		t.Fatalf("duplicate Authorization accepted: status=%d BI=%d", response.Code, biReader.feedCalls)
	}

	response = post(t, handler, "/v1/chat", body, chatKey)
	if response.Code != http.StatusOK || mlReader.chatCalls != 1 {
		t.Fatalf("valid chat failed: status=%d body=%s", response.Code, response.Body.String())
	}
	if mlReader.chatInput.UserID != chatUserID || mlReader.chatInput.Role != "финансовый директор" || mlReader.chatInput.CompanyID != chatCompanyID {
		t.Fatalf("ML identity came from spoofable headers/client fields: %+v", mlReader.chatInput)
	}
	if biReader.lastFeedParams.PageSize != 1 || biReader.lastFeedParams.CompanyID != chatCompanyID {
		t.Fatalf("BI auth feed included unexpected identity fields: %+v", biReader.lastFeedParams)
	}
}

func TestReanalyzeReplayRevalidatesBIThenReturnsOriginalAfterMLVersionChanges(t *testing.T) {
	handler, biReader, mlReader := chatHandler(t, 1<<20)
	path := "/v1/cards/" + chatCardID + "/reanalyze"
	body := `{"company_id":"` + chatCompanyID + `","revision":1}`
	first := post(t, handler, path, body, chatKey)
	if first.Code != http.StatusOK {
		t.Fatalf("first reanalyze status=%d body=%s", first.Code, first.Body.String())
	}
	if mlReader.version != 5 || mlReader.rebuildCalls != 1 || mlReader.cardCalls != 1 || mlReader.contextCalls != 2 {
		t.Fatalf("first rebuild did not advance state once: ML=%+v", mlReader)
	}
	firstBody := first.Body.String()
	second := post(t, handler, path, body, chatKey)
	if second.Code != http.StatusOK || second.Body.String() != firstBody {
		t.Fatalf("replay did not return identical result: first=%s second=%d %s", firstBody, second.Code, second.Body.String())
	}
	if mlReader.rebuildCalls != 1 || mlReader.cardCalls != 1 || mlReader.contextCalls != 2 || biReader.feedCalls != 2 || biReader.cardCalls != 2 {
		t.Fatalf("replay skipped BI access check or repeated ML reads/mutation: BI=%+v ML=%+v", biReader, mlReader)
	}
}

func TestIdempotencyCacheDoesNotCrossRoleOwnerBodyOrBIRevocation(t *testing.T) {
	handler, biReader, mlReader := chatHandler(t, 1<<20)
	path := "/v1/cards/" + chatCardID + "/reanalyze"
	body := `{"company_id":"` + chatCompanyID + `","revision":1}`
	first := post(t, handler, path, body, chatKey)
	if first.Code != http.StatusOK {
		t.Fatalf("first status=%d body=%s", first.Code, first.Body.String())
	}
	biReader.feed.Data.Role = "генеральный директор"
	roleChanged := post(t, handler, path, body, chatKey)
	if roleChanged.Code != http.StatusConflict || mlReader.rebuildCalls != 1 {
		t.Fatalf("changed BI role reused cached response: status=%d body=%s ML=%+v", roleChanged.Code, roleChanged.Body.String(), mlReader)
	}

	biReader.feed.Data.Role = "финансовый директор"
	otherBody := `{"company_id":"` + chatCompanyID + `","revision":1,"instruction":"другой запрос"}`
	bodyChanged := post(t, handler, path, otherBody, chatKey)
	if bodyChanged.Code != http.StatusConflict || mlReader.rebuildCalls != 1 {
		t.Fatalf("different body reused cache or called ML: status=%d body=%s", bodyChanged.Code, bodyChanged.Body.String())
	}

	biReader.feedErr = &bi.UpstreamError{Kind: bi.ErrorHTTP, StatusCode: http.StatusForbidden}
	revoked := post(t, handler, path, body, chatKey)
	if revoked.Code != http.StatusForbidden || mlReader.rebuildCalls != 1 {
		t.Fatalf("BI denial did not stop cached response: status=%d body=%s", revoked.Code, revoked.Body.String())
	}
}

func TestUnknownReanalyzeOutcomeIsReplayedWithoutSecondMutation(t *testing.T) {
	handler, _, mlReader := chatHandler(t, 1<<20)
	mlReader.rebuildErr = &ml.UpstreamError{Kind: ml.ErrorNetwork}
	path := "/v1/cards/" + chatCardID + "/reanalyze"
	body := `{"company_id":"` + chatCompanyID + `","revision":1}`
	first := post(t, handler, path, body, chatKey)
	if first.Code != http.StatusGatewayTimeout || !strings.Contains(first.Body.String(), `"outcome_unknown"`) || mlReader.rebuildCalls != 1 {
		t.Fatalf("expected stable unknown outcome: status=%d body=%s calls=%d", first.Code, first.Body.String(), mlReader.rebuildCalls)
	}
	second := post(t, handler, path, body, chatKey)
	if second.Code != first.Code || second.Body.String() != first.Body.String() || mlReader.rebuildCalls != 1 {
		t.Fatalf("unknown retry was not replayed: second=%d %s calls=%d", second.Code, second.Body.String(), mlReader.rebuildCalls)
	}
}

func TestReanalyzeRejectsPathIdentitySpoofOrWrongRevisionBeforeML(t *testing.T) {
	handler, _, mlReader := chatHandler(t, 1<<20)
	body := `{"company_id":"` + chatCompanyID + `","revision":1,"role":"owner"}`
	response := post(t, handler, "/v1/cards/"+chatCardID+"/reanalyze", body, chatKey)
	if response.Code != http.StatusBadRequest || mlReader.rebuildCalls != 0 {
		t.Fatalf("client role was accepted: status=%d body=%s", response.Code, response.Body.String())
	}
	body = `{"company_id":"` + chatCompanyID + `","revision":2}`
	response = post(t, handler, "/v1/cards/"+chatCardID+"/reanalyze", body, chatKey)
	if response.Code != http.StatusBadGateway || mlReader.rebuildCalls != 0 {
		t.Fatalf("BI revision mismatch did not stop ML: status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestReadyRequiresBothBIAndML(t *testing.T) {
	biReader, mlReader := newChatBI(), newStateML(4)
	handler := New(biReader, mlReader)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("readiness status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestAbortFailureReplaysConfirmedTerminalOutcome(t *testing.T) {
	owner := conversation.Owner{UserID: chatUserID, CompanyID: chatCompanyID, Role: "финансовый директор"}
	for _, abortErr := range []error{nil, errors.New("synthetic uncertain abort commit")} {
		store := newHandlerStore()
		key := chatKey
		saved := conversation.Response{Status: http.StatusConflict, Body: []byte(`{"error":{"code":"context_conflict"}}`)}
		store.operations[key] = handlerOperation{owner: owner, digest: "digest", kind: conversation.KindChat, token: "execution", state: conversation.StateSucceeded, response: saved}
		handler := NewWithStore(nil, nil, &uncertainAbortStore{handlerStore: store, err: abortErr}, 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, time.Minute)
		response := httptest.NewRecorder()
		handler.abortAndWrite(response, key, conversation.OperationResult{ExecutionToken: "execution"}, owner, "digest", conversation.KindChat, conversation.Response{Status: http.StatusBadGateway, Body: []byte(`{"error":{"code":"upstream_error"}}`)}, "request-id")
		if response.Code != saved.Status || response.Body.String() != string(saved.Body) {
			t.Fatalf("confirmed terminal result was not replayed after abort err=%v: status=%d body=%s", abortErr, response.Code, response.Body.String())
		}
	}
}

func TestAbortFailureWithoutConfirmedTerminalStateIsStorageError(t *testing.T) {
	owner := conversation.Owner{UserID: chatUserID, CompanyID: chatCompanyID, Role: "финансовый директор"}
	store := newHandlerStore()
	store.operations[chatKey] = handlerOperation{owner: owner, digest: "digest", kind: conversation.KindChat, token: "execution", state: conversation.StatePending}
	handler := NewWithStore(nil, nil, &uncertainAbortStore{handlerStore: store}, 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, time.Minute)
	response := httptest.NewRecorder()
	handler.abortAndWrite(response, chatKey, conversation.OperationResult{ExecutionToken: "execution"}, owner, "digest", conversation.KindChat, conversation.Response{Status: http.StatusBadGateway, Body: []byte(`{"error":{"code":"upstream_error"}}`)}, "request-id")
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), `"storage_unavailable"`) {
		t.Fatalf("unconfirmed abort was reported as completed: status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestStorageFailureBeforeReservationPreventsMLCall(t *testing.T) {
	biReader, mlReader := newChatBI(), newStateML(4)
	handler := NewWithStore(biReader, mlReader, &reserveFailureStore{handlerStore: newHandlerStore()}, 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, time.Minute)
	response := post(t, handler, "/v1/chat", `{"company_id":"`+chatCompanyID+`","message":"hello"}`, chatKey)
	if response.Code != http.StatusServiceUnavailable || mlReader.chatCalls != 0 {
		t.Fatalf("ML ran before reservation failure was surfaced: status=%d ML=%+v", response.Code, mlReader)
	}
}

func TestStorageFailureAfterMLReturnsUnknownWithoutRetry(t *testing.T) {
	biReader, mlReader := newChatBI(), newStateML(4)
	handler := NewWithStore(biReader, mlReader, &finalizationFailureStore{handlerStore: newHandlerStore()}, 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, time.Minute)
	body := `{"company_id":"` + chatCompanyID + `","message":"hello"}`
	first := post(t, handler, "/v1/chat", body, chatKey)
	if first.Code != http.StatusGatewayTimeout || !strings.Contains(first.Body.String(), `"outcome_unknown"`) || mlReader.chatCalls != 1 {
		t.Fatalf("unpersisted ML success was reported as certain: status=%d body=%s calls=%d", first.Code, first.Body.String(), mlReader.chatCalls)
	}
	second := post(t, handler, "/v1/chat", body, chatKey)
	if second.Code != http.StatusGatewayTimeout || mlReader.chatCalls != 1 {
		t.Fatalf("storage retry sent a second ML request: status=%d calls=%d", second.Code, mlReader.chatCalls)
	}
}

func TestOverallRequestTimeoutCoversAllMLPreflightReads(t *testing.T) {
	biReader := newChatBI()
	mlReader := &slowPreflightML{stateML: newStateML(4), delay: 20 * time.Millisecond}
	handler := NewWithStore(biReader, mlReader, newHandlerStore(), 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, time.Minute)
	limited := WithRequestTimeout(30*time.Millisecond, handler)
	body := `{"company_id":"` + chatCompanyID + `","message":"hello","card_id":"` + chatCardID + `","revision":1}`
	response := post(t, limited, "/v1/chat", body, chatKey)
	if response.Code == http.StatusOK || mlReader.chatCalls != 0 {
		t.Fatalf("chat mutation started after aggregate request budget: status=%d ML=%+v", response.Code, mlReader.stateML)
	}
}

func TestChatResponseEncodingDoesNotExpandHTMLHeavyMLReply(t *testing.T) {
	handler := NewWithLimits(nil, nil, 8<<20)
	content := strings.Repeat("<", 5<<20)
	response, cache := handler.encodeAppResult(app.Result{Value: map[string]any{"content": content}, Cache: true}, "request-id")
	if !cache || len(response.Body) > len(content)+256 || strings.Contains(string(response.Body[:min(len(response.Body), 256)]), `\u003c`) {
		t.Fatalf("HTML-heavy ML response expanded beyond the bounded payload: bytes=%d cached=%v", len(response.Body), cache)
	}
	withConversation, err := addConversationID(response.Body, chatKey)
	if err != nil || len(withConversation) > len(content)+512 {
		t.Fatalf("adding conversation metadata expanded the saved response: bytes=%d err=%v", len(withConversation), err)
	}
	recorder := httptest.NewRecorder()
	writeJSON(recorder, http.StatusOK, map[string]string{"content": content})
	if recorder.Code != http.StatusOK || int64(recorder.Body.Len()) > int64(len(content)+128) {
		t.Fatalf("HTTP JSON encoding expanded the HTML-heavy content: bytes=%d status=%d", recorder.Body.Len(), recorder.Code)
	}
}

type slowPreflightML struct {
	*stateML
	delay time.Duration
}

func (f *slowPreflightML) CompanyContext(ctx context.Context, companyID, requestID string) (json.RawMessage, error) {
	if err := waitWithin(ctx, f.delay); err != nil {
		return nil, err
	}
	return f.stateML.CompanyContext(ctx, companyID, requestID)
}

func (f *slowPreflightML) Card(ctx context.Context, cardID, requestID string) (json.RawMessage, error) {
	if err := waitWithin(ctx, f.delay); err != nil {
		return nil, err
	}
	return f.stateML.Card(ctx, cardID, requestID)
}

func waitWithin(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type uncertainAbortStore struct {
	*handlerStore
	err error
}

func (s *uncertainAbortStore) Abort(context.Context, string, string) (bool, error) {
	return false, s.err
}

type reserveFailureStore struct{ *handlerStore }

func (s *reserveFailureStore) Reserve(context.Context, conversation.OperationRequest) (conversation.OperationResult, error) {
	return conversation.OperationResult{}, errors.New("synthetic database outage")
}

type finalizationFailureStore struct{ *handlerStore }

func (s *finalizationFailureStore) Finalize(context.Context, string, string, conversation.Response, conversation.State) (bool, error) {
	return false, errors.New("synthetic database outage")
}

func (s *finalizationFailureStore) Lookup(context.Context, string, conversation.Owner, string, conversation.Kind) (conversation.OperationResult, error) {
	return conversation.OperationResult{}, errors.New("synthetic database outage")
}
