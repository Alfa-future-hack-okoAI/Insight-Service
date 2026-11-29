package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/bi"
	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/conversation"
)

const (
	timelineConversationID = "00000000-0000-4000-8000-000000000301"
	timelineSecondID       = "00000000-0000-4000-8000-000000000302"
	timelineMessageID      = "00000000-0000-4000-8000-000000000303"
	timelineLaterDigestID  = "00000000-0000-4000-8000-000000000304"
	timelineFinalDigestID  = "00000000-0000-4000-8000-000000000305"
	timelineSecondTurnKey  = "10000000-0000-4000-8000-000000000002"
	serviceTestToken       = "release-service-key-test-value"
)

func TestDefaultConversationReusesLatestOwnedHistory(t *testing.T) {
	store := newHandlerStore()
	owner := conversation.Owner{UserID: chatUserID, CompanyID: chatCompanyID, Role: "финансовый директор"}
	older := store.addConversation(timelineConversationID, owner)
	older.UpdatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store.conversations[older.ID] = older
	latest := store.addConversation(timelineSecondID, owner)
	latest.UpdatedAt = time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	store.conversations[latest.ID] = latest
	otherRole := owner
	otherRole.Role = "генеральный директор"
	other := store.addConversation("00000000-0000-4000-8000-000000000399", otherRole)
	other.UpdatedAt = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	store.conversations[other.ID] = other

	handler := NewWithStore(newChatBI(), nil, store, 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, time.Minute)
	first := putJSON(t, handler, "/v1/conversations/default", `{"company_id":"`+chatCompanyID+`"}`, "Bearer "+requestToken(), "")
	second := putJSON(t, handler, "/v1/conversations/default", `{"company_id":"`+chatCompanyID+`"}`, "Bearer "+requestToken(), "")
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("default conversation request failed: first=%d %s second=%d %s", first.Code, first.Body.String(), second.Code, second.Body.String())
	}
	var firstMetadata, secondMetadata conversation.Metadata
	if err := json.Unmarshal(first.Body.Bytes(), &firstMetadata); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(second.Body.Bytes(), &secondMetadata); err != nil {
		t.Fatal(err)
	}
	if firstMetadata.ID != timelineSecondID || secondMetadata.ID != timelineSecondID || firstMetadata.CreatedAt != latest.CreatedAt {
		t.Fatalf("default did not reuse latest existing owned conversation: first=%+v second=%+v", firstMetadata, secondMetadata)
	}
}

func TestDefaultConversationCreatesOneConversationWhenNoneExists(t *testing.T) {
	store := newHandlerStore()
	handler := NewWithStore(newChatBI(), nil, store, 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, time.Minute)
	first := putJSON(t, handler, "/v1/conversations/default", `{"company_id":"`+chatCompanyID+`"}`, "Bearer "+requestToken(), "")
	second := putJSON(t, handler, "/v1/conversations/default", `{"company_id":"`+chatCompanyID+`"}`, "Bearer "+requestToken(), "")
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("default creation failed: first=%d %s second=%d %s", first.Code, first.Body.String(), second.Code, second.Body.String())
	}
	var firstMetadata, secondMetadata conversation.Metadata
	_ = json.Unmarshal(first.Body.Bytes(), &firstMetadata)
	_ = json.Unmarshal(second.Body.Bytes(), &secondMetadata)
	if firstMetadata.ID == "" || firstMetadata.ID != secondMetadata.ID || len(store.conversations) != 1 {
		t.Fatalf("default is not idempotent: first=%+v second=%+v count=%d", firstMetadata, secondMetadata, len(store.conversations))
	}
}

