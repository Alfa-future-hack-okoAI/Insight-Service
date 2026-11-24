package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/bi"
	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/ml"
)

func TestChatUsesRealBIAndMLHTTPContractsWithOverrideVersion(t *testing.T) {
	var biRequests, mlRequests int
	const eventID = "ac537e45-a883-4508-bd27-4983bd7bdf81"
	biServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		biRequests++
		if r.Header.Get("Authorization") != "Bearer "+requestToken() || r.Header.Get("Accept") != "application/json" || r.Header.Get("X-Request-ID") == "" {
			t.Errorf("BI request headers are incomplete: %v", r.Header)
		}
		if r.Header.Get("X-User-Role") != "" || r.Header.Get("X-Service-Key") != "" {
			t.Errorf("spoofable identity reached BI: %v", r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/feed":
			if r.URL.Query().Get("company_id") != chatCompanyID || r.URL.Query().Get("page_size") != "1" || len(r.URL.Query()) != 2 {
				t.Errorf("BI authorization probe was not minimal: %s", r.URL.String())
			}
			_, _ = fmt.Fprintf(w, `{"company_id":%q,"role":"финансовый директор","analysis":{"context_version":%q},"company":{"id":%q,"external_id":"U_100"}}`, chatCompanyID, chatContext, chatCompanyID)
		case "/v1/cards/" + chatCardID:
			if r.URL.Query().Get("revision") != "1" || len(r.URL.Query()) != 1 {
				t.Errorf("BI card revision was not explicit: %s", r.URL.String())
			}
			_, _ = fmt.Fprintf(w, `{"card_id":%q,"revision":1,"company_id":%q,"company_external_id":"U_100","context_version":%q,"ml_card":{"card_id":%q,"company_id":%q,"version":4,"context_version":%q,"event_id":%q}}`, chatCardID, chatCompanyID, chatContext, chatCardID, chatCompanyID, chatContext+"|u4", eventID)
		case "/v1/companies/" + chatCompanyID + "/contexts/" + chatContext:
			if r.URL.RawQuery != "" {
				t.Errorf("unexpected BI snapshot query: %s", r.URL.RawQuery)
			}
			_, _ = fmt.Fprintf(w, `{"company":{"id":%q,"external_id":"U_100"}}`, chatCompanyID)
		default:
			http.NotFound(w, r)
		}
	}))
	defer biServer.Close()

	mlServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mlRequests++
		if r.Header.Get("Authorization") != "" || r.Header.Get("Idempotency-Key") != "" || r.Header.Get("X-Request-ID") == "" {
			t.Errorf("unsupported identity or missing request ID reached ML: %v", r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/companies/" + chatCompanyID + "/context":
			_, _ = fmt.Fprintf(w, `{"origin":"account","context_version":%q,"raw":{"external_id":"U_100"},"overrides":[{"version":4,"fixture":"synthetic"}]}`, chatContext)
		case "/v1/cards/" + chatCardID:
			_, _ = fmt.Fprintf(w, `{"card_id":%q,"company_id":%q,"version":4,"context_version":%q,"event_id":%q}`, chatCardID, chatCompanyID, chatContext+"|u4", eventID)
		case "/v1/chat":
			var body map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("invalid ML chat body: %v", err)
			}
			for _, key := range []string{"companyId", "userId", "role", "message", "contextCardId", "contextFeedItemId", "history"} {
				if _, ok := body[key]; !ok {
					t.Errorf("ML chat body missing %s: %s", key, body)
				}
			}
			if string(body["contextFeedItemId"]) != fmt.Sprintf("%q", eventID) ||
				string(body["history"]) != `[{"role":"user","content":"first"},{"role":"assistant","content":"second"}]` {
				t.Errorf("ML chat lost the event or changed history order: %s", body)
			}
			if _, ok := body["profileId"]; ok {
				t.Errorf("unsupported profile identity reached ML: %s", body)
			}
			_, _ = fmt.Fprintf(w, `{"replyId":"reply-1","createdAt":"2026-10-25T00:00:00Z","content":"ready","citations":[],"trace":{"status":"completed"},"changes":{"rebuilt":true,"from_version":4,"to_version":5}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mlServer.Close()

	biURL, err := url.Parse(biServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	mlURL, err := url.Parse(mlServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	handler := NewWithStore(bi.NewClient(biURL, time.Second, 1<<20), ml.NewClient(mlURL, time.Second, 1<<20), newHandlerStore(), 1<<20, defaultMaxHistoryBytes, defaultStoreTimeout, 3*time.Minute)
	body := `{"company_id":"` + chatCompanyID + `","message":"question","card_id":"` + chatCardID + `","revision":1,"context_version":"` + chatContext + `","context_feed_item_id":"` + eventID + `","history":[{"role":"user","content":"first"},{"role":"assistant","content":"second"}]}`
	response := post(t, handler, "/v1/chat", body, chatKey)
	if response.Code != http.StatusOK {
		t.Fatalf("real HTTP integration failed: status=%d body=%s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"changes":{"rebuilt":true,"from_version":4,"to_version":5}`) {
		t.Fatalf("chat lost ML card changes: %s", response.Body.String())
	}
	if biRequests != 3 || mlRequests != 3 {
		t.Fatalf("unexpected real upstream request counts: BI=%d ML=%d", biRequests, mlRequests)
	}
	if !strings.Contains(response.Body.String(), `"bi_context_version":"`+chatContext+`"`) || !strings.Contains(response.Body.String(), `"ml_context_version":"`+chatContext+`|u4"`) {
		t.Fatalf("provenance omitted BI base or effective ML context: %s", response.Body.String())
	}
}
