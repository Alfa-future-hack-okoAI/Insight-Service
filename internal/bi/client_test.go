package bi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func testClient(t *testing.T, maxBytes int64, roundTrip roundTripFunc) *Client {
	t.Helper()
	baseURL, err := url.Parse("http://bi.local")
	if err != nil {
		t.Fatal(err)
	}
	return &Client{
		baseURL:  baseURL,
		http:     newHTTPClient(roundTrip, time.Second),
		maxBytes: maxBytes,
		timeout:  time.Second,
	}
}

func response(request *http.Request, status int, body string, headers http.Header) *http.Response {
	if headers == nil {
		headers = make(http.Header)
	}
	return &http.Response{
		StatusCode: status,
		Header:     headers,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    request,
	}
}

func TestFeedUsesAllowlistedQueryAndReturnsCompleteSourceJSON(t *testing.T) {
	const source = `{"company_id":"00000000-0000-4000-8000-000000000001","items":[{"card":{"card_id":"U_20300_1","ml_card":{"version":"v1","instruction":"keep all source fields","feature_table":{"k":"v"}}}}]}`
	var gotRequest *http.Request
	client := testClient(t, 1024, func(request *http.Request) (*http.Response, error) {
		gotRequest = request
		return response(request, http.StatusOK, source, http.Header{"Content-Type": []string{"application/json"}}), nil
	})

	got, err := client.Feed(context.Background(), "signed.jwt.token", FeedParams{
		CompanyID: "00000000-0000-4000-8000-000000000001",
		PageSize:  1,
		Scope:     "company",
	}, "00000000-0000-4000-8000-000000000002")
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Raw) != source || !json.Valid(got.Raw) {
		t.Fatalf("response changed or became invalid: %s", got.Raw)
	}
	if got.Data.CompanyID != "00000000-0000-4000-8000-000000000001" || got.Data.Items[0].Card.CardID != "U_20300_1" {
		t.Fatalf("typed feed response missing stable fields: %#v", got.Data)
	}
	if !strings.Contains(string(got.Data.Items[0].Card.Raw), `"feature_table":{"k":"v"}`) {
		t.Fatalf("nested card did not retain full original JSON: %s", got.Data.Items[0].Card.Raw)
	}
	if gotRequest.URL.Path != "/v1/feed" || gotRequest.URL.Query().Get("page_size") != "1" || len(gotRequest.URL.Query()) != 3 {
		t.Fatalf("unexpected upstream target: %s", gotRequest.URL.String())
	}
	if gotRequest.Header.Get("Authorization") != "Bearer signed.jwt.token" || gotRequest.Header.Get("Accept") != "application/json" || gotRequest.Header.Get("X-Request-ID") != "00000000-0000-4000-8000-000000000002" {
		t.Fatalf("required headers missing: %#v", gotRequest.Header)
	}
	for _, forbidden := range []string{"X-User-Role", "X-Role", "X-Service-Key", "Cookie"} {
		if gotRequest.Header.Get(forbidden) != "" {
			t.Fatalf("unexpected forwarded header %q", forbidden)
		}
	}
}

func TestChatAccessUsesScopedInternalEndpointAndOriginalBearer(t *testing.T) {
	var gotRequest *http.Request
	client := testClient(t, 1024, func(request *http.Request) (*http.Response, error) {
		gotRequest = request
		return response(request, http.StatusOK, `{"company_id":"00000000-0000-4000-8000-000000000001","user_id":"00000000-0000-4000-8000-000000000002","role":"финансовый директор"}`, nil), nil
	})
	got, err := client.ChatAccess(context.Background(), "original.jwt.token", "scoped-bi-chat-access-test-key", "00000000-0000-4000-8000-000000000001", "request-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.CompanyID != "00000000-0000-4000-8000-000000000001" || got.UserID != "00000000-0000-4000-8000-000000000002" || got.Role != "финансовый директор" {
		t.Fatalf("unexpected chat-access identity: %+v", got)
	}
	if gotRequest.Method != http.MethodGet || gotRequest.URL.EscapedPath() != "/internal/v1/companies/00000000-0000-4000-8000-000000000001/chat-access" || gotRequest.URL.RawQuery != "" || gotRequest.Body != nil {
		t.Fatalf("unexpected chat-access target: %s %s", gotRequest.Method, gotRequest.URL)
	}
	if gotRequest.Header.Get("Authorization") != "Bearer original.jwt.token" || gotRequest.Header.Get("X-Service-Key") != "scoped-bi-chat-access-test-key" || gotRequest.Header.Get("Accept") != "application/json" || gotRequest.Header.Get("X-Request-ID") != "request-1" {
		t.Fatalf("chat-access request is missing required headers: %#v", gotRequest.Header)
	}
	for _, forbidden := range []string{"X-User-Role", "X-Role", "Cookie"} {
		if gotRequest.Header.Get(forbidden) != "" {
			t.Fatalf("unexpected forwarded header %q", forbidden)
		}
	}
}

