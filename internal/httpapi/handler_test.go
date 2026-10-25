package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/bi"
)

type stubBI struct {
	feedCalls      int
	cardCalls      int
	contextCalls   int
	readyCalls     int
	token          string
	requestID      string
	feedParams     bi.FeedParams
	cardID         string
	cardRevision   *int64
	companyID      string
	contextVersion string
	feedBody       json.RawMessage
	cardBody       json.RawMessage
	contextBody    json.RawMessage
	feedErr        error
	cardErr        error
	contextErr     error
	readyErr       error
}

func (s *stubBI) Feed(_ context.Context, token string, params bi.FeedParams, requestID string) (bi.FeedResult, error) {
	s.feedCalls++
	s.token, s.requestID, s.feedParams = token, requestID, params
	return bi.FeedResult{Raw: s.feedBody}, s.feedErr
}

func (s *stubBI) Card(_ context.Context, token, cardID string, revision *int64, requestID string) (bi.CardResult, error) {
	s.cardCalls++
	s.token, s.requestID, s.cardID, s.cardRevision = token, requestID, cardID, revision
	return bi.CardResult{Raw: s.cardBody}, s.cardErr
}

func (s *stubBI) CompanyContext(_ context.Context, token, companyID, contextVersion, requestID string) (json.RawMessage, error) {
	s.contextCalls++
	s.token, s.requestID, s.companyID, s.contextVersion = token, requestID, companyID, contextVersion
	return s.contextBody, s.contextErr
}

func (s *stubBI) Ready(_ context.Context, _ string) error {
	s.readyCalls++
	return s.readyErr
}

func TestProtectedReadRoutesRequireExactlyOneBearer(t *testing.T) {
	cases := []struct {
		name    string
		headers http.Header
	}{
		{name: "missing"},
		{name: "service key only", headers: http.Header{"X-Service-Key": []string{"internal"}}},
		{name: "malformed bearer", headers: http.Header{"Authorization": []string{"Bearer bad,token"}}},
		{name: "duplicate bearer", headers: http.Header{"Authorization": []string{"Bearer first", "Bearer second"}}},
		{name: "basic", headers: http.Header{"Authorization": []string{"Basic abc"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := &stubBI{}
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/v1/feed?company_id=00000000-0000-4000-8000-000000000001", nil)
			request.Header = tc.headers.Clone()
			New(backend).ServeHTTP(recorder, request)
			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", recorder.Code)
			}
			if recorder.Header().Get("WWW-Authenticate") != "Bearer" || backend.feedCalls != 0 {
				t.Fatalf("missing challenge or upstream call: headers=%v calls=%d", recorder.Header(), backend.feedCalls)
			}
		})
	}
}

func TestFeedForwardsOnlyAllowlistedQueryAndPreservesFullBIJSON(t *testing.T) {
	const source = `{"company_id":"00000000-0000-4000-8000-000000000001","items":[{"card":{"card_id":"U_20300_1","ml_card":{"version":"v1","instruction":"preserve","new_field":{"x":1}}}}]}`
	backend := &stubBI{feedBody: json.RawMessage(source)}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/feed?company_id=00000000-0000-4000-8000-000000000001&page_size=1&period=7d", nil)
	request.Header.Set("Authorization", "Bearer opaque-token.123")
	request.Header.Set("X-User-Role", "ADMIN")
	request.Header.Set("X-Request-ID", "spoofed-request")
	New(backend).ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK || recorder.Body.String() != source {
		t.Fatalf("status/body changed: %d %s", recorder.Code, recorder.Body.String())
	}
	if backend.feedCalls != 1 || backend.token != "opaque-token.123" || backend.feedParams.CompanyID != "00000000-0000-4000-8000-000000000001" || backend.feedParams.PageSize != 1 || backend.feedParams.Period != "7d" {
		t.Fatalf("unexpected BI request: %#v", backend)
	}
	if backend.requestID == "" || backend.requestID == "spoofed-request" || recorder.Header().Get("X-Request-ID") != backend.requestID {
		t.Fatalf("request ID was not replaced: backend=%q response=%q", backend.requestID, recorder.Header().Get("X-Request-ID"))
	}
}

func TestFeedRejectsIdentityOverridesAndArbitraryQuery(t *testing.T) {
	for _, query := range []string{
		"company_id=00000000-0000-4000-8000-000000000001&role=CFO",
		"company_id=00000000-0000-4000-8000-000000000001&requested_by=00000000-0000-4000-8000-000000000002",
		"company_id=00000000-0000-4000-8000-000000000001&path=/v1/analyses",
		"company_id=00000000-0000-4000-8000-000000000001&page_size=1&page_size=2",
		"company_id=00000000-0000-4000-8000-000000000001&page=",
	} {
		t.Run(query, func(t *testing.T) {
			backend := &stubBI{}
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/v1/feed?"+query, nil)
			request.Header.Set("Authorization", "Bearer token.1")
			New(backend).ServeHTTP(recorder, request)
			if recorder.Code != http.StatusBadRequest || backend.feedCalls != 0 {
				t.Fatalf("status=%d upstreamCalls=%d", recorder.Code, backend.feedCalls)
			}
		})
	}
}

