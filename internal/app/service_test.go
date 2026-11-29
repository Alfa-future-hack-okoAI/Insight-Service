package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/bi"
	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/ml"
)

const (
	testCompanyID = "00000000-0000-4000-8000-000000000001"
	testUserID    = "00000000-0000-4000-8000-000000000002"
	testVersion   = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testCardID    = "opaque:card-1"
	testScopedKey = "scoped-bi-chat-access-test-key"
)

type fakeBI struct {
	feed            bi.FeedResult
	card            bi.CardResult
	chatAccess      bi.ChatAccessResult
	snapshot        json.RawMessage
	feedErr         error
	cardErr         error
	contextErr      error
	chatAccessErr   error
	feedCalls       int
	cardCalls       int
	contextCalls    int
	chatAccessCalls int
	lastServiceKey  string
	lastToken       string
	lastParams      bi.FeedParams
	lastCardID      string
	lastRevision    *int64
}

func (f *fakeBI) Feed(_ context.Context, token string, params bi.FeedParams, _ string) (bi.FeedResult, error) {
	f.feedCalls++
	f.lastToken, f.lastParams = token, params
	return f.feed, f.feedErr
}

func (f *fakeBI) Card(_ context.Context, token, cardID string, revision *int64, _ string) (bi.CardResult, error) {
	f.cardCalls++
	f.lastToken, f.lastCardID, f.lastRevision = token, cardID, cloneRevision(revision)
	return f.card, f.cardErr
}

func (f *fakeBI) CompanyContext(_ context.Context, token, companyID, version, _ string) (json.RawMessage, error) {
	f.contextCalls++
	f.lastToken, f.lastCardID = token, companyID
	if version != testVersion {
		return nil, fmt.Errorf("unexpected BI context version %s", version)
	}
	return f.snapshot, f.contextErr
}

func (f *fakeBI) Ready(context.Context, string) error { return nil }

func (f *fakeBI) ChatAccess(_ context.Context, token, serviceKey, companyID, requestID string) (bi.ChatAccessResult, error) {
	f.chatAccessCalls++
	f.lastToken, f.lastServiceKey, f.lastParams.CompanyID = token, serviceKey, companyID
	return f.chatAccess, f.chatAccessErr
}

type refreshingBI struct {
	*fakeBI
	refreshErr   error
	refreshCalls int
}

func (f *refreshingBI) RefreshPresentation(_ context.Context, token, companyID, _ string) error {
	f.refreshCalls++
	f.lastToken, f.lastCardID = token, companyID
	return f.refreshErr
}

type fakeML struct {
	companyContext     json.RawMessage
	cardJSON           json.RawMessage
	rebuildJSON        json.RawMessage
	chatJSON           json.RawMessage
	rebuildError       error
	companyCalls       int
	cardCalls          int
	chatCalls          int
	rebuildCalls       int
	chatInput          ml.ChatRequest
	rebuildCardID      string
	rebuildInstruction *string
	lastMLCardID       string
}

func (f *fakeML) CompanyContext(context.Context, string, string) (json.RawMessage, error) {
	f.companyCalls++
	return f.companyContext, nil
}

func (f *fakeML) Card(_ context.Context, cardID, _ string) (json.RawMessage, error) {
	f.cardCalls++
	f.lastMLCardID = cardID
	return f.cardJSON, nil
}

func (f *fakeML) Chat(_ context.Context, input ml.ChatRequest, _ string) (json.RawMessage, error) {
	f.chatCalls++
	f.chatInput = input
	return f.chatJSON, nil
}

func (f *fakeML) Rebuild(_ context.Context, cardID string, instruction *string, _ string) (json.RawMessage, error) {
	f.rebuildCalls++
	f.rebuildCardID, f.rebuildInstruction = cardID, instruction
	if f.rebuildError != nil {
		return nil, f.rebuildError
	}
	if f.rebuildJSON != nil {
		return f.rebuildJSON, nil
	}
	return f.cardJSON, nil
}

func (f *fakeML) Ready(context.Context, string) error { return nil }

func newFixtures(t *testing.T) (*Service, *fakeBI, *fakeML, *Authorization) {
	t.Helper()
	biReader := validBI()
	mlReader := validML()
	service := New(biReader, mlReader)
	auth, fail := service.Authorize(context.Background(), testToken(`{"sub":"`+testUserID+`"}`), testCompanyID, "request-1")
	if fail != nil {
		t.Fatalf("Authorize() failure: %+v", fail)
	}
	return service, biReader, mlReader, auth
}

func validBI() *fakeBI {
	feed := json.RawMessage(`{"company_id":"` + testCompanyID + `","role":"генеральный директор","analysis":{"context_version":"` + testVersion + `"},"company":{"id":"` + testCompanyID + `","external_id":"U_100"}}`)
	card := json.RawMessage(`{"card_id":"` + testCardID + `","revision":3,"company_id":"` + testCompanyID + `","company_external_id":"U_100","context_version":"` + testVersion + `","ml_card":{"card_id":"` + testCardID + `","company_id":"` + testCompanyID + `","version":7,"context_version":"` + testVersion + `","event_id":"event-1"}}`)
	var feedData bi.FeedView
	var cardData bi.ImpactCard
	_ = json.Unmarshal(feed, &feedData)
	_ = json.Unmarshal(card, &cardData)
	return &fakeBI{
		feed:       bi.FeedResult{Data: feedData, Raw: feed},
		card:       bi.CardResult{Data: cardData, Raw: card},
		chatAccess: bi.ChatAccessResult{CompanyID: testCompanyID, UserID: testUserID, Role: "генеральный директор"},
		snapshot:   json.RawMessage(`{"company":{"id":"` + testCompanyID + `","external_id":"U_100"}}`),
	}
}