func TestConversationOwnerRoutesUseChatAccessWithoutFetchingFeed(t *testing.T) {
	for _, route := range []string{"default", "history", "timeline"} {
		t.Run(route, func(t *testing.T) {
			biReader := newChatBI()
			store := newHandlerStore()
			store.addConversation(timelineConversationID, conversation.Owner{UserID: chatUserID, CompanyID: chatCompanyID, Role: "финансовый директор"})
			handler := NewWithStoreAndTokens(biReader, nil, store, 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, time.Minute, "", testBIChatKey)
			response := requestConversationOwnerRoute(t, handler, route)
			if response.Code != http.StatusOK {
				t.Fatalf("conversation route failed: status=%d body=%s", response.Code, response.Body.String())
			}
			if biReader.feedCalls != 0 || biReader.chatAccessCalls != 1 || biReader.lastChatAccessKey != testBIChatKey || biReader.lastToken != requestToken() {
				t.Fatalf("route did not use scoped BI chat access: feed=%d access=%d token=%q", biReader.feedCalls, biReader.chatAccessCalls, biReader.lastToken)
			}
			store.mu.Lock()
			defaultCalls, historyCalls, timelineCalls := store.defaultCalls, store.historyCalls, store.timelineCalls
			store.mu.Unlock()
			switch route {
			case "default":
				if defaultCalls != 1 || historyCalls != 0 || timelineCalls != 0 {
					t.Fatalf("unexpected store calls: default=%d history=%d timeline=%d", defaultCalls, historyCalls, timelineCalls)
				}
			case "history":
				if defaultCalls != 0 || historyCalls != 1 || timelineCalls != 0 {
					t.Fatalf("unexpected store calls: default=%d history=%d timeline=%d", defaultCalls, historyCalls, timelineCalls)
				}
			case "timeline":
				if defaultCalls != 0 || historyCalls != 0 || timelineCalls != 1 {
					t.Fatalf("unexpected store calls: default=%d history=%d timeline=%d", defaultCalls, historyCalls, timelineCalls)
				}
			}
		})
	}
}

func TestConversationOwnerRoutesRejectDeniedOrForgedScopeBeforeStorage(t *testing.T) {
	for _, route := range []string{"default", "history", "timeline"} {
		for _, failure := range []struct {
			name       string
			statusCode int
			mutateBI   func(*chatBI)
		}{
			{
				name:       "denied membership",
				statusCode: http.StatusForbidden,
				mutateBI: func(reader *chatBI) {
					reader.chatAccessErr = &bi.UpstreamError{Kind: bi.ErrorHTTP, StatusCode: http.StatusForbidden}
				},
			},
			{
				name:       "forged user",
				statusCode: http.StatusBadGateway,
				mutateBI: func(reader *chatBI) {
					reader.chatAccess.UserID = "00000000-0000-4000-8000-000000000099"
				},
			},
		} {
			t.Run(route+"/"+failure.name, func(t *testing.T) {
				biReader := newChatBI()
				failure.mutateBI(biReader)
				store := newHandlerStore()
				handler := NewWithStoreAndTokens(biReader, nil, store, 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, time.Minute, "", testBIChatKey)
				response := requestConversationOwnerRoute(t, handler, route)
				if response.Code != failure.statusCode {
					t.Fatalf("scope failure status=%d want=%d body=%s", response.Code, failure.statusCode, response.Body.String())
				}
				store.mu.Lock()
				storeCalls := store.defaultCalls + store.historyCalls + store.timelineCalls
				store.mu.Unlock()
				if storeCalls != 0 || biReader.feedCalls != 0 || biReader.chatAccessCalls != 1 {
					t.Fatalf("denied scope reached storage or feed: store=%d feed=%d access=%d", storeCalls, biReader.feedCalls, biReader.chatAccessCalls)
				}
			})
		}
	}
}

func TestConversationOwnerRoutesKeepFeedAuthorizationWhenScopedKeyIsEmpty(t *testing.T) {
	biReader := newChatBI()
	store := newHandlerStore()
	store.addConversation(timelineConversationID, conversation.Owner{UserID: chatUserID, CompanyID: chatCompanyID, Role: "финансовый директор"})
	handler := NewWithStore(biReader, nil, store, 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, time.Minute)
	response := requestConversationOwnerRoute(t, handler, "default")
	if response.Code != http.StatusOK || biReader.feedCalls != 1 || biReader.chatAccessCalls != 0 {
		t.Fatalf("legacy feed authorization changed: status=%d feed=%d access=%d body=%s", response.Code, biReader.feedCalls, biReader.chatAccessCalls, response.Body.String())
	}
}