func TestCardKeepsOpaqueIDAndBIRevisionSeparate(t *testing.T) {
	backend := &stubBI{cardBody: json.RawMessage(`{"card_id":"U_20300_1:card","revision":2,"ml_card":{"version":"model-v7"}}`)}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/cards/U_20300_1:card?revision=2", nil)
	request.Header.Set("Authorization", "Bearer token.1")
	New(backend).ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || backend.cardID != "U_20300_1:card" || backend.cardRevision == nil || *backend.cardRevision != 2 {
		t.Fatalf("status=%d card=%q revision=%v", recorder.Code, backend.cardID, backend.cardRevision)
	}
}

func TestCardRejectsUnsafeIDsAndDuplicateOrEmptyRevision(t *testing.T) {
	for _, path := range []string{
		"/v1/cards/%2Fetc",
		"/v1/cards/card?revision=1&revision=2",
		"/v1/cards/card?revision=",
	} {
		t.Run(path, func(t *testing.T) {
			backend := &stubBI{}
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, path, nil)
			request.Header.Set("Authorization", "Bearer token.1")
			New(backend).ServeHTTP(recorder, request)
			if recorder.Code != http.StatusBadRequest || backend.cardCalls != 0 {
				t.Fatalf("status=%d upstreamCalls=%d", recorder.Code, backend.cardCalls)
			}
		})
	}
	for _, value := range []string{"", ".", "..", "a/b", "a\\b", strings.Repeat("x", 251)} {
		if validCardID(value) {
			t.Errorf("validCardID(%q) = true, want false", value)
		}
	}
	if !validCardID(strings.Repeat("я", 250)) {
		t.Fatal("validCardID rejected a source-valid 250-character ID")
	}
}

func TestCompanyContextValidatesUUIDAndVersionBeforeBI(t *testing.T) {
	for _, path := range []string{
		"/v1/companies/U_100/contexts/sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"/v1/companies/00000000-0000-4000-8000-000000000001/contexts/sha256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	} {
		t.Run(path, func(t *testing.T) {
			backend := &stubBI{}
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, path, nil)
			request.Header.Set("Authorization", "Bearer token.1")
			New(backend).ServeHTTP(recorder, request)
			if recorder.Code != http.StatusBadRequest || backend.contextCalls != 0 {
				t.Fatalf("status=%d upstreamCalls=%d", recorder.Code, backend.contextCalls)
			}
		})
	}
}

func TestUpstreamErrorsPreserveSafe4xxAndMapServerFailure(t *testing.T) {
	for _, tc := range []struct {
		upstream int
		want     int
	}{
		{upstream: http.StatusForbidden, want: http.StatusForbidden},
		{upstream: http.StatusNotFound, want: http.StatusNotFound},
		{upstream: http.StatusInternalServerError, want: http.StatusBadGateway},
	} {
		backend := &stubBI{feedErr: &bi.UpstreamError{Kind: bi.ErrorHTTP, StatusCode: tc.upstream}}
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/v1/feed?company_id=00000000-0000-4000-8000-000000000001", nil)
		request.Header.Set("Authorization", "Bearer token.1")
		New(backend).ServeHTTP(recorder, request)
		if recorder.Code != tc.want {
			t.Fatalf("upstream status %d became %d, want %d", tc.upstream, recorder.Code, tc.want)
		}
		if strings.Contains(recorder.Body.String(), "upstream") && strings.Contains(recorder.Body.String(), "payload") {
			t.Fatalf("unexpected upstream body was exposed: %s", recorder.Body.String())
		}
	}
}

func TestReadyIsPublicAndUsesOnlyBIProbe(t *testing.T) {
	backend := &stubBI{}
	recorder := httptest.NewRecorder()
	New(backend).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recorder.Code != http.StatusOK || backend.readyCalls != 1 || backend.feedCalls+backend.cardCalls+backend.contextCalls != 0 {
		t.Fatalf("status=%d calls=%#v", recorder.Code, backend)
	}
}

func TestOpenAPIDocumentIsValidAndListsCurrentAPI(t *testing.T) {
	backend := &stubBI{}
	recorder := httptest.NewRecorder()
	New(backend).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	if recorder.Code != http.StatusOK || !json.Valid(recorder.Body.Bytes()) {
		t.Fatalf("OpenAPI response status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var document struct {
		Paths map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{
		"/v1/feed",
		"/v1/cards/{card_id}",
		"/v1/companies/{company_uuid}/contexts/{context_version}",
		"/v1/conversations",
		"/v1/conversations/{conversation_id}",
		"/v1/conversations/{conversation_id}/history",
		"/v1/chat",
		"/v1/cards/{card_id}/reanalyze",
	} {
		if len(document.Paths[route]) == 0 {
			t.Errorf("OpenAPI is missing %s", route)
		}
	}
}

func TestBiFailureDoesNotLeakErrorDetails(t *testing.T) {
	backend := &stubBI{feedErr: errors.New("private upstream response")}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/feed?company_id=00000000-0000-4000-8000-000000000001", nil)
	request.Header.Set("Authorization", "Bearer token.1")
	New(backend).ServeHTTP(recorder, request)
	if strings.Contains(recorder.Body.String(), "private upstream response") {
		t.Fatalf("error details leaked: %s", recorder.Body.String())
	}
}