func TestConversationAuthorizationUsesScopedChatAccessAndPreservesJWTSubjectCase(t *testing.T) {
	biReader, mlReader := validBI(), validML()
	responseCompany := "00000000-0000-4000-8000-000000000001"
	biReader.chatAccess = bi.ChatAccessResult{CompanyID: responseCompany, UserID: "ab000000-0000-4000-8000-000000000002", Role: "генеральный директор"}
	service := NewWithChatAccess(biReader, mlReader, testScopedKey)
	token := testToken(`{"sub":"AB000000-0000-4000-8000-000000000002"}`)
	auth, fail := service.AuthorizeConversation(context.Background(), token, testCompanyID, "request-1")
	if fail != nil {
		t.Fatalf("AuthorizeConversation() failure: %+v", fail)
	}
	if auth.CompanyID != testCompanyID || auth.UserID != "AB000000-0000-4000-8000-000000000002" || auth.Role != "генеральный директор" {
		t.Fatalf("unexpected owner tuple: %+v", auth)
	}
	if biReader.feedCalls != 0 || biReader.chatAccessCalls != 1 || biReader.lastServiceKey != testScopedKey || biReader.lastParams.CompanyID != testCompanyID || biReader.lastToken != token {
		t.Fatalf("unexpected BI authorization calls: %+v", biReader)
	}
}

func TestConversationAuthorizationFailsClosedOnMismatchedBIIdentity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		access bi.ChatAccessResult
	}{
		{name: "company", access: bi.ChatAccessResult{CompanyID: "00000000-0000-4000-8000-000000000003", UserID: testUserID, Role: "генеральный директор"}},
		{name: "user", access: bi.ChatAccessResult{CompanyID: testCompanyID, UserID: "00000000-0000-4000-8000-000000000003", Role: "генеральный директор"}},
		{name: "role", access: bi.ChatAccessResult{CompanyID: testCompanyID, UserID: testUserID, Role: "unsupported"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			biReader := validBI()
			biReader.chatAccess = tc.access
			service := NewWithChatAccess(biReader, validML(), testScopedKey)
			_, fail := service.AuthorizeConversation(context.Background(), testToken(`{"sub":"`+testUserID+`"}`), testCompanyID, "request-1")
			if fail == nil || fail.Status != http.StatusBadGateway || fail.Code != "bi_authz_contract_error" {
				t.Fatalf("AuthorizeConversation() failure = %+v", fail)
			}
			if biReader.feedCalls != 0 || biReader.chatAccessCalls != 1 {
				t.Fatalf("mismatched identity did not fail closed: feed=%d chat-access=%d", biReader.feedCalls, biReader.chatAccessCalls)
			}
		})
	}
}

func TestConversationAuthorizationFallsBackToFeedWhenScopedKeyIsEmpty(t *testing.T) {
	biReader := validBI()
	service := NewWithChatAccess(biReader, validML(), "")
	_, fail := service.AuthorizeConversation(context.Background(), testToken(`{"sub":"`+testUserID+`"}`), testCompanyID, "request-1")
	if fail != nil {
		t.Fatalf("AuthorizeConversation() failure: %+v", fail)
	}
	if biReader.feedCalls != 1 || biReader.chatAccessCalls != 0 {
		t.Fatalf("empty scoped key did not retain feed authorization: feed=%d chat-access=%d", biReader.feedCalls, biReader.chatAccessCalls)
	}
}

func validML() *fakeML {
	context := json.RawMessage(`{"origin":"account","context_version":"` + testVersion + `","raw":{"external_id":"U_100"},"overrides":[]}`)
	card := json.RawMessage(`{"card_id":"` + testCardID + `","company_id":"` + testCompanyID + `","version":7,"context_version":"` + testVersion + `","event_id":"event-1"}`)
	chat := json.RawMessage(`{"replyId":"reply-1","createdAt":"2026-10-25T00:00:00Z","content":"ответ","citations":[],"trace":{"status":"completed"}}`)
	return &fakeML{companyContext: context, cardJSON: card, chatJSON: chat}
}

func TestAuthorizationDelegatesJWTAndMembershipCheckToBI(t *testing.T) {
	service, biReader, mlReader, auth := newFixtures(t)
	if auth.UserID != testUserID || auth.Role != "генеральный директор" || auth.CompanyID != testCompanyID {
		t.Fatalf("unexpected trusted identity: %+v", auth)
	}
	if biReader.feedCalls != 1 || biReader.lastToken == "" || biReader.lastParams.CompanyID != testCompanyID || biReader.lastParams.PageSize != 1 {
		t.Fatalf("BI authorization probe was not minimal: %+v", biReader)
	}
	if mlReader.companyCalls+mlReader.cardCalls+mlReader.chatCalls+mlReader.rebuildCalls != 0 {
		t.Fatal("Authorize() contacted ML before operation preflight")
	}
	_ = service
}

func TestJWTSubjectUsesExactCaseAndRejectsDuplicateClaimsAfterBIAuthorization(t *testing.T) {
	for _, payload := range []string{
		`{"SUB":"` + testUserID + `"}`,
		`{"sub":"` + testUserID + `","sub":"` + testUserID + `"}`,
		`{"sub":"not-a-uuid"}`,
		`{"sub":null}`,
	} {
		t.Run(payload, func(t *testing.T) {
			biReader, mlReader := validBI(), validML()
			service := New(biReader, mlReader)
			_, fail := service.Authorize(context.Background(), testToken(payload), testCompanyID, "request-1")
			if fail == nil || fail.Status != http.StatusUnauthorized || fail.Code != "invalid_identity_token" {
				t.Fatalf("Authorize failure = %+v", fail)
			}
			if biReader.feedCalls != 1 || mlReader.companyCalls+mlReader.chatCalls+mlReader.cardCalls != 0 {
				t.Fatalf("expected BI before sub parsing and no ML calls: BI=%d ML=%+v", biReader.feedCalls, mlReader)
			}
		})
	}
}