func requestConversationOwnerRoute(t *testing.T, handler http.Handler, route string) *httptest.ResponseRecorder {
	t.Helper()
	switch route {
	case "default":
		return putJSON(t, handler, "/v1/conversations/default", `{"company_id":"`+chatCompanyID+`"}`, "Bearer "+requestToken(), "")
	case "history", "timeline":
		request := httptest.NewRequest(http.MethodGet, "/v1/conversations/"+timelineConversationID+"/"+route+"?company_id="+chatCompanyID, nil)
		request.Header.Set("Authorization", "Bearer "+requestToken())
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	default:
		t.Fatalf("unknown conversation route %q", route)
		return nil
	}
}

func TestInternalDigestReleaseUsesServiceKeyAndIsReplaySafe(t *testing.T) {
	store := newHandlerStore()
	handler := NewWithStoreAndDigestToken(newChatBI(), nil, store, 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, time.Minute, serviceTestToken)
	path := "/internal/v1/digest-releases/" + timelineMessageID
	body := digestReleaseBody(timelineMessageID, "Сводка дня")
	first := putJSON(t, handler, path, body, "", serviceTestToken)
	second := putJSON(t, handler, path, body, "", serviceTestToken)
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("digest release failed: first=%d %s second=%d %s", first.Code, first.Body.String(), second.Code, second.Body.String())
	}
	var firstRelease, secondRelease conversation.DigestReleaseResult
	if err := json.Unmarshal(first.Body.Bytes(), &firstRelease); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(second.Body.Bytes(), &secondRelease); err != nil {
		t.Fatal(err)
	}
	if firstRelease.Sequence != 1 || secondRelease.Sequence != firstRelease.Sequence || secondRelease.ConversationID != firstRelease.ConversationID {
		t.Fatalf("replay changed the release allocation: first=%+v second=%+v", firstRelease, secondRelease)
	}
	if store.nextSequence[firstRelease.ConversationID] != 2 {
		t.Fatalf("idempotent replay consumed another sequence: next=%d", store.nextSequence[firstRelease.ConversationID])
	}
	conflict := putJSON(t, handler, path, digestReleaseBody(timelineMessageID, "Изменённый выпуск"), "", serviceTestToken)
	if conflict.Code != http.StatusConflict || store.nextSequence[firstRelease.ConversationID] != 2 {
		t.Fatalf("mismatched replay was not rejected without a sequence gap: status=%d body=%s next=%d", conflict.Code, conflict.Body.String(), store.nextSequence[firstRelease.ConversationID])
	}
	if _, ok := store.digests[timelineMessageID]; !ok {
		t.Fatal("digest snapshot was not stored")
	}
}

func TestInternalDigestReleaseRejectsMissingOrWrongServiceKey(t *testing.T) {
	store := newHandlerStore()
	handler := NewWithStore(newChatBI(), nil, store, 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, time.Minute)
	path := "/internal/v1/digest-releases/" + timelineMessageID
	body := digestReleaseBody(timelineMessageID, "Сводка дня")
	missing := putJSON(t, handler, path, body, "", serviceTestToken)
	if missing.Code != http.StatusUnauthorized || len(store.digests) != 0 {
		t.Fatalf("internal release accepted an unconfigured key: status=%d body=%s", missing.Code, missing.Body.String())
	}
	handler = NewWithStoreAndDigestToken(newChatBI(), nil, store, 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, time.Minute, serviceTestToken)
	wrong := putJSON(t, handler, path, body, "", "wrong-service-key")
	if wrong.Code != http.StatusUnauthorized || len(store.digests) != 0 {
		t.Fatalf("internal release accepted an incorrect service key: status=%d body=%s", wrong.Code, wrong.Body.String())
	}
	response := putJSON(t, handler, path, body, "Bearer "+serviceTestToken, "")
	if response.Code != http.StatusUnauthorized || len(store.digests) != 0 {
		t.Fatalf("internal release accepted browser Bearer auth: status=%d body=%s", response.Code, response.Body.String())
	}
	duplicate := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	duplicate.Header.Set("Content-Type", "application/json")
	duplicate.Header.Add("X-Service-Key", serviceTestToken)
	duplicate.Header.Add("X-Service-Key", serviceTestToken)
	duplicateResponse := httptest.NewRecorder()
	handler.ServeHTTP(duplicateResponse, duplicate)
	if duplicateResponse.Code != http.StatusUnauthorized || len(store.digests) != 0 {
		t.Fatalf("internal release accepted duplicate service key headers: status=%d body=%s", duplicateResponse.Code, duplicateResponse.Body.String())
	}
}