func TestChatAccessRejectsRedirectDuplicateFieldsAndOversizedResponse(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		maxSize int64
		kind    ErrorKind
	}{
		{name: "redirect", status: http.StatusTemporaryRedirect, kind: ErrorRedirect},
		{name: "duplicate field", status: http.StatusOK, body: `{"company_id":"a","company_id":"b"}`, kind: ErrorInvalidJSON},
		{name: "oversized", status: http.StatusOK, body: `{"payload":"too-large"}`, maxSize: 8, kind: ErrorTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if tc.status == http.StatusTemporaryRedirect {
				body = ""
			}
			maxSize := tc.maxSize
			if maxSize < 1 {
				maxSize = 1024
			}
			client := testClient(t, maxSize, func(request *http.Request) (*http.Response, error) {
				return response(request, tc.status, body, http.Header{"Location": []string{"http://elsewhere.local/redirect"}}), nil
			})
			_, err := client.ChatAccess(context.Background(), "token", "scoped-bi-chat-access-test-key", "00000000-0000-4000-8000-000000000001", "request-1")
			var upstreamErr *UpstreamError
			if !errors.As(err, &upstreamErr) || upstreamErr.Kind != tc.kind {
				t.Fatalf("ChatAccess() error = %#v, want kind %q", err, tc.kind)
			}
		})
	}
}

func TestClientRejectsOversizedJSON(t *testing.T) {
	client := testClient(t, 8, func(request *http.Request) (*http.Response, error) {
		return response(request, http.StatusOK, `{"payload":"too-large"}`, nil), nil
	})
	_, err := client.Feed(context.Background(), "token", FeedParams{CompanyID: "id"}, "request")
	var upstreamErr *UpstreamError
	if !errors.As(err, &upstreamErr) || upstreamErr.Kind != ErrorTooLarge {
		t.Fatalf("Feed() error = %#v, want bounded response error", err)
	}
}

func TestClientDoesNotFollowRedirects(t *testing.T) {
	var calls int
	client := testClient(t, 1024, func(request *http.Request) (*http.Response, error) {
		calls++
		return response(request, http.StatusFound, "", http.Header{"Location": []string{"http://other.local/destination"}}), nil
	})
	_, err := client.Card(context.Background(), "token", "card-1", nil, "request")
	var upstreamErr *UpstreamError
	if !errors.As(err, &upstreamErr) || upstreamErr.Kind != ErrorRedirect {
		t.Fatalf("Card() error = %#v, want redirect rejection", err)
	}
	if calls != 1 {
		t.Fatalf("redirect caused %d upstream requests", calls)
	}
}

func TestClientPreservesUpstream4xxStatusWithoutRetainingBody(t *testing.T) {
	client := testClient(t, 1024, func(request *http.Request) (*http.Response, error) {
		return response(request, http.StatusForbidden, `{"detail":"private upstream payload"}`, nil), nil
	})
	_, err := client.Card(context.Background(), "token", "card-1", nil, "request")
	var upstreamErr *UpstreamError
	if !errors.As(err, &upstreamErr) || upstreamErr.StatusCode != http.StatusForbidden || upstreamErr.Kind != ErrorHTTP {
		t.Fatalf("Card() error = %#v, want safe 403 metadata", err)
	}
	if strings.Contains(err.Error(), "private upstream payload") {
		t.Fatalf("upstream body was retained in error: %v", err)
	}
}

func TestCardUsesOpaqueSinglePathSegmentAndRevision(t *testing.T) {
	var gotPath string
	client := testClient(t, 1024, func(request *http.Request) (*http.Response, error) {
		gotPath = request.URL.EscapedPath() + "?" + request.URL.RawQuery
		return response(request, http.StatusOK, `{"card_id":"card:with space"}`, nil), nil
	})
	revision := int64(3)
	got, err := client.Card(context.Background(), "token", "card:with space", &revision, "request")
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/cards/card:with%20space?revision=3" {
		t.Fatalf("upstream path = %q", gotPath)
	}
	if got.Data.CardID != "card:with space" || string(got.Raw) != `{"card_id":"card:with space"}` {
		t.Fatalf("typed card result lost its ID or raw JSON: %#v", got)
	}
}

func TestRefreshPresentationUsesBIRequestContract(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"no content", http.StatusNoContent},
		{"redirect", http.StatusTemporaryRedirect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			client := testClient(t, 1024, func(request *http.Request) (*http.Response, error) {
				calls++
				if request.Method != http.MethodPost || request.URL.EscapedPath() != "/bi/v1/companies/company%2Fid/presentation/refresh" || request.Body != nil {
					t.Fatalf("unexpected refresh request: %s %s", request.Method, request.URL)
				}
				if request.Header.Get("Authorization") != "Bearer token" || request.Header.Get("Accept") != "application/json" || request.Header.Get("X-Request-ID") != "request-1" {
					t.Fatal("refresh request is missing BI headers")
				}
				return response(request, tc.status, "", http.Header{"Location": []string{"http://other.local/destination"}}), nil
			})
			client.baseURL.Path = "/bi"
			err := client.RefreshPresentation(context.Background(), "token", "company/id", "request-1")
			if tc.status == http.StatusNoContent && err != nil {
				t.Fatalf("RefreshPresentation() error: %v", err)
			}
			if tc.status == http.StatusTemporaryRedirect {
				var upstreamErr *UpstreamError
				if !errors.As(err, &upstreamErr) || upstreamErr.Kind != ErrorRedirect || upstreamErr.StatusCode != tc.status {
					t.Fatalf("RefreshPresentation() error = %#v, want redirect rejection", err)
				}
			}
			if calls != 1 {
				t.Fatalf("refresh caused %d upstream requests", calls)
			}
		})
	}
}