func TestChatUsesOnlyBIIdentityAndPreservesMLReplyWithProvenance(t *testing.T) {
	service, biReader, mlReader, auth := newFixtures(t)
	result := service.Chat(context.Background(), auth, ChatRequest{CompanyID: testCompanyID, Message: "Что произошло?"}, "request-2")
	if result.Failure != nil {
		t.Fatalf("Chat() failure: %+v", result.Failure)
	}
	if !result.Cache || mlReader.chatCalls != 1 || mlReader.cardCalls != 0 || mlReader.rebuildCalls != 0 {
		t.Fatalf("unexpected chat execution: result=%+v ML=%+v", result, mlReader)
	}
	if mlReader.chatInput.CompanyID != testCompanyID || mlReader.chatInput.UserID != testUserID || mlReader.chatInput.Role != "генеральный директор" || mlReader.chatInput.Message != "Что произошло?" || mlReader.chatInput.ContextCardID != nil {
		t.Fatalf("unexpected ML ChatIn: %+v", mlReader.chatInput)
	}
	encoded, err := json.Marshal(result.Value)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]json.RawMessage
	_ = json.Unmarshal(encoded, &payload)
	for _, field := range []string{"replyId", "createdAt", "content", "citations", "trace", "provenance"} {
		if len(payload[field]) == 0 {
			t.Errorf("chat response lost field %q: %s", field, encoded)
		}
	}
	if biReader.lastParams.PageSize != 1 || biReader.lastParams.CompanyID != testCompanyID {
		t.Fatalf("unexpected BI feed query: %+v", biReader.lastParams)
	}
}

func TestChatWithBIIdUsesOpaqueCardIDAndChecksNativeVersion(t *testing.T) {
	service, biReader, mlReader, auth := newFixtures(t)
	revision := int64(3)
	if fail := service.AuthorizeCard(context.Background(), auth, testCardID, &revision, "request-2"); fail != nil {
		t.Fatalf("AuthorizeCard() failure: %+v", fail)
	}
	result := service.Chat(context.Background(), auth, ChatRequest{CompanyID: testCompanyID, Message: "Вопрос", CardID: &[]string{testCardID}[0], Revision: &revision, ContextVersion: &[]string{testVersion}[0]}, "request-3")
	if result.Failure != nil {
		t.Fatalf("Chat() failure: %+v", result.Failure)
	}
	if biReader.cardCalls != 1 || biReader.lastRevision == nil || *biReader.lastRevision != 3 || mlReader.lastMLCardID != testCardID || mlReader.chatInput.ContextCardID == nil || *mlReader.chatInput.ContextCardID != testCardID {
		t.Fatalf("opaque card path/version was changed: BI=%+v ML=%+v", biReader, mlReader.chatInput)
	}
	if mlReader.companyCalls != 1 || mlReader.cardCalls != 1 || mlReader.chatCalls != 1 {
		t.Fatalf("card chat did not guard context/card before chat: %+v", mlReader)
	}
}

func TestChatUsesNewerMLCardForAuthorizedOlderBIRevision(t *testing.T) {
	service, biReader, mlReader, auth := newFixtures(t)
	newsID := "00000000000040008000000000000003"
	canonicalNewsID, _ := parseNewsID(newsID)
	biReader.card.Data.MLCard = nativeCardJSONWithEvent(7, testCompanyID, testVersion+"|u1", canonicalNewsID)
	setBIEventReference(t, biReader, newsID)
	mlReader.companyContext = contextWithOverrides(2)
	mlReader.cardJSON = nativeCardJSONWithEvent(8, testCompanyID, testVersion+"|u2", newsID)

	revision := int64(3)
	if fail := service.AuthorizeCard(context.Background(), auth, testCardID, &revision, "request-2"); fail != nil {
		t.Fatalf("AuthorizeCard() failure: %+v", fail)
	}
	cardID := testCardID
	result := service.Chat(context.Background(), auth, ChatRequest{
		CompanyID: testCompanyID,
		Message:   "Вопрос по старой ревизии",
		CardID:    &cardID,
		Revision:  &revision,
	}, "request-3")
	if result.Failure != nil {
		t.Fatalf("Chat() failure: %+v", result.Failure)
	}
	if mlReader.chatCalls != 1 || mlReader.chatInput.ContextCardID == nil || *mlReader.chatInput.ContextCardID != testCardID {
		t.Fatalf("newer native card was not sent as the selected card: calls=%d input=%+v", mlReader.chatCalls, mlReader.chatInput)
	}
	if biReader.lastRevision == nil || *biReader.lastRevision != revision {
		t.Fatalf("requested BI revision changed: %v", biReader.lastRevision)
	}

	encoded, err := json.Marshal(result.Value)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &payload); err != nil {
		t.Fatal(err)
	}
	var prov struct {
		BIRevision          int    `json:"bi_revision"`
		MLContextVersion    string `json:"ml_context_version"`
		MLCardVersion       int64  `json:"ml_card_version"`
		CardVersionAdvanced bool   `json:"card_version_advanced"`
	}
	if err := json.Unmarshal(payload["provenance"], &prov); err != nil {
		t.Fatal(err)
	}
	if prov.BIRevision != 3 || prov.MLContextVersion != testVersion+"|u2" || prov.MLCardVersion != 8 || !prov.CardVersionAdvanced {
		t.Fatalf("unexpected advanced-card provenance: %+v (%s)", prov, encoded)
	}
}

