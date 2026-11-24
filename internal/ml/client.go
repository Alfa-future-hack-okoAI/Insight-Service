package ml

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const healthPath = "/health"

// Reader is the small, explicit ML boundary used by current chat and rebuild
// use cases. It deliberately has no arbitrary-path or retry operation.
type Reader interface {
	CompanyContext(context.Context, string, string) (json.RawMessage, error)
	Card(context.Context, string, string) (json.RawMessage, error)
	Chat(context.Context, ChatRequest, string) (json.RawMessage, error)
	Rebuild(context.Context, string, *string, string) (json.RawMessage, error)
	Ready(context.Context, string) error
}

type ChatTurn struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type ChatRequest struct {
	CompanyID         string      `json:"companyId"`
	UserID            string      `json:"userId"`
	ProfileID         string      `json:"profileId,omitempty"`
	Role              string      `json:"role"`
	Message           string      `json:"message"`
	ContextCardID     *string     `json:"contextCardId,omitempty"`
	ContextFeedItemID *string     `json:"contextFeedItemId,omitempty"`
	History           *[]ChatTurn `json:"history,omitempty"`
}

type Client struct {
	baseURL  *url.URL
	http     *http.Client
	maxBytes int64
}

type ErrorKind string

const (
	ErrorHTTP        ErrorKind = "http"
	ErrorNetwork     ErrorKind = "network"
	ErrorInvalidJSON ErrorKind = "invalid_json"
	ErrorTooLarge    ErrorKind = "too_large"
	ErrorRedirect    ErrorKind = "redirect"
)

// UpstreamError carries status metadata only; arbitrary ML response bodies are
// never retained in errors or returned to callers.
type UpstreamError struct {
	Kind       ErrorKind
	StatusCode int
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("ML upstream failure (%s)", e.Kind)
}

func NewClient(baseURL *url.URL, timeout time.Duration, maxBytes int64) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	return newClient(baseURL, timeout, maxBytes, transport)
}

func newClient(baseURL *url.URL, timeout time.Duration, maxBytes int64, transport http.RoundTripper) *Client {
	return &Client{
		baseURL:  baseURL,
		http:     &http.Client{Transport: transport, Timeout: timeout, CheckRedirect: refuseRedirects},
		maxBytes: maxBytes,
	}
}

func refuseRedirects(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }

func (c *Client) CompanyContext(ctx context.Context, companyID, requestID string) (json.RawMessage, error) {
	return c.getJSON(ctx, []string{"v1", "companies", companyID, "context"}, requestID)
}

func (c *Client) Card(ctx context.Context, cardID, requestID string) (json.RawMessage, error) {
	return c.getJSON(ctx, []string{"v1", "cards", cardID}, requestID)
}

func (c *Client) Chat(ctx context.Context, input ChatRequest, requestID string) (json.RawMessage, error) {
	body, err := json.Marshal(input)
	if err != nil {
		return nil, &UpstreamError{Kind: ErrorInvalidJSON}
	}
	return c.postJSON(ctx, []string{"v1", "chat"}, body, requestID)
}

func (c *Client) Rebuild(ctx context.Context, cardID string, instruction *string, requestID string) (json.RawMessage, error) {
	body := []byte(`{}`)
	if instruction == nil {
		return c.postJSON(ctx, []string{"v1", "cards", cardID, "rebuild"}, body, requestID)
	}
	body, err := json.Marshal(struct {
		Instruction *string `json:"instruction"`
	}{Instruction: instruction})
	if err != nil {
		return nil, &UpstreamError{Kind: ErrorInvalidJSON}
	}
	return c.postJSON(ctx, []string{"v1", "cards", cardID, "rebuild"}, body, requestID)
}

func (c *Client) Ready(ctx context.Context, requestID string) error {
	probeCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(probeCtx, http.MethodGet, c.baseURL.String()+healthPath, nil)
	if err != nil {
		return &UpstreamError{Kind: ErrorNetwork}
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("X-Request-ID", requestID)
	response, err := c.http.Do(request)
	if err != nil {
		return &UpstreamError{Kind: ErrorNetwork}
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	if response.StatusCode != http.StatusOK {
		return errorForStatus(response.StatusCode)
	}
	return nil
}

func (c *Client) getJSON(ctx context.Context, segments []string, requestID string) (json.RawMessage, error) {
	request, err := c.newRequest(ctx, http.MethodGet, segments, nil, requestID)
	if err != nil {
		return nil, &UpstreamError{Kind: ErrorNetwork}
	}
	return c.doJSON(request)
}

func (c *Client) postJSON(ctx context.Context, segments []string, body []byte, requestID string) (json.RawMessage, error) {
	request, err := c.newRequest(ctx, http.MethodPost, segments, body, requestID)
	if err != nil {
		return nil, &UpstreamError{Kind: ErrorNetwork}
	}
	// Do not enable GetBody: a POST body must never be replayed automatically.
	request.GetBody = nil
	return c.doJSON(request)
}

func (c *Client) newRequest(ctx context.Context, method string, segments []string, body []byte, requestID string) (*http.Request, error) {
	u := *c.baseURL
	path := strings.TrimRight(u.EscapedPath(), "/")
	for _, segment := range segments {
		path += "/" + url.PathEscape(segment)
	}
	decodedPath, err := url.PathUnescape(path)
	if err != nil {
		return nil, err
	}
	u.Path, u.RawPath = decodedPath, path

	var reader io.Reader
	if body != nil {
		// Wrapping the byte slice keeps net/http from installing GetBody.
		reader = io.NopCloser(bytes.NewReader(body))
	}
	request, err := http.NewRequestWithContext(ctx, method, u.String(), reader)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("X-Request-ID", requestID)
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
	}
	return request, nil
}

func (c *Client) doJSON(request *http.Request) (json.RawMessage, error) {
	response, err := c.http.Do(request)
	if err != nil {
		return nil, &UpstreamError{Kind: ErrorNetwork}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		return nil, errorForStatus(response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, c.maxBytes+1))
	if err != nil {
		return nil, &UpstreamError{Kind: ErrorNetwork}
	}
	if int64(len(body)) > c.maxBytes {
		return nil, &UpstreamError{Kind: ErrorTooLarge}
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, &UpstreamError{Kind: ErrorInvalidJSON}
	}
	return json.RawMessage(body), nil
}

func errorForStatus(status int) *UpstreamError {
	if status >= 300 && status < 400 {
		return &UpstreamError{Kind: ErrorRedirect, StatusCode: status}
	}
	return &UpstreamError{Kind: ErrorHTTP, StatusCode: status}
}

func IsOutcomeUnknown(err error) bool {
	var upstreamErr *UpstreamError
	if !errors.As(err, &upstreamErr) {
		return true
	}
	if upstreamErr.Kind != ErrorHTTP {
		return true
	}
	return upstreamErr.StatusCode >= 500 || upstreamErr.StatusCode >= 300 && upstreamErr.StatusCode < 400
}
