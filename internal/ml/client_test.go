package ml

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func TestChatUsesOnlySupportedFieldsAndNeverConfiguresBodyReplay(t *testing.T) {
	var calls int
	client := testClient(t, 1024, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		calls++
		if request.Method != http.MethodPost || request.URL.Path != "/base/v1/chat" {
			t.Fatalf("unexpected request target %s %s", request.Method, request.URL)
		}
		if request.Header.Get("Authorization") != "" || request.Header.Get("Idempotency-Key") != "" {
			t.Fatalf("unsupported credential/idempotency header sent to ML: %v", request.Header)
		}
		if request.Header.Get("Content-Type") != "application/json" || request.Header.Get("X-Request-ID") != "request-id" || request.GetBody != nil {
			t.Fatalf("unexpected POST headers or replay config: headers=%v hasGetBody=%t", request.Header, request.GetBody != nil)
		}
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Fatal(err)
		}
		want := `{"companyId":"company-uuid","userId":"user-uuid","role":"генеральный директор","message":"question","contextCardId":"card:1"}`
		if string(body) != want {
			t.Fatalf("ML ChatIn body = %s, want %s", body, want)
		}
		return response(http.StatusOK, `{"replyId":"reply"}`), nil
	}))
	cardID := "card:1"
	result, err := client.Chat(context.Background(), ChatRequest{CompanyID: "company-uuid", UserID: "user-uuid", Role: "генеральный директор", Message: "question", ContextCardID: &cardID}, "request-id")
	if err != nil || string(result) != `{"replyId":"reply"}` || calls != 1 {
		t.Fatalf("Chat result=%s error=%v calls=%d", result, err, calls)
	}
}

func TestPOSTRedirectIsNotFollowedOrReplayed(t *testing.T) {
	var calls int
	client := testClient(t, 1024, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusTemporaryRedirect, Header: http.Header{"Location": []string{"http://elsewhere/v1/chat"}}, Body: io.NopCloser(strings.NewReader("private body")), Request: request}, nil
	}))
	_, err := client.Chat(context.Background(), ChatRequest{CompanyID: "c", UserID: "u", Role: "role", Message: "m"}, "request-id")
	var upstream *UpstreamError
	if !errorsAs(err, &upstream) || upstream.Kind != ErrorRedirect || !IsOutcomeUnknown(err) || calls != 1 {
		t.Fatalf("redirect handling: error=%v calls=%d", err, calls)
	}
	if strings.Contains(err.Error(), "private body") {
		t.Fatal("ML response body leaked through error")
	}
}

func TestMLResponseIsBoundedAndErrorsDropArbitraryBody(t *testing.T) {
	client := testClient(t, 4, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		return response(http.StatusOK, `{"large":"body"}`), nil
	}))
	if _, err := client.CompanyContext(context.Background(), "company", "request-id"); err == nil {
		t.Fatal("oversize ML response was accepted")
	} else if !strings.Contains(err.Error(), "too_large") || strings.Contains(err.Error(), `"large"`) {
		t.Fatalf("unexpected oversize error: %v", err)
	}
	client = testClient(t, 1024, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		return response(http.StatusInternalServerError, `{"secret":"do-not-return"}`), nil
	}))
	if _, err := client.CompanyContext(context.Background(), "company", "request-id"); err == nil || strings.Contains(err.Error(), "do-not-return") {
		t.Fatalf("upstream failure body leaked: %v", err)
	}
}

func TestRebuildUsesExistingEndpointAndInstructionBody(t *testing.T) {
	client := testClient(t, 1024, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path != "/base/v1/cards/opaque:1/rebuild" || request.Method != http.MethodPost {
			t.Fatalf("wrong existing rebuild endpoint: %s %s", request.Method, request.URL.Path)
		}
		body, _ := io.ReadAll(request.Body)
		if string(body) != `{"instruction":"short request"}` {
			t.Fatalf("wrong Rebuild body %s", body)
		}
		return response(http.StatusOK, `{"card_id":"opaque:1"}`), nil
	}))
	instruction := "short request"
	if _, err := client.Rebuild(context.Background(), "opaque:1", &instruction, "request-id"); err != nil {
		t.Fatal(err)
	}
	client = testClient(t, 1024, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(request.Body)
		if string(body) != `{}` {
			t.Fatalf("optional instruction should be omitted: %s", body)
		}
		return response(http.StatusOK, `{"card_id":"opaque:1"}`), nil
	}))
	if _, err := client.Rebuild(context.Background(), "opaque:1", nil, "request-id"); err != nil {
		t.Fatal(err)
	}
}

func testClient(t *testing.T, maxBytes int64, transport http.RoundTripper) *Client {
	t.Helper()
	baseURL, err := url.Parse("http://ml.local/base/")
	if err != nil {
		t.Fatal(err)
	}
	return newClient(baseURL, time.Second, maxBytes, transport)
}

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func errorsAs(err error, target any) bool {
	return errors.As(err, target)
}