func TestChatRejectsUnsafeNewerMLCardFallback(t *testing.T) {
	otherNewsID := "00000000000040008000000000000004"
	canonicalNewsID, _ := parseNewsID("00000000000040008000000000000003")
	tests := []struct {
		name            string
		newsID          string
		originalEventID string
		currentEventID  string
		sourceContext   string
		currentContext  string
		archive         bool
		companyContext  json.RawMessage
	}{
		{name: "unverifiable BI news ID", newsID: "not-a-uuid", originalEventID: canonicalNewsID, currentEventID: canonicalNewsID, currentContext: testVersion},
		{name: "current event differs", newsID: canonicalNewsID, originalEventID: canonicalNewsID, currentEventID: otherNewsID, currentContext: testVersion},
		{name: "trusted BI ML event differs", newsID: canonicalNewsID, originalEventID: otherNewsID, currentEventID: canonicalNewsID, currentContext: testVersion},
		{name: "foreign card context", newsID: canonicalNewsID, originalEventID: canonicalNewsID, currentEventID: canonicalNewsID, currentContext: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		{name: "BI reference context is ahead of ML", newsID: canonicalNewsID, originalEventID: canonicalNewsID, currentEventID: canonicalNewsID, sourceContext: testVersion + "|u3", currentContext: testVersion + "|u2", companyContext: contextWithOverrides(2)},
		{name: "foreign ML base context", newsID: canonicalNewsID, originalEventID: canonicalNewsID, currentEventID: canonicalNewsID, currentContext: testVersion, companyContext: json.RawMessage(`{"origin":"account","context_version":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","raw":{"external_id":"U_100"},"overrides":[]}`)},
		{name: "archive context changed", newsID: canonicalNewsID, originalEventID: canonicalNewsID, currentEventID: canonicalNewsID, currentContext: "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", archive: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service, biReader, mlReader, auth := newFixtures(t)
			sourceContext, sourceCompany := test.sourceContext, testCompanyID
			if sourceContext == "" {
				sourceContext = testVersion
			}
			if test.archive {
				auth.feed.Data.DisplayCompany = json.RawMessage(`{"id":"U_100"}`)
				sourceCompany = "U_100"
				sourceContext = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			}
			biReader.card.Data.MLCard = nativeCardJSONWithEvent(7, sourceCompany, sourceContext, test.originalEventID)
			setBIEventReference(t, biReader, test.newsID)
			mlReader.cardJSON = nativeCardJSONWithEvent(8, sourceCompany, test.currentContext, test.currentEventID)
			if test.companyContext != nil {
				mlReader.companyContext = test.companyContext
			}

			revision := int64(3)
			if fail := service.AuthorizeCard(context.Background(), auth, testCardID, &revision, "request-2"); fail != nil {
				t.Fatalf("AuthorizeCard() failure: %+v", fail)
			}
			cardID := testCardID
			result := service.Chat(context.Background(), auth, ChatRequest{CompanyID: testCompanyID, Message: "question", CardID: &cardID, Revision: &revision}, "request-3")
			if result.Failure == nil || result.Failure.Status != http.StatusConflict || mlReader.chatCalls != 0 {
				t.Fatalf("unsafe newer-card fallback was accepted: failure=%+v ML=%+v", result.Failure, mlReader)
			}
		})
	}
}

func TestReanalyzeRejectsNewerMLCardForOlderBIRevision(t *testing.T) {
	service, biReader, mlReader, auth := newFixtures(t)
	newsID := "00000000-0000-4000-8000-000000000003"
	biReader.card.Data.MLCard = nativeCardJSONWithEvent(7, testCompanyID, testVersion, newsID)
	setBIEventReference(t, biReader, newsID)
	mlReader.cardJSON = nativeCardJSONWithEvent(8, testCompanyID, testVersion, newsID)

	revision := int64(3)
	if fail := service.AuthorizeCard(context.Background(), auth, testCardID, &revision, "request-2"); fail != nil {
		t.Fatalf("AuthorizeCard() failure: %+v", fail)
	}
	result := service.Reanalyze(context.Background(), auth, testCardID, ReanalyzeRequest{CompanyID: testCompanyID, Revision: revision}, "request-3")
	if result.Failure == nil || result.Failure.Status != http.StatusConflict || mlReader.rebuildCalls != 0 {
		t.Fatalf("reanalyze accepted a newer ML card: failure=%+v ML=%+v", result.Failure, mlReader)
	}
}

func TestCardContextUsesBIBaseAndMLOverrideEffectiveVersion(t *testing.T) {
	biReader, mlReader := validBI(), validML()
	biReader.card.Data.MLCard = nativeCardJSON(testVersion + "|u4")
	mlReader.companyContext = contextWithOverrides(4)
	mlReader.cardJSON = cardJSONWithContext(7, testVersion+"|u4")
	service := New(biReader, mlReader)
	auth, fail := service.Authorize(context.Background(), testToken(`{"sub":"`+testUserID+`"}`), testCompanyID, "request-1")
	if fail != nil {
		t.Fatal(fail)
	}
	revision := int64(3)
	if fail := service.AuthorizeCard(context.Background(), auth, testCardID, &revision, "request-2"); fail != nil {
		t.Fatalf("BI card with effective override version was rejected: %+v", fail)
	}
	result := service.Chat(context.Background(), auth, ChatRequest{CompanyID: testCompanyID, Message: "question", CardID: &[]string{testCardID}[0], Revision: &revision}, "request-3")
	if result.Failure != nil || mlReader.chatCalls != 1 || mlReader.companyCalls != 1 || mlReader.cardCalls != 1 {
		t.Fatalf("matching BI/ML override version was not accepted: failure=%+v ML=%+v", result.Failure, mlReader)
	}
	encoded, _ := json.Marshal(result.Value)
	if !strings.Contains(string(encoded), `"bi_context_version":"`+testVersion+`"`) || !strings.Contains(string(encoded), `"ml_context_version":"`+testVersion+`|u4"`) {
		t.Fatalf("provenance did not distinguish base from effective context version: %s", encoded)
	}
}