func TestInternalDigestReleaseValidatesUUIDAndPayload(t *testing.T) {
	store := newHandlerStore()
	handler := NewWithStoreAndDigestToken(newChatBI(), nil, store, 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, time.Minute, serviceTestToken)
	invalidID := putJSON(t, handler, "/internal/v1/digest-releases/not-a-uuid", digestReleaseBody(timelineMessageID, "Сводка дня"), "", serviceTestToken)
	if invalidID.Code != http.StatusBadRequest {
		t.Fatalf("invalid path UUID status=%d body=%s", invalidID.Code, invalidID.Body.String())
	}
	mismatch := putJSON(t, handler, "/internal/v1/digest-releases/"+timelineMessageID, digestReleaseBody("00000000-0000-4000-8000-000000000304", "Сводка дня"), "", serviceTestToken)
	if mismatch.Code != http.StatusBadRequest || len(store.digests) != 0 {
		t.Fatalf("mismatched digest UUID accepted: status=%d body=%s", mismatch.Code, mismatch.Body.String())
	}
}

func TestTimelinePagesMixedItemsWithScopedOpaqueCursors(t *testing.T) {
	store := newHandlerStore()
	owner := conversation.Owner{UserID: chatUserID, CompanyID: chatCompanyID, Role: "финансовый директор"}
	store.addConversation(timelineConversationID, owner)
	store.nextSequence[timelineConversationID] = 4
	store.turns[timelineConversationID] = []conversation.Turn{
		{Sequence: 1, Message: "старый вопрос", CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Status: "completed"},
		{Sequence: 3, Message: "новый вопрос", CreatedAt: time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC), Status: "completed"},
	}
	store.operations[chatKey] = handlerOperation{kind: conversation.KindChat, conversationID: timelineConversationID, sequence: 1, state: conversation.StateSucceeded, response: conversation.Response{Body: []byte(`{"replyId":"old"}`)}}
	store.operations[timelineSecondTurnKey] = handlerOperation{kind: conversation.KindChat, conversationID: timelineConversationID, sequence: 3, state: conversation.StateSucceeded, response: conversation.Response{Body: []byte(`{"replyId":"new"}`)}}
	digestBody := json.RawMessage(digestReleaseBody(timelineMessageID, "Важная сводка"))
	store.digests[timelineMessageID] = handlerDigestRelease{
		owner: owner, result: conversation.DigestReleaseResult{ConversationID: timelineConversationID, Sequence: 2, MessageID: timelineMessageID},
		body: digestBody, item: conversation.TimelineItem{Kind: "digest", Sequence: 2, Digest: digestBody},
	}
	handler := NewWithStore(newChatBI(), nil, store, 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, time.Minute)
	path := "/v1/conversations/" + timelineConversationID + "/timeline?company_id=" + chatCompanyID + "&limit=2"
	initial := getTimeline(t, handler, path)
	if initial.Code != http.StatusOK {
		t.Fatalf("initial timeline status=%d body=%s", initial.Code, initial.Body.String())
	}
	var page timelineResponse
	if err := json.Unmarshal(initial.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 || page.Items[0].Sequence != 2 || page.Items[0].Kind != "digest" || page.Items[1].Sequence != 3 || page.Items[1].Kind != "turn" || page.PreviousCursor == nil || page.NextCursor == "" || page.HasMoreNewer {
		t.Fatalf("initial latest page did not return ascending mixed timeline: %+v", page)
	}
	emptyAfter := getTimeline(t, handler, path+"&after="+page.NextCursor)
	if emptyAfter.Code != http.StatusOK {
		t.Fatalf("empty after status=%d body=%s", emptyAfter.Code, emptyAfter.Body.String())
	}
	var emptyPage timelineResponse
	if err := json.Unmarshal(emptyAfter.Body.Bytes(), &emptyPage); err != nil {
		t.Fatal(err)
	}
	if len(emptyPage.Items) != 0 || emptyPage.NextCursor != page.NextCursor {
		t.Fatalf("empty after did not preserve its cursor: before=%q after=%q items=%d", page.NextCursor, emptyPage.NextCursor, len(emptyPage.Items))
	}
	older := getTimeline(t, handler, path+"&before="+*page.PreviousCursor)
	if older.Code != http.StatusOK {
		t.Fatalf("before timeline status=%d body=%s", older.Code, older.Body.String())
	}
	var olderPage timelineResponse
	if err := json.Unmarshal(older.Body.Bytes(), &olderPage); err != nil {
		t.Fatal(err)
	}
	if len(olderPage.Items) != 1 || olderPage.Items[0].Sequence != 1 || olderPage.PreviousCursor != nil || olderPage.NextCursor != page.NextCursor {
		t.Fatalf("before pagination failed to preserve newer state: %+v", olderPage)
	}
	for _, id := range []string{timelineLaterDigestID, timelineFinalDigestID} {
		if _, err := store.ReleaseDigest(t.Context(), conversation.DigestReleaseRequest{
			MessageID: id, Owner: owner, Digest: json.RawMessage(`{"messageId":"` + id + `","createdAt":"2026-11-28T09:00:00Z","greeting":"later release","triggers":[],"businessImpact":[],"recommendedActions":[]}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	oneItemPath := "/v1/conversations/" + timelineConversationID + "/timeline?company_id=" + chatCompanyID + "&limit=1"
	newer := getTimeline(t, handler, oneItemPath+"&after="+page.NextCursor)
	if newer.Code != http.StatusOK {
		t.Fatalf("after timeline status=%d body=%s", newer.Code, newer.Body.String())
	}
	var newerPage timelineResponse
	if err := json.Unmarshal(newer.Body.Bytes(), &newerPage); err != nil {
		t.Fatal(err)
	}
	if len(newerPage.Items) != 1 || newerPage.Items[0].Sequence != 4 || !newerPage.HasMoreNewer || newerPage.NextCursor == page.NextCursor {
		t.Fatalf("after pagination did not stop at the last returned event: %+v", newerPage)
	}
	newerAgain := getTimeline(t, handler, oneItemPath+"&after="+newerPage.NextCursor)
	var newerAgainPage timelineResponse
	if err := json.Unmarshal(newerAgain.Body.Bytes(), &newerAgainPage); err != nil {
		t.Fatal(err)
	}
	if newerAgain.Code != http.StatusOK || len(newerAgainPage.Items) != 1 || newerAgainPage.Items[0].Sequence != 5 || newerAgainPage.HasMoreNewer {
		t.Fatalf("second after page was not stable: status=%d page=%+v", newerAgain.Code, newerAgainPage)
	}
	emptyAgain := getTimeline(t, handler, oneItemPath+"&after="+newerAgainPage.NextCursor)
	var emptyAgainPage timelineResponse
	if err := json.Unmarshal(emptyAgain.Body.Bytes(), &emptyAgainPage); err != nil {
		t.Fatal(err)
	}
	if emptyAgain.Code != http.StatusOK || len(emptyAgainPage.Items) != 0 || emptyAgainPage.NextCursor != newerAgainPage.NextCursor {
		t.Fatalf("empty after did not retain the read boundary: status=%d page=%+v", emptyAgain.Code, emptyAgainPage)
	}
	otherPath := "/v1/conversations/" + timelineSecondID + "/timeline?company_id=" + chatCompanyID + "&after=" + page.NextCursor
	wrongScope := getTimeline(t, handler, otherPath)
	if wrongScope.Code != http.StatusBadRequest {
		t.Fatalf("cursor crossed conversation scope: status=%d body=%s", wrongScope.Code, wrongScope.Body.String())
	}
}

func TestTimelineRequiresExistingBearerAuthorization(t *testing.T) {
	biReader := newChatBI()
	store := newHandlerStore()
	handler := NewWithStore(biReader, nil, store, 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, time.Minute)
	request := httptest.NewRequest(http.MethodGet, "/v1/conversations/"+timelineConversationID+"/timeline?company_id="+chatCompanyID, nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized || biReader.feedCalls != 0 {
		t.Fatalf("timeline did not use existing protected auth: status=%d feed calls=%d body=%s", response.Code, biReader.feedCalls, response.Body.String())
	}
}

func putJSON(t *testing.T, handler http.Handler, path, body, bearer, serviceKey string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		request.Header.Set("Authorization", bearer)
	}
	if serviceKey != "" {
		request.Header.Set("X-Service-Key", serviceKey)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func getTimeline(t *testing.T, handler http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.Header.Set("Authorization", "Bearer "+requestToken())
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func digestReleaseBody(messageID, greeting string) string {
	return fmt.Sprintf(`{"company_id":%q,"user_id":%q,"role":"финансовый директор","digest":{"messageId":%q,"createdAt":"2026-11-28T08:30:00Z","greeting":%q,"triggers":[{"id":"trigger-1","text":"Тема","sources":[{"id":"source-1","label":"N1","title":"Заголовок","url":null,"isBankAnalytics":false}]}],"businessImpact":["Влияние"],"recommendedActions":["Действие"]}}`, chatCompanyID, chatUserID, messageID, greeting)
}

func TestInternalDigestReleaseAcceptsOptionalEntryAndRejectsBrokenOne(t *testing.T) {
	withEntry := func(entry string) string {
		body := digestReleaseBody(timelineMessageID, "Сводка дня")
		return strings.Replace(body, `"recommendedActions":["Действие"]}`, `"recommendedActions":["Действие"],"entry":`+entry+`}`, 1)
	}
	good := `{"risks":{"text":"Ставка держит кредит дорогим.","cards":[{"cardId":"card-1","newsId":"n1","title":"ЦБ"}]},"opportunities":{"text":null,"cards":[],"fromEarlierWeeks":false}}`
	store := newHandlerStore()
	handler := NewWithStoreAndDigestToken(newChatBI(), nil, store, 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, time.Minute, serviceTestToken)
	if accepted := putJSON(t, handler, "/internal/v1/digest-releases/"+timelineMessageID, withEntry(good), "", serviceTestToken); accepted.Code >= 300 {
		t.Fatalf("digest with entry rejected: status=%d body=%s", accepted.Code, accepted.Body.String())
	}
	for _, broken := range []string{`{"risks":{"text":"r","cards":[]}}`, `{"risks":{"text":"r","cards":[{"cardId":""}]},"opportunities":{"cards":[]}}`, `[]`} {
		store := newHandlerStore()
		handler := NewWithStoreAndDigestToken(newChatBI(), nil, store, 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, time.Minute, serviceTestToken)
		if rejected := putJSON(t, handler, "/internal/v1/digest-releases/"+timelineMessageID, withEntry(broken), "", serviceTestToken); rejected.Code != http.StatusBadRequest || len(store.digests) != 0 {
			t.Fatalf("broken entry %s accepted: status=%d", broken, rejected.Code)
		}
	}
}
