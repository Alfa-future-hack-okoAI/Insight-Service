package bi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/strictjson"
)

const readyPath = "/ready"

// FeedParams is the allowlisted subset of BI's feed query contract. User and
// role identity are deliberately omitted so BI derives them from the Bearer.
type FeedParams struct {
	CompanyID string
	Page      int
	PageSize  int
	Period    string
	Scope     string
	Status    string
	SortBy    string
}

// Reader is the current BI boundary. It has one operation per supported read
// route; callers cannot supply an arbitrary upstream path or headers.
type Reader interface {
	Feed(context.Context, string, FeedParams, string) (FeedResult, error)
	Card(context.Context, string, string, *int64, string) (CardResult, error)
	CompanyContext(context.Context, string, string, string, string) (json.RawMessage, error)
	Ready(context.Context, string) error
}

// ChatAccessReader performs the lightweight authorization check used by
// conversation metadata and history routes.
type ChatAccessReader interface {
	ChatAccess(context.Context, string, string, string, string) (ChatAccessResult, error)
}

// PresentationRefresher is the BI operation used after a confirmed ML mutation.
type PresentationRefresher interface {
	RefreshPresentation(context.Context, string, string, string) error
}

type Client struct {
	baseURL  *url.URL
	http     *http.Client
	maxBytes int64
	timeout  time.Duration
}

type ErrorKind string

const (
	ErrorHTTP        ErrorKind = "http"
	ErrorNetwork     ErrorKind = "network"
	ErrorInvalidJSON ErrorKind = "invalid_json"
	ErrorTooLarge    ErrorKind = "too_large"
	ErrorRedirect    ErrorKind = "redirect"
)

// UpstreamError carries only safe status metadata. It never retains the BI
// response body, which can contain arbitrary server data.
type UpstreamError struct {
	Kind       ErrorKind
	StatusCode int
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("business data upstream failure (%s)", e.Kind)
}

func NewClient(baseURL *url.URL, timeout time.Duration, maxBytes int64) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	return &Client{
		baseURL:  baseURL,
		http:     newHTTPClient(transport, timeout),
		maxBytes: maxBytes,
		timeout:  timeout,
	}
}

func newHTTPClient(transport http.RoundTripper, timeout time.Duration) *http.Client {
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (c *Client) Feed(ctx context.Context, token string, params FeedParams, requestID string) (FeedResult, error) {
	query := make(url.Values)
	query.Set("company_id", params.CompanyID)
	setIntOptional(query, "page", params.Page)
	setIntOptional(query, "page_size", params.PageSize)
	setOptional(query, "period", params.Period)
	setOptional(query, "scope", params.Scope)
	setOptional(query, "status", params.Status)
	setOptional(query, "sort_by", params.SortBy)
	raw, err := c.getJSON(ctx, token, []string{"v1", "feed"}, query, requestID)
	if err != nil {
		return FeedResult{}, err
	}
	var view FeedView
	if err := json.Unmarshal(raw, &view); err != nil {
		return FeedResult{}, &UpstreamError{Kind: ErrorInvalidJSON}
	}
	return FeedResult{Data: view, Raw: raw}, nil
}

// ChatAccess asks BI to validate the Account JWT and membership with the
// separately scoped internal key, returning only the owner tuple required by
// conversation storage.
func (c *Client) ChatAccess(ctx context.Context, token, serviceKey, companyID, requestID string) (ChatAccessResult, error) {
	request, err := c.newRequest(ctx, http.MethodGet, token, []string{"internal", "v1", "companies", companyID, "chat-access"}, nil, requestID)
	if err != nil {
		return ChatAccessResult{}, err
	}
	request.Header.Set("X-Service-Key", serviceKey)
	raw, err := c.doJSON(request)
	if err != nil {
		return ChatAccessResult{}, err
	}
	if _, err := strictjson.Object(raw); err != nil {
		return ChatAccessResult{}, &UpstreamError{Kind: ErrorInvalidJSON}
	}
	var result ChatAccessResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return ChatAccessResult{}, &UpstreamError{Kind: ErrorInvalidJSON}
	}
	return result, nil
}

func (c *Client) Card(ctx context.Context, token, cardID string, revision *int64, requestID string) (CardResult, error) {
	query := make(url.Values)
	if revision != nil {
		query.Set("revision", strconv.FormatInt(*revision, 10))
	}
	raw, err := c.getJSON(ctx, token, []string{"v1", "cards", cardID}, query, requestID)
	if err != nil {
		return CardResult{}, err
	}
	var card ImpactCard
	if err := json.Unmarshal(raw, &card); err != nil {
		return CardResult{}, &UpstreamError{Kind: ErrorInvalidJSON}
	}
	return CardResult{Data: card, Raw: raw}, nil
}