func TestCardContextRejectsOverrideDivergenceBeforeChat(t *testing.T) {
	biReader, mlReader := validBI(), validML()
	biReader.card.Data.MLCard = nativeCardJSON(testVersion + "|u4")
	mlReader.companyContext = contextWithOverrides(5)
	mlReader.cardJSON = cardJSONWithContext(7, testVersion+"|u5")
	service := New(biReader, mlReader)
	auth, fail := service.Authorize(context.Background(), testToken(`{"sub":"`+testUserID+`"}`), testCompanyID, "request-1")
	if fail != nil {
		t.Fatal(fail)
	}
	revision := int64(3)
	if fail := service.AuthorizeCard(context.Background(), auth, testCardID, &revision, "request-2"); fail != nil {
		t.Fatal(fail)
	}
	result := service.Chat(context.Background(), auth, ChatRequest{CompanyID: testCompanyID, Message: "question", CardID: &[]string{testCardID}[0], Revision: &revision}, "request-3")
	if result.Failure == nil || result.Failure.Status != http.StatusConflict || mlReader.chatCalls != 0 {
		t.Fatalf("divergent BI/native override version was not rejected before chat: failure=%+v ML=%+v", result.Failure, mlReader)
	}
}

func TestChatRejectsExpectedContextMismatchBeforeML(t *testing.T) {
	service, _, mlReader, auth := newFixtures(t)
	wrong := "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	result := service.Chat(context.Background(), auth, ChatRequest{CompanyID: testCompanyID, Message: "question", ContextVersion: &wrong}, "request-2")
	if result.Failure == nil || result.Failure.Status != http.StatusConflict || mlReader.companyCalls+mlReader.cardCalls+mlReader.chatCalls != 0 {
		t.Fatalf("expected context conflict before ML, result=%+v ML=%+v", result, mlReader)
	}
}

func TestChatGuardsContextSnapshotAndMLIdentityBeforeMutation(t *testing.T) {
	tests := []struct {
		name       string
		mutateBI   func(*fakeBI)
		mutateML   func(*fakeML)
		wantStatus int
	}{
		{name: "missing no-card company snapshot", mutateBI: func(b *fakeBI) { b.feed.Data.Company = json.RawMessage(`null`) }, wantStatus: http.StatusConflict},
		{name: "missing no-card analysis", mutateBI: func(b *fakeBI) { b.feed.Data.Analysis = nil }, wantStatus: http.StatusConflict},
		{name: "snapshot company UUID mismatch", mutateBI: func(b *fakeBI) {
			b.snapshot = json.RawMessage(`{"company":{"id":"00000000-0000-4000-8000-000000000009","external_id":"U_100"}}`)
		}, wantStatus: http.StatusConflict},
		{name: "snapshot external mismatch", mutateBI: func(b *fakeBI) {
			b.snapshot = json.RawMessage(`{"company":{"id":"` + testCompanyID + `","external_id":"U_101"}}`)
		}, wantStatus: http.StatusConflict},
		{name: "ML context from csv", mutateML: func(m *fakeML) {
			m.companyContext = json.RawMessage(`{"origin":"data","context_version":"` + testVersion + `","raw":{"external_id":"U_100"},"overrides":[]}`)
		}, wantStatus: http.StatusConflict},
		{name: "ML external mismatch", mutateML: func(m *fakeML) {
			m.companyContext = json.RawMessage(`{"origin":"account","context_version":"` + testVersion + `","raw":{"external_id":"U_101"},"overrides":[]}`)
		}, wantStatus: http.StatusConflict},
		{name: "ML context mismatch", mutateML: func(m *fakeML) {
			m.companyContext = json.RawMessage(`{"origin":"account","context_version":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","raw":{"external_id":"U_100"},"overrides":[]}`)
		}, wantStatus: http.StatusConflict},
		{name: "ML context version is not the BI base", mutateML: func(m *fakeML) {
			m.companyContext = json.RawMessage(`{"origin":"account","context_version":"` + testVersion + `|u2","raw":{"external_id":"U_100"},"overrides":[{"version":2}]}`)
		}, wantStatus: http.StatusConflict},
		{name: "missing override history", mutateML: func(m *fakeML) {
			m.companyContext = json.RawMessage(`{"origin":"account","context_version":"` + testVersion + `","raw":{"external_id":"U_100"}}`)
		}, wantStatus: http.StatusConflict},
		{name: "invalid latest ML override version", mutateML: func(m *fakeML) {
			m.companyContext = json.RawMessage(`{"origin":"account","context_version":"` + testVersion + `","raw":{"external_id":"U_100"},"overrides":[{"version":0}]}`)
		}, wantStatus: http.StatusConflict},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			biReader, mlReader := validBI(), validML()
			if test.mutateBI != nil {
				test.mutateBI(biReader)
			}
			if test.mutateML != nil {
				test.mutateML(mlReader)
			}
			service := New(biReader, mlReader)
			auth, fail := service.Authorize(context.Background(), testToken(`{"sub":"`+testUserID+`"}`), testCompanyID, "request-1")
			if fail != nil {
				t.Fatalf("Authorize() failure: %+v", fail)
			}
			result := service.Chat(context.Background(), auth, ChatRequest{CompanyID: testCompanyID, Message: "question"}, "request-2")
			if result.Failure == nil || result.Failure.Status != test.wantStatus {
				t.Fatalf("Chat() failure = %+v, want status %d", result.Failure, test.wantStatus)
			}
			if mlReader.chatCalls != 0 {
				t.Fatalf("ML chat mutation ran despite failed preflight: %+v", mlReader)
			}
		})
	}
}

func TestCardChatRejectsBIAndMLStalenessBeforeChat(t *testing.T) {
	tests := []struct {
		name       string
		mutateBI   func(*fakeBI)
		mutateML   func(*fakeML)
		wantStatus int
	}{
		{name: "BI company mismatch", mutateBI: func(b *fakeBI) { b.card.Data.CompanyID = "00000000-0000-4000-8000-000000000009" }, wantStatus: http.StatusBadGateway},
		{name: "BI native card_id mismatch", mutateBI: func(b *fakeBI) {
			b.card.Data.MLCard = json.RawMessage(`{"id":"` + testCardID + `","company_id":"` + testCompanyID + `","version":7,"context_version":"` + testVersion + `"}`)
		}, wantStatus: http.StatusBadGateway},
		{name: "ML card id mismatch", mutateML: func(m *fakeML) {
			m.cardJSON = json.RawMessage(`{"card_id":"another","company_id":"` + testCompanyID + `","version":7,"context_version":"` + testVersion + `","event_id":"event-1"}`)
		}, wantStatus: http.StatusConflict},
		{name: "ML card company mismatch", mutateML: func(m *fakeML) {
			m.cardJSON = json.RawMessage(`{"card_id":"` + testCardID + `","company_id":"00000000-0000-4000-8000-000000000009","version":7,"context_version":"` + testVersion + `","event_id":"event-1"}`)
		}, wantStatus: http.StatusConflict},
		{name: "ML card stale version", mutateML: func(m *fakeML) {
			m.cardJSON = json.RawMessage(`{"card_id":"` + testCardID + `","company_id":"` + testCompanyID + `","version":6,"context_version":"` + testVersion + `","event_id":"event-1"}`)
		}, wantStatus: http.StatusConflict},
		{name: "ML card stale context", mutateML: func(m *fakeML) {
			m.cardJSON = json.RawMessage(`{"card_id":"` + testCardID + `","company_id":"` + testCompanyID + `","version":7,"context_version":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event_id":"event-1"}`)
		}, wantStatus: http.StatusConflict},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			biReader, mlReader := validBI(), validML()
			if test.mutateBI != nil {
				test.mutateBI(biReader)
			}
			if test.mutateML != nil {
				test.mutateML(mlReader)
			}
			service := New(biReader, mlReader)
			auth, fail := service.Authorize(context.Background(), testToken(`{"sub":"`+testUserID+`"}`), testCompanyID, "request-1")
			if fail != nil {
				t.Fatal(fail)
			}
			revision := int64(3)
			if test.mutateBI == nil || test.name != "BI company mismatch" && test.name != "BI native card_id mismatch" {
				if fail := service.AuthorizeCard(context.Background(), auth, testCardID, &revision, "request-2"); fail != nil {
					t.Fatalf("AuthorizeCard failure unexpectedly: %+v", fail)
				}
			}
			result := service.Chat(context.Background(), auth, ChatRequest{CompanyID: testCompanyID, Message: "question", CardID: &[]string{testCardID}[0], Revision: &revision}, "request-3")
			if result.Failure == nil || result.Failure.Status != test.wantStatus || mlReader.chatCalls != 0 {
				t.Fatalf("expected stale card guard before chat: failure=%+v ML=%+v", result.Failure, mlReader)
			}
		})
	}
}

func TestReanalyzeUsesTypedRebuildAndValidatesReturnedVersion(t *testing.T) {
	service, biReader, mlReader, auth := newFixtures(t)
	revision, instruction := int64(3), "проверь уточнение"
	if fail := service.AuthorizeCard(context.Background(), auth, testCardID, &revision, "request-2"); fail != nil {
		t.Fatal(fail)
	}
	mlReader.rebuildJSON = cardJSON(8)
	mlReader.chatCalls = 0
	// Rebuild's before-version is read separately from the current ML card.
	// The fixture starts at version 7, and the successful rebuild returns v8.
	input := ReanalyzeRequest{CompanyID: testCompanyID, Revision: revision, Instruction: &instruction}
	result := service.Reanalyze(context.Background(), auth, testCardID, input, "request-3")
	if result.Failure != nil {
		t.Fatalf("Reanalyze() failure: %+v", result.Failure)
	}
	if !result.Cache || mlReader.rebuildCalls != 1 || mlReader.rebuildCardID != testCardID || mlReader.rebuildInstruction == nil || *mlReader.rebuildInstruction != instruction {
		t.Fatalf("unexpected rebuild call: %+v", mlReader)
	}
	if biReader.lastRevision == nil || *biReader.lastRevision != revision {
		t.Fatalf("BI revision changed: %v", biReader.lastRevision)
	}
	encoded, _ := json.Marshal(result.Value)
	if !strings.Contains(string(encoded), `"bi_revision_unchanged":true`) || !strings.Contains(string(encoded), `"version":8`) {
		t.Fatalf("reanalyze response missing native card/provenance: %s", encoded)
	}
}

func TestReanalyzeReturnsMLChangesWhenNoNewVersionWasBuilt(t *testing.T) {
	service, _, mlReader, auth := newFixtures(t)
	mlReader.rebuildJSON = json.RawMessage(strings.TrimSuffix(string(cardJSON(7)), "}") +
		`,"changes":{"rebuilt":false,"from_version":7,"to_version":7,"blocks":{},"channels":[]}}`)
	input := ReanalyzeRequest{CompanyID: testCompanyID, Revision: 3}
	result := service.Reanalyze(context.Background(), auth, testCardID, input, "rebuild")
	if result.Failure != nil || !result.Cache {
		t.Fatalf("known rebuild outcome was rejected: %+v", result)
	}
	if _, ok := result.Value.(map[string]any)["changes"]; !ok {
		t.Fatal("response lost the top-level changes")
	}
}