func (c *Client) CompanyContext(ctx context.Context, token, companyID, contextVersion, requestID string) (json.RawMessage, error) {
	return c.getJSON(ctx, token, []string{"v1", "companies", companyID, "contexts", contextVersion}, nil, requestID)
}

func (c *Client) RefreshPresentation(ctx context.Context, token, companyID, requestID string) error {
	request, err := c.newRequest(ctx, http.MethodPost, token, []string{"v1", "companies", companyID, "presentation", "refresh"}, nil, requestID)
	if err != nil {
		return err
	}
	response, err := c.http.Do(request)
	if err != nil {
		return &UpstreamError{Kind: ErrorNetwork}
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	if response.StatusCode != http.StatusNoContent {
		return errorForStatus(response.StatusCode)
	}
	return nil
}

func (c *Client) Ready(ctx context.Context, requestID string) error {
	probeCtx, cancel := context.WithTimeout(ctx, min(c.timeout, time.Second))
	defer cancel()

	request, err := http.NewRequestWithContext(probeCtx, http.MethodGet, c.baseURL.String()+readyPath, nil)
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

func (c *Client) newRequest(ctx context.Context, method, token string, pathSegments []string, query url.Values, requestID string) (*http.Request, error) {
	u := *c.baseURL
	escapedPath := strings.TrimRight(u.EscapedPath(), "/")
	for _, segment := range pathSegments {
		escapedPath += "/" + url.PathEscape(segment)
	}
	decodedPath, err := url.PathUnescape(escapedPath)
	if err != nil {
		return nil, &UpstreamError{Kind: ErrorNetwork}
	}
	u.Path = decodedPath
	u.RawPath = escapedPath
	if query != nil {
		u.RawQuery = query.Encode()
	}

	request, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, &UpstreamError{Kind: ErrorNetwork}
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("X-Request-ID", requestID)
	return request, nil
}

func (c *Client) getJSON(ctx context.Context, token string, pathSegments []string, query url.Values, requestID string) (json.RawMessage, error) {
	request, err := c.newRequest(ctx, http.MethodGet, token, pathSegments, query, requestID)
	if err != nil {
		return nil, err
	}
	return c.doJSON(request)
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

func setOptional(query url.Values, key, value string) {
	if value != "" {
		query.Set(key, value)
	}
}

func setIntOptional(query url.Values, key string, value int) {
	if value > 0 {
		query.Set(key, strconv.Itoa(value))
	}
}

func UpstreamFailure(err error) (status int, code, message string) {
	var upstreamErr *UpstreamError
	if !errors.As(err, &upstreamErr) {
		return http.StatusBadGateway, "upstream_failure", "The business data service is unavailable."
	}
	if upstreamErr.Kind == ErrorHTTP && upstreamErr.StatusCode >= 400 && upstreamErr.StatusCode <= 499 {
		switch upstreamErr.StatusCode {
		case http.StatusUnauthorized:
			return http.StatusUnauthorized, "unauthorized", "The business data service rejected the credentials."
		case http.StatusForbidden:
			return http.StatusForbidden, "forbidden", "The business data service denied access."
		case http.StatusNotFound:
			return http.StatusNotFound, "not_found", "The requested business data was not found."
		case http.StatusUnprocessableEntity:
			return http.StatusUnprocessableEntity, "invalid_request", "The business data service rejected the request."
		default:
			return upstreamErr.StatusCode, "upstream_rejected", "The business data service rejected the request."
		}
	}
	if upstreamErr.Kind == ErrorTooLarge {
		return http.StatusBadGateway, "upstream_response_too_large", "The business data response exceeded the configured limit."
	}
	if upstreamErr.Kind == ErrorInvalidJSON {
		return http.StatusBadGateway, "invalid_upstream_response", "The business data service returned an invalid response."
	}
	if upstreamErr.Kind == ErrorRedirect {
		return http.StatusBadGateway, "upstream_redirect_rejected", "The business data service returned an unexpected redirect."
	}
	return http.StatusBadGateway, "upstream_failure", "The business data service is unavailable."
}

// ParseRevision validates the optional BI-owned revision query value.
func ParseRevision(value string) (int64, error) {
	if value == "" {
		return 0, nil
	}
	revision, err := strconv.ParseInt(value, 10, 64)
	if err != nil || revision < 1 {
		return 0, fmt.Errorf("revision must be a positive integer")
	}
	return revision, nil
}