func TestUnchangedArchiveCardRetainsItsOriginalContext(t *testing.T) {
	for _, nativeContext := range []string{`null`, `"sha256:` + strings.Repeat("b", 64) + `"`} {
		t.Run(nativeContext, func(t *testing.T) {
			service, biReader, mlReader, auth := newFixtures(t)
			auth.feed.Data.DisplayCompany = json.RawMessage(`{"id":"U_100"}`)
			raw := fmt.Sprintf(`{"card_id":%q,"company_id":"U_100","version":7,"context_version":%s,"event_id":"event-1"}`, testCardID, nativeContext)
			biReader.card.Data.MLCard = json.RawMessage(raw)
			mlReader.cardJSON = json.RawMessage(raw)
			mlReader.rebuildJSON = json.RawMessage(strings.TrimSuffix(raw, "}") +
				`,"changes":{"rebuilt":false,"from_version":7,"to_version":7,"blocks":{},"channels":[]}}`)

			input := ReanalyzeRequest{CompanyID: testCompanyID, Revision: 3}
			result := service.Reanalyze(context.Background(), auth, testCardID, input, "archive-rebuild")
			if result.Failure != nil || !result.Cache {
				t.Fatalf("known unchanged archive card was rejected: %+v", result)
			}
			if _, ok := result.Value.(map[string]any)["changes"]; !ok {
				t.Fatal("response lost the top-level changes")
			}
		})
	}
}

func TestArchiveCardUsesAuthorizedPresentationCompany(t *testing.T) {
	service, biReader, mlReader, auth := newFixtures(t)
	auth.feed.Data.DisplayCompany = json.RawMessage(`{"id":"U_100"}`)
	archiveVersion := "sha256:" + strings.Repeat("b", 64)
	mlReader.cardJSON = json.RawMessage(fmt.Sprintf(`{"card_id":%q,"company_id":"U_100","version":7,"context_version":%q,"event_id":"event-1"}`, testCardID, archiveVersion))
	biReader.card.Data.MLCard = mlReader.cardJSON
	cardID, revision := testCardID, int64(3)
	ctx := context.Background()
	reply := service.Chat(ctx, auth, ChatRequest{CompanyID: testCompanyID, Message: "Что случилось?", CardID: &cardID, Revision: &revision}, "chat")
	if reply.Failure != nil || mlReader.chatInput.CompanyID != "U_100" || mlReader.chatInput.ProfileID != testUserID+":U_100" {
		t.Fatalf("archived card chat: failure=%+v input=%+v", reply.Failure, mlReader.chatInput)
	}
	mlReader.rebuildJSON = json.RawMessage(fmt.Sprintf(`{"card_id":%q,"company_id":"U_100","version":8,"context_version":%q,"event_id":"event-1"}`, testCardID, testVersion))
	reanalysis := service.Reanalyze(ctx, auth, cardID, ReanalyzeRequest{CompanyID: testCompanyID, Revision: revision}, "rebuild")
	if reanalysis.Failure != nil || mlReader.rebuildCalls != 1 {
		t.Fatalf("archived card rebuild: failure=%+v calls=%d", reanalysis.Failure, mlReader.rebuildCalls)
	}

	biReader.card.Data.MLCard = json.RawMessage(strings.ReplaceAll(string(mlReader.cardJSON), "U_100", "U_101"))
	denied := service.Chat(ctx, auth, ChatRequest{CompanyID: testCompanyID, Message: "Что случилось?", CardID: &cardID, Revision: &revision}, "foreign-card")
	if denied.Failure == nil || mlReader.chatCalls != 1 {
		t.Fatal("another company's archived card was sent to ML")
	}
}

func TestChatUsesOnlyAuthorizedArchivePresentationID(t *testing.T) {
	for _, tc := range []struct {
		name       string
		externalID string
		display    string
		companyID  string
		profileID  string
	}{
		{"archive", "U_100", `{"id":"U_100"}`, "U_100", testUserID + ":U_100"},
		{"foreign ID", "U_100", `{"id":"U_101"}`, testCompanyID, ""},
		{"duplicate ID", "U_100", `{"id":"U_101","id":"U_100"}`, testCompanyID, ""},
		{"other external ID format", "company-100", `{"id":"company-100"}`, testCompanyID, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, biReader, mlReader, auth := newFixtures(t)
			auth.feed.Data.DisplayCompany = json.RawMessage(tc.display)
			auth.feed.Data.Company = json.RawMessage(strings.ReplaceAll(string(auth.feed.Data.Company), "U_100", tc.externalID))
			biReader.snapshot = json.RawMessage(strings.ReplaceAll(string(biReader.snapshot), "U_100", tc.externalID))
			mlReader.companyContext = json.RawMessage(strings.ReplaceAll(string(mlReader.companyContext), "U_100", tc.externalID))
			result := service.Chat(context.Background(), auth, ChatRequest{CompanyID: testCompanyID, Message: "Что случилось?"}, "chat")
			if result.Failure != nil || mlReader.chatInput.CompanyID != tc.companyID || mlReader.chatInput.ProfileID != tc.profileID {
				t.Fatalf("Chat() failure=%+v input=%+v", result.Failure, mlReader.chatInput)
			}
		})
	}
}

func TestChatPreservesMLResultWhenBIRefreshFails(t *testing.T) {
	service, biReader, mlReader, auth := newFixtures(t)
	refresher := &refreshingBI{fakeBI: biReader, refreshErr: errors.New("BI unavailable")}
	service.bi = refresher
	ctx := context.Background()
	input := ChatRequest{CompanyID: testCompanyID, Message: "Что случилось?"}
	result := service.Chat(ctx, auth, input, "chat")
	if result.Failure != nil || refresher.refreshCalls != 0 {
		t.Fatalf("plain Chat() failure=%+v refresh calls=%d", result.Failure, refresher.refreshCalls)
	}
	if payload := result.Value.(map[string]json.RawMessage); payload["presentation_sync"] != nil {
		t.Fatalf("plain chat returned a refresh result: %s", payload["presentation_sync"])
	}

	mlReader.chatJSON = json.RawMessage(`{"content":"Готово","profile":{"version":2}}`)
	input.Message = "Измени профиль"
	result = service.Chat(ctx, auth, input, "change")
	if result.Failure != nil || !result.Cache || mlReader.chatCalls != 2 || refresher.refreshCalls != 1 ||
		refresher.lastToken != auth.token || refresher.lastCardID != testCompanyID {
		t.Fatalf("mutating Chat() failure=%+v ML calls=%d refresh calls=%d", result.Failure, mlReader.chatCalls, refresher.refreshCalls)
	}
	payload := result.Value.(map[string]json.RawMessage)
	if string(payload["presentation_sync"]) != `"pending"` || string(payload["content"]) != `"Готово"` {
		t.Fatalf("mutating Chat() returned %v", payload)
	}
}

func TestReanalyzeReturnsCacheableOutcomeUnknownWithoutAutomaticRetry(t *testing.T) {
	service, _, mlReader, auth := newFixtures(t)
	revision := int64(3)
	if fail := service.AuthorizeCard(context.Background(), auth, testCardID, &revision, "request-2"); fail != nil {
		t.Fatal(fail)
	}
	mlReader.rebuildError = &ml.UpstreamError{Kind: ml.ErrorNetwork}
	result := service.Reanalyze(context.Background(), auth, testCardID, ReanalyzeRequest{CompanyID: testCompanyID, Revision: revision}, "request-3")
	if result.Failure == nil || result.Failure.Code != "outcome_unknown" || !result.Cache || mlReader.rebuildCalls != 1 {
		t.Fatalf("unexpected unknown outcome: result=%+v rebuildCalls=%d", result, mlReader.rebuildCalls)
	}
}

func TestMLOverridesAreComparedAsEffectiveVersion(t *testing.T) {
	biReader, mlReader := validBI(), validML()
	biReader.feed.Data.Company = json.RawMessage(`{"id":"` + testCompanyID + `","external_id":"U_100"}`)
	mlReader.companyContext = contextWithOverrides(4)
	service := New(biReader, mlReader)
	auth, fail := service.Authorize(context.Background(), testToken(`{"sub":"`+testUserID+`"}`), testCompanyID, "request-1")
	if fail != nil {
		t.Fatal(fail)
	}
	result := service.Chat(context.Background(), auth, ChatRequest{CompanyID: testCompanyID, Message: "question"}, "request-2")
	if result.Failure != nil || mlReader.chatCalls != 1 {
		t.Fatalf("current overrides should be allowed for general chat: %+v ML=%+v", result.Failure, mlReader)
	}
	encoded, _ := json.Marshal(result.Value)
	if !strings.Contains(string(encoded), testVersion+"|u4") {
		t.Fatalf("chat provenance did not include effective override version: %s", encoded)
	}
}

func TestUnknownRoleAndBIDenialStopBeforeML(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*fakeBI)
		want  int
	}{
		{name: "unknown role", setup: func(b *fakeBI) { b.feed.Data.Role = "administrator" }, want: http.StatusBadGateway},
		{name: "forbidden", setup: func(b *fakeBI) { b.feedErr = &bi.UpstreamError{Kind: bi.ErrorHTTP, StatusCode: http.StatusForbidden} }, want: http.StatusForbidden},
		{name: "BI server error", setup: func(b *fakeBI) {
			b.feedErr = &bi.UpstreamError{Kind: bi.ErrorHTTP, StatusCode: http.StatusInternalServerError}
		}, want: http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			biReader, mlReader := validBI(), validML()
			tc.setup(biReader)
			service := New(biReader, mlReader)
			_, fail := service.Authorize(context.Background(), testToken(`{"sub":"`+testUserID+`"}`), testCompanyID, "request-1")
			if fail == nil || fail.Status != tc.want || mlReader.companyCalls+mlReader.chatCalls+mlReader.cardCalls+mlReader.rebuildCalls != 0 {
				t.Fatalf("unexpected authorization result: failure=%+v ml=%+v", fail, mlReader)
			}
		})
	}
}

func testToken(payload string) string {
	return "header." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".signature"
}

func cardJSON(version int64) json.RawMessage {
	return cardJSONWithContext(version, testVersion)
}

func nativeCardJSONWithEvent(version int64, companyID, contextVersion, eventID string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"card_id":%q,"company_id":%q,"version":%d,"context_version":%q,"event_id":%q}`, testCardID, companyID, version, contextVersion, eventID))
}

func setBIEventReference(t *testing.T, reader *fakeBI, newsID string) {
	t.Helper()
	card := reader.card.Data
	card.NewsID = newsID
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("marshal BI card fixture: %v", err)
	}
	reader.card = bi.CardResult{Data: card, Raw: raw}
}

func cardJSONWithContext(version int64, contextVersion string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"card_id":%q,"company_id":%q,"version":%d,"context_version":%q,"event_id":"event-1"}`, testCardID, testCompanyID, version, contextVersion))
}

func nativeCardJSON(contextVersion string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"card_id":%q,"company_id":%q,"version":7,"context_version":%q,"event_id":"event-1"}`, testCardID, testCompanyID, contextVersion))
}

func contextWithOverrides(version int) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"origin":"account","context_version":%q,"raw":{"external_id":"U_100"},"overrides":[{"version":%d,"fixture":"synthetic"}]}`, testVersion, version))
}
