package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/app"
	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/bi"
	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/conversation"
	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/ml"
	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/strictjson"
)

const (
	defaultMaxRequestJSONBytes = int64(8 << 20)
	defaultMaxHistoryBytes     = int64(24 << 20)
	defaultStoreTimeout        = 3 * time.Second
	defaultOperationWait       = 3 * time.Second
)

type Handler struct {
	bi                 bi.Reader
	ml                 ml.Reader
	application        *app.Service
	store              conversation.ConversationStore
	maxJSONBytes       int64
	maxHistoryBytes    int64
	dbTimeout          time.Duration
	operationDeadline  time.Duration
	operationWait      time.Duration
	digestServiceToken string
	mux                *http.ServeMux
}

type requestIDKey struct{}

type errorResponse struct {
	Error apiError `json:"error"`
}

type apiError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
}

func NewWithStore(reader bi.Reader, model ml.Reader, persistence conversation.ConversationStore, maxJSONBytes, maxHistoryBytes int64, dbTimeout, operationDeadline time.Duration) *Handler {
	return NewWithStoreAndDigestToken(reader, model, persistence, maxJSONBytes, maxHistoryBytes, dbTimeout, operationDeadline, "")
}

func NewWithStoreAndDigestToken(reader bi.Reader, model ml.Reader, persistence conversation.ConversationStore, maxJSONBytes, maxHistoryBytes int64, dbTimeout, operationDeadline time.Duration, digestServiceToken string) *Handler {
	return NewWithStoreAndTokens(reader, model, persistence, maxJSONBytes, maxHistoryBytes, dbTimeout, operationDeadline, digestServiceToken, "")
}

func NewWithStoreAndTokens(reader bi.Reader, model ml.Reader, persistence conversation.ConversationStore, maxJSONBytes, maxHistoryBytes int64, dbTimeout, operationDeadline time.Duration, digestServiceToken, chatAccessToken string) *Handler {
	if maxJSONBytes < 1 {
		maxJSONBytes = defaultMaxRequestJSONBytes
	}
	if maxHistoryBytes < maxJSONBytes+int64(8000+64<<10) || maxHistoryBytes > defaultMaxHistoryBytes {
		maxHistoryBytes = defaultMaxHistoryBytes
	}
	if dbTimeout <= 0 {
		dbTimeout = defaultStoreTimeout
	}
	if operationDeadline <= 0 {
		operationDeadline = 3 * time.Minute
	}
	h := &Handler{
		bi: reader, ml: model, application: app.NewWithChatAccess(reader, model, chatAccessToken), store: persistence,
		maxJSONBytes: maxJSONBytes, maxHistoryBytes: maxHistoryBytes, dbTimeout: dbTimeout,
		operationDeadline: operationDeadline, operationWait: defaultOperationWait, digestServiceToken: digestServiceToken,
		mux: http.NewServeMux(),
	}
	h.mux.HandleFunc("GET /healthz", h.health)
	h.mux.HandleFunc("GET /readyz", h.ready)
	h.mux.HandleFunc("GET /docs", h.docs)
	h.mux.HandleFunc("GET /openapi", h.openAPI)
	h.mux.HandleFunc("GET /openapi.json", h.openAPI)
	h.mux.Handle("GET /v1/feed", h.protected(http.HandlerFunc(h.feed)))
	h.mux.Handle("GET /v1/cards/{card_id}", h.protected(http.HandlerFunc(h.card)))
	h.mux.Handle("GET /v1/companies/{company_uuid}/contexts/{context_version}", h.protected(http.HandlerFunc(h.companyContext)))
	h.mux.Handle("POST /v1/conversations", h.protected(http.HandlerFunc(h.createConversation)))
	h.mux.Handle("PUT /v1/conversations/default", h.protected(http.HandlerFunc(h.defaultConversation)))
	h.mux.Handle("GET /v1/conversations", h.protected(http.HandlerFunc(h.listConversations)))
	h.mux.Handle("GET /v1/conversations/{conversation_id}", h.protected(http.HandlerFunc(h.getConversation)))
	h.mux.Handle("GET /v1/conversations/{conversation_id}/history", h.protected(http.HandlerFunc(h.conversationHistory)))
	h.mux.Handle("GET /v1/conversations/{conversation_id}/timeline", h.protected(http.HandlerFunc(h.conversationTimeline)))
	h.mux.HandleFunc("PUT /internal/v1/digest-releases/{message_id}", h.releaseDigest)
	if model != nil {
		h.mux.Handle("POST /v1/chat", h.protected(http.HandlerFunc(h.chat)))
		h.mux.Handle("POST /v1/cards/{card_id}/reanalyze", h.protected(http.HandlerFunc(h.reanalyze)))
	}
	return h
}

// New is a convenience constructor for read-only handler tests and embedders.
// The service executable uses NewWithStore with mandatory PostgreSQL storage.
func New(reader bi.Reader, models ...ml.Reader) *Handler {
	var model ml.Reader
	if len(models) > 0 {
		model = models[0]
	}
	return NewWithLimits(reader, model, defaultMaxRequestJSONBytes)
}

// NewWithLimits leaves persistence unset for focused upstream/validation tests.
// Production always wires a required durable store through NewWithStore.
func NewWithLimits(reader bi.Reader, model ml.Reader, maxJSONBytes int64) *Handler {
	return NewWithStore(reader, model, nil, maxJSONBytes, defaultMaxHistoryBytes, defaultStoreTimeout, 3*time.Minute)
}

// WithRequestTimeout bounds the full request lifetime, including BI auth and
// all ML preflight calls. It relies on downstream context cancellation rather
// than emitting a second response from a timeout handler goroutine.
func WithRequestTimeout(timeout time.Duration, next http.Handler) http.Handler {
	if timeout <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	requestID, err := newRequestID()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "request_id_unavailable", "A request identifier could not be created.", "")
		return
	}
	w.Header().Set("X-Request-ID", requestID)
	r = r.WithContext(context.WithValue(r.Context(), requestIDKey{}, requestID))
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *Handler) ready(w http.ResponseWriter, r *http.Request) {
	requestID := requestIDFrom(r.Context())
	dbCtx, cancel := context.WithTimeout(r.Context(), h.dbTimeout)
	defer cancel()
	if h.store != nil && h.store.Ping(dbCtx) != nil {
		writeError(w, http.StatusServiceUnavailable, "database_unavailable", "Conversation storage is unavailable.", requestID)
		return
	}
	if err := h.bi.Ready(r.Context(), requestID); err != nil {
		writeError(w, http.StatusServiceUnavailable, "business_data_unavailable", "The business data service is not ready.", requestID)
		return
	}
	if h.ml != nil {
		if err := h.ml.Ready(r.Context(), requestID); err != nil {
			writeError(w, http.StatusServiceUnavailable, "ml_unavailable", "The ML service is not ready.", requestID)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (h *Handler) docs(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Insight-Service API</title><body><h1>Insight-Service API</h1>
<p>Internal API documentation: <a href="/openapi.json">OpenAPI document</a>.</p></body></html>`))
}

func (h *Handler) openAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(openAPIDocument))
}

func (h *Handler) protected(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(headerValues(r.Header, "Authorization"))
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer`)
			writeError(w, http.StatusUnauthorized, "unauthorized", "A single valid Bearer credential is required.", requestIDFrom(r.Context()))
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), accessTokenKey{}, token))
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) chat(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "Query parameters are not supported for chat requests.", requestIDFrom(r.Context()))
		return
	}
	var input app.ChatRequest
	body, ok := h.readJSONBody(w, r, []string{"company_id", "message", "card_id", "revision", "context_version", "conversation_id", "context_feed_item_id", "history"}, &input)
	if !ok {
		return
	}
	key, ok := idempotencyKey(r.Header)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_idempotency_key", "Exactly one UUID Idempotency-Key is required.", requestIDFrom(r.Context()))
		return
	}
	if fail := app.ValidateChatRequest(input); fail != nil {
		h.writeAppFailure(w, fail, requestIDFrom(r.Context()))
		return
	}
	auth, fail := h.application.Authorize(r.Context(), tokenFrom(r.Context()), input.CompanyID, requestIDFrom(r.Context()))
	if fail != nil {
		h.writeAppFailure(w, fail, requestIDFrom(r.Context()))
		return
	}
	owner := ownerFrom(auth)
	conversationID := ""
	if input.ConversationID != nil {
		conversationID, _ = parseUUID(*input.ConversationID)
		input.ConversationID = &conversationID
		if _, found, err := h.getStoredConversation(r.Context(), conversationID, owner); err != nil {
			h.writeStorageFailure(w, requestIDFrom(r.Context()))
			return
		} else if !found {
			writeError(w, http.StatusNotFound, "not_found", "The conversation was not found.", requestIDFrom(r.Context()))
			return
		}
	}
	if input.CardID != nil {
		if fail := h.application.AuthorizeCard(r.Context(), auth, *input.CardID, input.Revision, requestIDFrom(r.Context())); fail != nil {
			h.writeAppFailure(w, fail, requestIDFrom(r.Context()))
			return
		}
	}
	digest := requestDigest(r.Method, r.URL.EscapedPath(), body)
	newConversationID := ""
	if conversationID == "" {
		var err error
		newConversationID, err = newRequestID()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "request_id_unavailable", "A conversation identifier could not be created.", requestIDFrom(r.Context()))
			return
		}
	}
	turn := conversation.TurnInput{Message: input.Message, CardID: input.CardID, Revision: input.Revision, ContextVersion: input.ContextVersion}
	reserveRequest := conversation.OperationRequest{
		Key: key, Owner: owner, Digest: digest, Kind: conversation.KindChat,
		ConversationID: conversationID, NewConversationID: newConversationID, Turn: &turn,
		Deadline: h.operationDeadline, Wait: h.operationWait,
		PendingResponse: h.pendingResponse("outcome_unknown", "The ML request outcome is unknown; do not retry it automatically.", requestIDFrom(r.Context())),
	}
	reserved, err := h.reserve(r.Context(), reserveRequest)
	if err != nil {
		h.writeStorageFailure(w, requestIDFrom(r.Context()))
		return
	}
	if reserved.ConversationID != "" {
		w.Header().Set("X-Conversation-ID", reserved.ConversationID)
	}
	if h.writeOperationDisposition(w, reserved, requestIDFrom(r.Context())) {
		return
	}
	if input.History == nil {
		ctx, cancel := h.storeContext(r.Context())
		pairs, historyErr := h.store.PriorChatHistory(ctx, reserved.ConversationID, owner, key, conversation.MaxChatHistoryPairs)
		cancel()
		if historyErr != nil {
			h.abortAndWrite(w, key, reserved, owner, digest, conversation.KindChat, h.storageFailureResponse(requestIDFrom(r.Context())), requestIDFrom(r.Context()))
			return
		}
		input.History = mlHistoryFromPairs(pairs)
	}
	result := h.application.Chat(r.Context(), auth, input, requestIDFrom(r.Context()))
	response, cache := h.encodeAppResult(result, requestIDFrom(r.Context()))
	if result.Failure == nil {
		response.Body, err = addConversationID(response.Body, reserved.ConversationID)
		if err != nil {
			response = h.pendingResponse("outcome_unknown", "The ML request outcome is unknown; do not retry it automatically.", requestIDFrom(r.Context()))
			cache = true
			result.Failure = &app.Failure{Status: http.StatusGatewayTimeout, Code: "outcome_unknown", Message: "The ML request outcome is unknown; do not retry it automatically."}
		}
	}
	if !cache {
		h.abortAndWrite(w, key, reserved, owner, digest, conversation.KindChat, response, requestIDFrom(r.Context()))
		return
	}
	state := conversation.StateSucceeded
	if result.Failure != nil && result.Failure.Code == "outcome_unknown" {
		state = conversation.StateOutcomeUnknown
	}
	h.finalizeAndWrite(w, key, reserved, owner, digest, conversation.KindChat, response, state, requestIDFrom(r.Context()))
}

func (h *Handler) reanalyze(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "Query parameters are not supported for reanalyze requests.", requestIDFrom(r.Context()))
		return
	}
	var input app.ReanalyzeRequest
	body, ok := h.readJSONBody(w, r, []string{"company_id", "revision", "context_version", "instruction"}, &input)
	if !ok {
		return
	}
	key, ok := idempotencyKey(r.Header)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_idempotency_key", "Exactly one UUID Idempotency-Key is required.", requestIDFrom(r.Context()))
		return
	}
	cardID := r.PathValue("card_id")
	if !validCardID(cardID) {
		writeError(w, http.StatusBadRequest, "invalid_card_id", "card_id must be a safe opaque path segment of at most 250 characters.", requestIDFrom(r.Context()))
		return
	}
	if fail := app.ValidateReanalyzeRequest(cardID, input); fail != nil {
		h.writeAppFailure(w, fail, requestIDFrom(r.Context()))
		return
	}
	auth, fail := h.application.Authorize(r.Context(), tokenFrom(r.Context()), input.CompanyID, requestIDFrom(r.Context()))
	if fail != nil {
		h.writeAppFailure(w, fail, requestIDFrom(r.Context()))
		return
	}
	revision := input.Revision
	if fail := h.application.AuthorizeCard(r.Context(), auth, cardID, &revision, requestIDFrom(r.Context())); fail != nil {
		h.writeAppFailure(w, fail, requestIDFrom(r.Context()))
		return
	}
	digest := requestDigest(r.Method, r.URL.EscapedPath(), body)
	owner := ownerFrom(auth)
	reserveRequest := conversation.OperationRequest{
		Key: key, Owner: owner, Digest: digest, Kind: conversation.KindReanalyze,
		Deadline: h.operationDeadline, Wait: h.operationWait,
		PendingResponse: h.pendingResponse("outcome_unknown", "The ML request outcome is unknown; do not retry this mutation automatically.", requestIDFrom(r.Context())),
	}
	reserved, err := h.reserve(r.Context(), reserveRequest)
	if err != nil {
		h.writeStorageFailure(w, requestIDFrom(r.Context()))
		return
	}
	if h.writeOperationDisposition(w, reserved, requestIDFrom(r.Context())) {
		return
	}
	result := h.application.Reanalyze(r.Context(), auth, cardID, input, requestIDFrom(r.Context()))
	response, cache := h.encodeAppResult(result, requestIDFrom(r.Context()))
	if !cache {
		h.abortAndWrite(w, key, reserved, owner, digest, conversation.KindReanalyze, response, requestIDFrom(r.Context()))
		return
	}
	state := conversation.StateSucceeded
	if result.Failure != nil && result.Failure.Code == "outcome_unknown" {
		state = conversation.StateOutcomeUnknown
	}
	h.finalizeAndWrite(w, key, reserved, owner, digest, conversation.KindReanalyze, response, state, requestIDFrom(r.Context()))
}

func (h *Handler) createConversation(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "Query parameters are not supported when creating a conversation.", requestIDFrom(r.Context()))
		return
	}
	var input struct {
		CompanyID string `json:"company_id"`
	}
	body, ok := h.readJSONBody(w, r, []string{"company_id"}, &input)
	if !ok {
		return
	}
	key, ok := idempotencyKey(r.Header)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_idempotency_key", "Exactly one UUID Idempotency-Key is required.", requestIDFrom(r.Context()))
		return
	}
	auth, fail := h.application.Authorize(r.Context(), tokenFrom(r.Context()), input.CompanyID, requestIDFrom(r.Context()))
	if fail != nil {
		h.writeAppFailure(w, fail, requestIDFrom(r.Context()))
		return
	}
	id, err := newRequestID()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "request_id_unavailable", "A conversation identifier could not be created.", requestIDFrom(r.Context()))
		return
	}
	digest := requestDigest(r.Method, r.URL.EscapedPath(), body)
	ctx, cancel := h.storeContext(r.Context())
	defer cancel()
	result, err := h.store.CreateConversation(ctx, conversation.CreateRequest{
		Key: key, Owner: ownerFrom(auth), Digest: digest, ConversationID: id, Wait: h.operationWait,
		PendingResponse: h.pendingResponse("outcome_unknown", "The conversation creation outcome is unknown; reuse the same key to check it.", requestIDFrom(r.Context())),
	})
	if err != nil {
		h.writeStorageFailure(w, requestIDFrom(r.Context()))
		return
	}
	if h.writeOperationDisposition(w, result, requestIDFrom(r.Context())) {
		return
	}
	h.writeEncodedResponse(w, result.Response, requestIDFrom(r.Context()))
}

func (h *Handler) listConversations(w http.ResponseWriter, r *http.Request) {
	query, companyID, err := parseCompanyQuery(r.URL.RawQuery, "limit", "cursor")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), requestIDFrom(r.Context()))
		return
	}
	limit := 50
	if raw := query.Get("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 100 {
			writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be between 1 and 100.", requestIDFrom(r.Context()))
			return
		}
	}
	cursor := conversation.Cursor{}
	if raw := query.Get("cursor"); raw != "" {
		cursor, err = parseConversationCursor(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_cursor", "cursor is invalid.", requestIDFrom(r.Context()))
			return
		}
	}
	auth, fail := h.application.Authorize(r.Context(), tokenFrom(r.Context()), companyID, requestIDFrom(r.Context()))
	if fail != nil {
		h.writeAppFailure(w, fail, requestIDFrom(r.Context()))
		return
	}
	ctx, cancel := h.storeContext(r.Context())
	defer cancel()
	items, more, err := h.store.List(ctx, ownerFrom(auth), cursor, limit)
	if err != nil {
		h.writeStorageFailure(w, requestIDFrom(r.Context()))
		return
	}
	page := conversation.Page{Items: items}
	if more && len(items) > 0 {
		page.NextCursor = encodeConversationCursor(conversation.Cursor{CreatedAt: items[len(items)-1].CreatedAt, ID: items[len(items)-1].ID})
	}
	writeJSON(w, http.StatusOK, page)
}

func (h *Handler) getConversation(w http.ResponseWriter, r *http.Request) {
	if !validUUIDPath(r.PathValue("conversation_id")) {
		writeError(w, http.StatusBadRequest, "invalid_conversation_id", "conversation_id must be a UUID.", requestIDFrom(r.Context()))
		return
	}
	_, companyID, err := parseCompanyQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), requestIDFrom(r.Context()))
		return
	}
	auth, fail := h.application.Authorize(r.Context(), tokenFrom(r.Context()), companyID, requestIDFrom(r.Context()))
	if fail != nil {
		h.writeAppFailure(w, fail, requestIDFrom(r.Context()))
		return
	}
	item, found, err := h.getStoredConversation(r.Context(), r.PathValue("conversation_id"), ownerFrom(auth))
	if err != nil {
		h.writeStorageFailure(w, requestIDFrom(r.Context()))
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "not_found", "The conversation was not found.", requestIDFrom(r.Context()))
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (h *Handler) conversationHistory(w http.ResponseWriter, r *http.Request) {
	if !validUUIDPath(r.PathValue("conversation_id")) {
		writeError(w, http.StatusBadRequest, "invalid_conversation_id", "conversation_id must be a UUID.", requestIDFrom(r.Context()))
		return
	}
	query, companyID, err := parseCompanyQuery(r.URL.RawQuery, "after_sequence", "limit")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), requestIDFrom(r.Context()))
		return
	}
	after := int64(0)
	if raw := query.Get("after_sequence"); raw != "" {
		after, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || after < 0 {
			writeError(w, http.StatusBadRequest, "invalid_after_sequence", "after_sequence must be a non-negative integer.", requestIDFrom(r.Context()))
			return
		}
	}
	limit := 50
	if raw := query.Get("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 100 {
			writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be between 1 and 100.", requestIDFrom(r.Context()))
			return
		}
	}
	auth, fail := h.application.AuthorizeConversation(r.Context(), tokenFrom(r.Context()), companyID, requestIDFrom(r.Context()))
	if fail != nil {
		h.writeAppFailure(w, fail, requestIDFrom(r.Context()))
		return
	}
	ctx, cancel := h.storeContext(r.Context())
	defer cancel()
	page, err := h.store.History(ctx, r.PathValue("conversation_id"), ownerFrom(auth), after, limit, h.maxHistoryBytes)
	if errors.Is(err, conversation.ErrHistoryItemTooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "history_item_too_large", "A stored conversation turn exceeds the configured page limit.", requestIDFrom(r.Context()))
		return
	}
	if err != nil {
		h.writeStorageFailure(w, requestIDFrom(r.Context()))
		return
	}
	if page.Conversation.ID == "" {
		writeError(w, http.StatusNotFound, "not_found", "The conversation was not found.", requestIDFrom(r.Context()))
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (h *Handler) reserve(ctx context.Context, request conversation.OperationRequest) (conversation.OperationResult, error) {
	storeCtx, cancel := context.WithTimeout(ctx, h.operationWait+h.dbTimeout)
	defer cancel()
	return h.store.Reserve(storeCtx, request)
}

func (h *Handler) storeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, h.dbTimeout)
}

func (h *Handler) getStoredConversation(ctx context.Context, id string, owner conversation.Owner) (conversation.Metadata, bool, error) {
	storeCtx, cancel := h.storeContext(ctx)
	defer cancel()
	return h.store.Get(storeCtx, id, owner)
}

func ownerFrom(auth *app.Authorization) conversation.Owner {
	return conversation.Owner{UserID: auth.UserID, CompanyID: auth.CompanyID, Role: auth.Role}
}

func (h *Handler) writeOperationDisposition(w http.ResponseWriter, result conversation.OperationResult, requestID string) bool {
	if result.ConversationID != "" {
		w.Header().Set("X-Conversation-ID", result.ConversationID)
	}
	switch result.Disposition {
	case conversation.Reserved:
		return false
	case conversation.Replayed:
		h.writeEncodedResponse(w, result.Response, requestID)
	case conversation.Conflict:
		writeError(w, http.StatusConflict, "idempotency_key_reused", "This Idempotency-Key is already bound to a different owner or request body.", requestID)
	case conversation.NotFound:
		writeError(w, http.StatusNotFound, "not_found", "The conversation was not found.", requestID)
	case conversation.WaitTimeout:
		writeError(w, http.StatusGatewayTimeout, "idempotency_wait_timeout", "The matching request is still in progress.", requestID)
	default:
		writeError(w, http.StatusServiceUnavailable, "operation_unavailable", "The operation could not be completed.", requestID)
	}
	return true
}

func (h *Handler) finalizeAndWrite(w http.ResponseWriter, key string, reserved conversation.OperationResult, owner conversation.Owner, digest string, kind conversation.Kind, response conversation.Response, state conversation.State, requestID string) {
	ctx, cancel := context.WithTimeout(context.Background(), h.dbTimeout)
	defer cancel()
	changed, err := h.store.Finalize(ctx, key, reserved.ExecutionToken, response, state)
	if err == nil && changed {
		h.writeEncodedResponse(w, response, requestID)
		return
	}

	stored, lookupErr := h.store.Lookup(ctx, key, owner, digest, kind)
	if lookupErr == nil && stored.Disposition == conversation.Replayed {
		h.writeEncodedResponse(w, stored.Response, requestID)
		return
	}
	if lookupErr == nil && stored.Disposition == conversation.WaitTimeout && stored.ExecutionToken == reserved.ExecutionToken {
		unknown := stored.Response
		changed, unknownErr := h.store.Finalize(ctx, key, reserved.ExecutionToken, unknown, conversation.StateOutcomeUnknown)
		if unknownErr == nil && changed {
			h.writeEncodedResponse(w, unknown, requestID)
			return
		}
		stored, lookupErr = h.store.Lookup(ctx, key, owner, digest, kind)
		if lookupErr == nil && stored.Disposition == conversation.Replayed {
			h.writeEncodedResponse(w, stored.Response, requestID)
			return
		}
	}
	if state == conversation.StateOutcomeUnknown {
		h.writeEncodedResponse(w, response, requestID)
		return
	}
	h.writeEncodedResponse(w, h.pendingResponse("outcome_unknown", "The ML request may have completed, but its result could not be stored. Reuse the same Idempotency-Key; the request will not be sent again.", requestID), requestID)
}

func (h *Handler) abortAndWrite(w http.ResponseWriter, key string, reserved conversation.OperationResult, owner conversation.Owner, digest string, kind conversation.Kind, response conversation.Response, requestID string) {
	ctx, cancel := context.WithTimeout(context.Background(), h.dbTimeout)
	defer cancel()
	removed, abortErr := h.store.Abort(ctx, key, reserved.ExecutionToken)
	if abortErr == nil && removed {
		h.writeEncodedResponse(w, response, requestID)
		return
	}
	stored, lookupErr := h.store.Lookup(ctx, key, owner, digest, kind)
	if lookupErr == nil && stored.Disposition == conversation.Replayed {
		h.writeEncodedResponse(w, stored.Response, requestID)
		return
	}
	h.writeStorageFailure(w, requestID)
}

func (h *Handler) writeStorageFailure(w http.ResponseWriter, requestID string) {
	h.writeEncodedResponse(w, h.storageFailureResponse(requestID), requestID)
}

func (h *Handler) storageFailureResponse(requestID string) conversation.Response {
	body, err := marshalJSONNoEscape(errorResponse{Error: apiError{Code: "storage_unavailable", Message: "Conversation storage is unavailable.", RequestID: requestID}})
	if err != nil {
		body = []byte(`{"error":{"code":"storage_unavailable","message":"Conversation storage is unavailable."}}`)
	}
	return conversation.Response{Status: http.StatusServiceUnavailable, Body: body}
}

func mlHistoryFromPairs(pairs []conversation.ChatHistoryPair) *[]ml.ChatTurn {
	if len(pairs) > conversation.MaxChatHistoryPairs {
		pairs = pairs[len(pairs)-conversation.MaxChatHistoryPairs:]
	}
	turns := make([]ml.ChatTurn, 0, len(pairs)*2)
	for _, pair := range pairs {
		turns = append(turns,
			ml.ChatTurn{Role: "user", Content: trimHistoryMessage(pair.UserMessage)},
			ml.ChatTurn{Role: "assistant", Content: trimHistoryMessage(pair.AssistantMessage)},
		)
	}
	return &turns
}

func trimHistoryMessage(message string) string {
	if utf8.RuneCountInString(message) <= 4000 {
		return message
	}
	return string([]rune(message)[:4000])
}

func (h *Handler) pendingResponse(code, message, requestID string) conversation.Response {
	body, err := marshalJSONNoEscape(errorResponse{Error: apiError{Code: code, Message: message, RequestID: requestID}})
	if err != nil {
		return conversation.Response{Status: http.StatusGatewayTimeout, Body: []byte(`{"error":{"code":"outcome_unknown","message":"The operation outcome is unknown."}}`)}
	}
	return conversation.Response{Status: http.StatusGatewayTimeout, Body: body}
}

func (h *Handler) writeEncodedResponse(w http.ResponseWriter, response conversation.Response, requestID string) {
	if response.Status < 100 || response.Status > 599 || len(response.Body) == 0 {
		writeError(w, http.StatusInternalServerError, "response_unavailable", "The saved response is unavailable.", requestID)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(response.Status)
	_, _ = w.Write(response.Body)
}

func addConversationID(body []byte, id string) ([]byte, error) {
	fields, err := strictjson.Object(json.RawMessage(body))
	if err != nil {
		return nil, err
	}
	encodedID, err := json.Marshal(id)
	if err != nil {
		return nil, err
	}
	fields["conversation_id"] = encodedID
	return marshalJSONNoEscape(fields)
}

type conversationCursorPayload struct {
	CreatedAt time.Time `json:"created_at"`
	ID        string    `json:"id"`
}

func encodeConversationCursor(cursor conversation.Cursor) string {
	body, _ := json.Marshal(conversationCursorPayload{CreatedAt: cursor.CreatedAt, ID: cursor.ID})
	return base64.RawURLEncoding.EncodeToString(body)
}

func parseConversationCursor(value string) (conversation.Cursor, error) {
	body, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(body) > 512 {
		return conversation.Cursor{}, errors.New("invalid cursor")
	}
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	var payload conversationCursorPayload
	if decoder.Decode(&payload) != nil || payload.CreatedAt.IsZero() || !validUUIDPath(payload.ID) {
		return conversation.Cursor{}, errors.New("invalid cursor")
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return conversation.Cursor{}, errors.New("invalid cursor")
	}
	return conversation.Cursor{CreatedAt: payload.CreatedAt, ID: strings.ToLower(payload.ID)}, nil
}

func parseCompanyQuery(raw string, extra ...string) (url.Values, string, error) {
	query, err := url.ParseQuery(raw)
	if err != nil || hasDuplicateValues(query) || !onlyKeys(query, append([]string{"company_id"}, extra...)...) {
		return nil, "", errors.New("query parameters are malformed or unsupported")
	}
	for _, values := range query {
		if len(values) != 1 || values[0] == "" {
			return nil, "", errors.New("query values must not be empty or repeated")
		}
	}
	companyID, ok := parseUUID(query.Get("company_id"))
	if !ok {
		return nil, "", errors.New("company_id must be a UUID")
	}
	return query, companyID, nil
}

func validUUIDPath(value string) bool {
	_, ok := parseUUID(value)
	return ok
}

func (h *Handler) readJSONBody(w http.ResponseWriter, r *http.Request, allowed []string, destination any) ([]byte, bool) {
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" || params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8") {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json.", requestIDFrom(r.Context()))
		return nil, false
	}
	if r.ContentLength > h.maxJSONBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "The JSON request body exceeds the configured limit.", requestIDFrom(r.Context()))
		return nil, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, h.maxJSONBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "The JSON request body exceeds the configured limit.", requestIDFrom(r.Context()))
			return nil, false
		}
		writeError(w, http.StatusBadRequest, "invalid_json", "The JSON request body could not be read.", requestIDFrom(r.Context()))
		return nil, false
	}
	if len(body) == 0 || !utf8.Valid(body) {
		writeError(w, http.StatusBadRequest, "invalid_json", "A valid JSON object is required.", requestIDFrom(r.Context()))
		return nil, false
	}
	if err := strictjson.DecodeObject(body, allowed, destination); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "The JSON object is malformed, duplicated, or contains unsupported fields.", requestIDFrom(r.Context()))
		return nil, false
	}
	return body, true
}

func (h *Handler) encodeAppResult(result app.Result, requestID string) (conversation.Response, bool) {
	if result.Failure != nil {
		body, err := marshalJSONNoEscape(errorResponse{Error: apiError{Code: result.Failure.Code, Message: result.Failure.Message, RequestID: requestID}})
		if err != nil {
			return conversation.Response{Status: http.StatusInternalServerError}, false
		}
		return conversation.Response{Status: result.Failure.Status, Body: body}, result.Cache
	}
	body, err := marshalJSONNoEscape(result.Value)
	if err != nil {
		body, _ = marshalJSONNoEscape(errorResponse{Error: apiError{Code: "response_encoding_failed", Message: "The response could not be encoded.", RequestID: requestID}})
		return conversation.Response{Status: http.StatusInternalServerError, Body: body}, result.Cache
	}
	return conversation.Response{Status: http.StatusOK, Body: body}, result.Cache
}

func (h *Handler) writeAppFailure(w http.ResponseWriter, fail *app.Failure, requestID string) {
	writeError(w, fail.Status, fail.Code, fail.Message, requestID)
}

func idempotencyKey(headers http.Header) (string, bool) {
	values := headerValues(headers, "Idempotency-Key")
	if len(values) != 1 {
		return "", false
	}
	value, ok := parseUUID(values[0])
	return value, ok
}

func requestDigest(method, path string, body []byte) string {
	hash := sha256.New()
	_, _ = io.WriteString(hash, method+"\n"+path+"\n")
	_, _ = hash.Write(body)
	return hex.EncodeToString(hash.Sum(nil))
}

func headerValues(headers http.Header, key string) []string {
	var values []string
	for name, entries := range headers {
		if strings.EqualFold(name, key) {
			values = append(values, entries...)
		}
	}
	return values
}

type accessTokenKey struct{}

func bearerToken(values []string) (string, bool) {
	if len(values) != 1 {
		return "", false
	}
	value := values[0]
	if value == "" || strings.TrimSpace(value) != value {
		return "", false
	}
	parts := strings.Split(value, " ")
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || parts[1] == "" {
		return "", false
	}
	paddingStarted := false
	for _, ch := range parts[1] {
		if ch == '=' {
			paddingStarted = true
			continue
		}
		if paddingStarted || !(ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || strings.ContainsRune("-._~/+", ch)) {
			return "", false
		}
	}
	return parts[1], true
}

func (h *Handler) feed(w http.ResponseWriter, r *http.Request) {
	params, err := parseFeedParams(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), requestIDFrom(r.Context()))
		return
	}
	result, err := h.bi.Feed(r.Context(), tokenFrom(r.Context()), params, requestIDFrom(r.Context()))
	h.writeBIResponse(w, result.Raw, err, requestIDFrom(r.Context()))
}

func (h *Handler) card(w http.ResponseWriter, r *http.Request) {
	cardID := r.PathValue("card_id")
	if !validCardID(cardID) {
		writeError(w, http.StatusBadRequest, "invalid_card_id", "card_id must be a safe, non-empty path segment of at most 250 characters.", requestIDFrom(r.Context()))
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || !onlyKeys(query, "revision") || hasDuplicateValues(query) {
		writeError(w, http.StatusBadRequest, "invalid_request", "Only one optional revision parameter is supported.", requestIDFrom(r.Context()))
		return
	}
	var revision *int64
	if values, exists := query["revision"]; exists {
		value := values[0]
		if value == "" {
			writeError(w, http.StatusBadRequest, "invalid_revision", "revision must be a positive integer.", requestIDFrom(r.Context()))
			return
		}
		parsed, err := bi.ParseRevision(value)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_revision", "revision must be a positive integer.", requestIDFrom(r.Context()))
			return
		}
		revision = &parsed
	}
	result, err := h.bi.Card(r.Context(), tokenFrom(r.Context()), cardID, revision, requestIDFrom(r.Context()))
	h.writeBIResponse(w, result.Raw, err, requestIDFrom(r.Context()))
}

func (h *Handler) companyContext(w http.ResponseWriter, r *http.Request) {
	companyID, ok := parseUUID(r.PathValue("company_uuid"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_company_id", "company_uuid must be a UUID.", requestIDFrom(r.Context()))
		return
	}
	contextVersion := r.PathValue("context_version")
	if !validContextVersion(contextVersion) {
		writeError(w, http.StatusBadRequest, "invalid_context_version", "context_version must use sha256 followed by 64 lowercase hexadecimal characters.", requestIDFrom(r.Context()))
		return
	}
	if r.URL.RawQuery != "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "Query parameters are not supported for company contexts.", requestIDFrom(r.Context()))
		return
	}
	body, err := h.bi.CompanyContext(r.Context(), tokenFrom(r.Context()), companyID, contextVersion, requestIDFrom(r.Context()))
	h.writeBIResponse(w, body, err, requestIDFrom(r.Context()))
}

func (h *Handler) writeBIResponse(w http.ResponseWriter, body json.RawMessage, err error, requestID string) {
	if err != nil {
		status, code, message := bi.UpstreamFailure(err)
		writeError(w, status, code, message, requestID)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func parseFeedParams(rawQuery string) (bi.FeedParams, error) {
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return bi.FeedParams{}, errors.New("query string is malformed")
	}
	if hasDuplicateValues(query) {
		return bi.FeedParams{}, errors.New("query parameters must not be repeated")
	}
	for _, values := range query {
		if values[0] == "" {
			return bi.FeedParams{}, errors.New("feed query values must not be empty")
		}
	}
	if !onlyKeys(query, "company_id", "page", "page_size", "period", "scope", "status", "sort_by") {
		return bi.FeedParams{}, errors.New("unsupported feed query parameter")
	}
	companyID, ok := parseUUID(query.Get("company_id"))
	if !ok {
		return bi.FeedParams{}, errors.New("company_id must be a UUID")
	}
	params := bi.FeedParams{CompanyID: companyID}
	if value := query.Get("page"); value != "" {
		page, err := strconv.Atoi(value)
		if err != nil || page < 1 || page > 1_000_000 {
			return bi.FeedParams{}, errors.New("page must be between 1 and 1000000")
		}
		params.Page = page
	}
	if value := query.Get("page_size"); value != "" {
		pageSize, err := strconv.Atoi(value)
		if err != nil || pageSize < 1 || pageSize > 100 {
			return bi.FeedParams{}, errors.New("page_size must be between 1 and 100")
		}
		params.PageSize = pageSize
	}
	if value := query.Get("period"); value != "" {
		if value != "24h" {
			if !strings.HasSuffix(value, "d") {
				return bi.FeedParams{}, errors.New("period must be 24h or 1d through 365d")
			}
			days, err := strconv.Atoi(strings.TrimSuffix(value, "d"))
			if err != nil || days < 1 || days > 365 || strconv.Itoa(days)+"d" != value {
				return bi.FeedParams{}, errors.New("period must be 24h or 1d through 365d")
			}
		}
		params.Period = value
	}
	if value := query.Get("scope"); value != "" {
		if value != "company" && value != "all" {
			return bi.FeedParams{}, errors.New("scope must be company or all")
		}
		params.Scope = value
	}
	if value := query.Get("status"); value != "" {
		switch value {
		case "all", "high_risk", "opportunity", "unaccounted", "not_analyzed":
			params.Status = value
		default:
			return bi.FeedParams{}, errors.New("status is not supported")
		}
	}
	if value := query.Get("sort_by"); value != "" {
		if value != "rank" && value != "published_at" {
			return bi.FeedParams{}, errors.New("sort_by must be rank or published_at")
		}
		params.SortBy = value
	}
	return params, nil
}

func onlyKeys(query url.Values, allowed ...string) bool {
	allowedKeys := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		allowedKeys[key] = struct{}{}
	}
	for key := range query {
		if _, ok := allowedKeys[key]; !ok {
			return false
		}
	}
	return true
}

func hasDuplicateValues(query url.Values) bool {
	for _, values := range query {
		if len(values) != 1 {
			return true
		}
	}
	return false
}

func validCardID(value string) bool {
	if value == "" || utf8.RuneCountInString(value) > 250 || value == "." || value == ".." || !utf8.ValidString(value) || strings.ContainsAny(value, "/\\") {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func parseUUID(value string) (string, bool) {
	if len(value) != 36 {
		return "", false
	}
	for index, ch := range value {
		switch index {
		case 8, 13, 18, 23:
			if ch != '-' {
				return "", false
			}
		default:
			if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f' || ch >= 'A' && ch <= 'F') {
				return "", false
			}
		}
	}
	return strings.ToLower(value), true
}

func validContextVersion(value string) bool {
	if len(value) != len("sha256:")+64 || !strings.HasPrefix(value, "sha256:") {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(value, "sha256:"))
	return err == nil && value == strings.ToLower(value)
}

func tokenFrom(ctx context.Context) string {
	token, _ := ctx.Value(accessTokenKey{}).(string)
	return token
}

func requestIDFrom(ctx context.Context) string {
	requestID, _ := ctx.Value(requestIDKey{}).(string)
	return requestID
}

func newRequestID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	value[6] = value[6]&0x0f | 0x40
	value[8] = value[8]&0x3f | 0x80
	encoded := hex.EncodeToString(value[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s", encoded[:8], encoded[8:12], encoded[12:16], encoded[16:20], encoded[20:]), nil
}

func writeError(w http.ResponseWriter, status int, code, message, requestID string) {
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	writeJSON(w, status, errorResponse{Error: apiError{Code: code, Message: message, RequestID: requestID}})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
}

func marshalJSONNoEscape(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

const openAPIDocument = `{
  "openapi": "3.0.3",
  "info": {"title": "Insight-Service", "version": "0.3.0", "description": "Authorized BI reads, durable conversation history, and stateless per-turn chat/reanalysis through the pinned ML API. Conversations are stored in Insight PostgreSQL. Chat forwards explicit client history as supplied; when history is omitted, Insight sends up to 10 completed user/assistant pairs from the same owned conversation before the current reserved turn."},
  "paths": {
    "/healthz": {"get": {"summary": "Liveness", "responses": {"200": {"description": "Service process is alive"}}}},
    "/readyz": {"get": {"summary": "Readiness", "responses": {"200": {"description": "Database ping and BI/ML metadata probes succeeded"}, "503": {"description": "Storage or an upstream is unavailable"}}}},
    "/v1/feed": {
      "get": {
        "summary": "Read a company's BI feed",
        "security": [{"BearerAuth": []}],
        "parameters": [
          {"name": "company_id", "in": "query", "required": true, "schema": {"type": "string", "format": "uuid"}},
          {"name": "page", "in": "query", "schema": {"type": "integer", "minimum": 1, "maximum": 1000000}},
          {"name": "page_size", "in": "query", "schema": {"type": "integer", "minimum": 1, "maximum": 100}},
          {"name": "period", "in": "query", "schema": {"type": "string", "pattern": "^(24h|([1-9][0-9]*d))$"}},
          {"name": "scope", "in": "query", "schema": {"type": "string", "enum": ["company", "all"]}},
          {"name": "status", "in": "query", "schema": {"type": "string", "enum": ["all", "high_risk", "opportunity", "unaccounted", "not_analyzed"]}},
          {"name": "sort_by", "in": "query", "schema": {"type": "string", "enum": ["rank", "published_at"]}}
        ],
        "responses": {"200": {"description": "BI CompanyView JSON, preserved without dropping card fields"}, "401": {"description": "Bearer required"}, "403": {"description": "BI denied access"}, "422": {"description": "BI rejected parameters"}, "502": {"description": "BI failure"}}
      }
    },
    "/v1/cards/{card_id}": {
      "get": {
        "summary": "Read a full BI card",
        "security": [{"BearerAuth": []}],
        "parameters": [
          {"name": "card_id", "in": "path", "required": true, "schema": {"type": "string", "minLength": 1, "maxLength": 250}},
          {"name": "revision", "in": "query", "schema": {"type": "integer", "minimum": 1}}
        ],
        "responses": {"200": {"description": "Full BI card JSON, including ml_card"}, "401": {"description": "Bearer required"}, "403": {"description": "BI denied access"}, "404": {"description": "Card not found"}, "502": {"description": "BI failure"}}
      }
    },
    "/v1/companies/{company_uuid}/contexts/{context_version}": {
      "get": {
        "summary": "Read the exact BI-stored company context snapshot",
        "security": [{"BearerAuth": []}],
        "parameters": [
          {"name": "company_uuid", "in": "path", "required": true, "schema": {"type": "string", "format": "uuid"}},
          {"name": "context_version", "in": "path", "required": true, "schema": {"type": "string", "pattern": "^sha256:[0-9a-f]{64}$"}}
        ],
        "responses": {"200": {"description": "Stored company context JSON"}, "401": {"description": "Bearer required"}, "403": {"description": "BI denied access"}, "404": {"description": "Context not found"}, "502": {"description": "BI failure"}}
      }
    },
    "/v1/conversations": {
      "post": {
        "summary": "Create an owned conversation",
        "description": "BI authorization is checked before storage. The Idempotency-Key is durable and global across create, chat, and reanalyze operations.",
        "security": [{"BearerAuth": []}],
        "parameters": [{"$ref": "#/components/parameters/IdempotencyKey"}],
        "requestBody": {"required": true, "content": {"application/json": {"schema": {"$ref": "#/components/schemas/CreateConversationRequest"}}}},
        "responses": {"201": {"description": "Conversation metadata created", "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Conversation"}}}}, "400": {"description": "Invalid request or key"}, "401": {"description": "Bearer required"}, "403": {"description": "BI denied current membership"}, "409": {"description": "Idempotency key reused for another operation"}, "503": {"description": "Conversation storage unavailable"}}
      },
      "get": {
        "summary": "List owned conversations",
        "description": "BI authorization is checked before reading storage. The stable cursor sorts by created_at and conversation_id.",
        "security": [{"BearerAuth": []}],
        "parameters": [{"name": "company_id", "in": "query", "required": true, "schema": {"type": "string", "format": "uuid"}}, {"name": "limit", "in": "query", "schema": {"type": "integer", "minimum": 1, "maximum": 100, "default": 50}}, {"name": "cursor", "in": "query", "schema": {"type": "string", "description": "Opaque stable continuation cursor"}}],
        "responses": {"200": {"description": "Conversation page", "content": {"application/json": {"schema": {"$ref": "#/components/schemas/ConversationPage"}}}}, "400": {"description": "Invalid query"}, "401": {"description": "Bearer required"}, "403": {"description": "BI denied current membership"}, "503": {"description": "Conversation storage unavailable"}}
      }
    },
    "/v1/conversations/default": {
      "put": {
        "summary": "Select the default owned conversation",
        "description": "Returns the existing default or creates one. On first selection, reuses the most recently updated conversation for the verified user/company/BI role when available.",
        "security": [{"BearerAuth": []}],
        "requestBody": {"required": true, "content": {"application/json": {"schema": {"$ref": "#/components/schemas/CreateConversationRequest"}}}},
        "responses": {"200": {"description": "Default conversation metadata", "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Conversation"}}}}, "400": {"description": "Invalid request"}, "401": {"description": "Bearer required"}, "403": {"description": "BI denied current membership"}, "503": {"description": "Conversation storage unavailable"}}
      }
    },
    "/v1/conversations/{conversation_id}": {
      "get": {
        "summary": "Read owned conversation metadata",
        "security": [{"BearerAuth": []}],
        "parameters": [{"name": "conversation_id", "in": "path", "required": true, "schema": {"type": "string", "format": "uuid"}}, {"name": "company_id", "in": "query", "required": true, "schema": {"type": "string", "format": "uuid"}}],
        "responses": {"200": {"description": "Conversation metadata", "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Conversation"}}}}, "401": {"description": "Bearer required"}, "403": {"description": "BI denied current membership"}, "404": {"description": "Conversation is missing or not owned by current BI identity/role"}, "503": {"description": "Conversation storage unavailable"}}
      }
    },
    "/v1/conversations/{conversation_id}/history": {
      "get": {
        "summary": "Read a bounded page of conversation turns",
        "description": "History is durable in Insight PostgreSQL and owner-scoped. When chat history is omitted, chat derives up to 10 completed user/assistant pairs from the same conversation before the reserved turn and sends them to ML; pending and unknown turns are excluded. Expired abandoned turns are lazily marked outcome_unknown without re-execution. A response stays within the configured byte bound; an oversized single turn returns 413.",
        "security": [{"BearerAuth": []}],
        "parameters": [{"name": "conversation_id", "in": "path", "required": true, "schema": {"type": "string", "format": "uuid"}}, {"name": "company_id", "in": "query", "required": true, "schema": {"type": "string", "format": "uuid"}}, {"name": "after_sequence", "in": "query", "schema": {"type": "integer", "minimum": 0}}, {"name": "limit", "in": "query", "schema": {"type": "integer", "minimum": 1, "maximum": 100, "default": 50}}],
        "responses": {"200": {"description": "Ordered turn page", "content": {"application/json": {"schema": {"$ref": "#/components/schemas/HistoryPage"}}}}, "401": {"description": "Bearer required"}, "403": {"description": "BI denied current membership"}, "404": {"description": "Conversation is missing or not owned by current BI identity/role"}, "413": {"description": "One stored turn exceeds the configured page byte limit"}, "503": {"description": "Conversation storage unavailable"}}
      }
    },
    "/v1/conversations/{conversation_id}/timeline": {
      "get": {
        "summary": "Read the shared conversation and digest timeline",
        "description": "Returns ascending sequence items. Cursors are opaque and scoped to the authorized owner and conversation. A before request preserves the next cursor and hasMoreNewer state.",
        "security": [{"BearerAuth": []}],
        "parameters": [{"name": "conversation_id", "in": "path", "required": true, "schema": {"type": "string", "format": "uuid"}}, {"name": "company_id", "in": "query", "required": true, "schema": {"type": "string", "format": "uuid"}}, {"name": "limit", "in": "query", "schema": {"type": "integer", "minimum": 1, "maximum": 100, "default": 20}}, {"name": "after", "in": "query", "schema": {"type": "string", "description": "Opaque cursor for newer events"}}, {"name": "before", "in": "query", "schema": {"type": "string", "description": "Opaque cursor for older events"}}],
        "responses": {"200": {"description": "Mixed turn and digest timeline page", "content": {"application/json": {"schema": {"$ref": "#/components/schemas/TimelinePage"}}}}, "400": {"description": "Invalid query or cursor"}, "401": {"description": "Bearer required"}, "403": {"description": "BI denied current membership"}, "404": {"description": "Conversation is missing or not owned by current BI identity/role"}, "413": {"description": "One stored timeline item exceeds the configured page byte limit"}, "503": {"description": "Conversation storage unavailable"}}
      }
    },
    "/internal/v1/digest-releases/{message_id}": {
      "put": {
        "summary": "Persist an immutable BI digest release",
        "description": "Private service-network route. Identical replay returns its prior sequence; changed payload or owner conflicts. Public API-Gateway strips X-Service-Key.",
        "security": [{"DigestServiceKey": []}],
        "parameters": [{"name": "message_id", "in": "path", "required": true, "schema": {"type": "string", "format": "uuid"}}],
        "requestBody": {"required": true, "content": {"application/json": {"schema": {"$ref": "#/components/schemas/DigestReleaseRequest"}}}},
        "responses": {"200": {"description": "Stored release identity and shared sequence", "content": {"application/json": {"schema": {"$ref": "#/components/schemas/DigestReleaseResult"}}}}, "400": {"description": "Invalid request or digest snapshot"}, "401": {"description": "Missing, invalid, or unconfigured service key"}, "409": {"description": "Digest message ID was replayed with a different payload or owner"}, "503": {"description": "Conversation storage unavailable"}}
      }
    },
    "/v1/chat": {
      "post": {
        "summary": "Answer a question using the current authorized company context and optional card",
        "description": "BI revalidates membership and any selected conversation/card before the durable idempotency lookup. Explicit client history, including an empty array, is preserved. When history is omitted, Insight sends up to 10 completed user/assistant pairs from this owned conversation before the newly reserved turn; a new or empty conversation sends an explicit empty array. Pending, unknown, digest, and later turns are excluded, and each stored message is limited to 4000 Unicode characters. The conversation ID stays in Insight. Storage does not make ML execution distributed exactly-once.",
        "security": [{"BearerAuth": []}],
        "parameters": [{"$ref": "#/components/parameters/IdempotencyKey"}],
        "requestBody": {"required": true, "content": {"application/json": {"schema": {"$ref": "#/components/schemas/ChatRequest"}}}},
        "responses": {
          "200": {"description": "Existing ML chat fields with provenance and conversation_id", "headers": {"X-Conversation-ID": {"schema": {"type": "string", "format": "uuid"}}}, "content": {"application/json": {"schema": {"$ref": "#/components/schemas/ChatResponse"}}}},
          "400": {"description": "Invalid or ambiguous request"}, "401": {"description": "Missing or invalid Bearer subject"}, "403": {"description": "BI denied current company membership"}, "409": {"description": "BI/ML context conflict or idempotency key reuse"}, "413": {"description": "Request body too large"}, "415": {"description": "Content-Type must be application/json"}, "502": {"description": "BI/ML contract or upstream failure"}, "504": {"description": "ML outcome unknown; same key/body replays this result without retry"}
        }
      }
    },
    "/v1/cards/{card_id}/reanalyze": {
      "post": {
        "summary": "Rebuild the currently authorized ML card through its existing rebuild endpoint",
        "description": "BI card revision is checked and never changed by Insight. ML rebuild is not synchronized back into BI; later reads can see the previous BI version and return 409. Timeout or inconsistent mutation response is outcome_unknown and is not retried automatically.",
        "security": [{"BearerAuth": []}],
        "parameters": [{"name": "card_id", "in": "path", "required": true, "schema": {"type": "string", "minLength": 1, "maxLength": 250}}, {"$ref": "#/components/parameters/IdempotencyKey"}],
        "requestBody": {"required": true, "content": {"application/json": {"schema": {"$ref": "#/components/schemas/ReanalyzeRequest"}}}},
        "responses": {
          "200": {"description": "Native ML card, rebuild changes when available, and version provenance", "content": {"application/json": {"schema": {"$ref": "#/components/schemas/ReanalyzeResponse"}}}},
          "400": {"description": "Invalid or ambiguous request"}, "401": {"description": "Missing or invalid Bearer subject"}, "403": {"description": "BI denied current company membership"}, "404": {"description": "BI card not found"}, "409": {"description": "BI/ML context conflict or idempotency key reuse"}, "413": {"description": "Request body too large"}, "415": {"description": "Content-Type must be application/json"}, "502": {"description": "BI/ML contract or upstream failure"}, "504": {"description": "Mutation outcome unknown; same key/body replays this result without retry"}
        }
      }
    }
  },
  "components": {
    "securitySchemes": {"BearerAuth": {"type": "http", "scheme": "bearer", "bearerFormat": "JWT"}, "DigestServiceKey": {"type": "apiKey", "in": "header", "name": "X-Service-Key"}},
    "parameters": {"IdempotencyKey": {"name": "Idempotency-Key", "in": "header", "required": true, "schema": {"type": "string", "format": "uuid"}}},
    "schemas": {
      "CreateConversationRequest": {"type": "object", "additionalProperties": false, "required": ["company_id"], "properties": {"company_id": {"type": "string", "format": "uuid"}}},
      "Conversation": {"type": "object", "required": ["conversation_id", "company_id", "created_at", "updated_at"], "properties": {"conversation_id": {"type": "string", "format": "uuid"}, "company_id": {"type": "string", "format": "uuid"}, "created_at": {"type": "string", "format": "date-time"}, "updated_at": {"type": "string", "format": "date-time"}}},
      "ConversationPage": {"type": "object", "required": ["items"], "properties": {"items": {"type": "array", "items": {"$ref": "#/components/schemas/Conversation"}}, "next_cursor": {"type": "string"}}},
      "HistoryTurn": {"type": "object", "required": ["sequence", "message", "status", "created_at"], "properties": {"sequence": {"type": "integer", "minimum": 1}, "message": {"type": "string"}, "card_id": {"type": "string"}, "revision": {"type": "integer"}, "context_version": {"type": "string"}, "status": {"type": "string", "enum": ["pending", "completed", "outcome_unknown"]}, "created_at": {"type": "string", "format": "date-time"}, "response": {"type": "object", "additionalProperties": true}}},
      "HistoryPage": {"type": "object", "required": ["conversation", "turns"], "properties": {"conversation": {"$ref": "#/components/schemas/Conversation"}, "turns": {"type": "array", "items": {"$ref": "#/components/schemas/HistoryTurn"}}, "next_after_sequence": {"type": "integer", "minimum": 1}}},
      "TimelineTurn": {"type": "object", "required": ["idempotency_key", "message", "created_at", "status"], "properties": {"idempotency_key": {"type": "string", "format": "uuid"}, "message": {"type": "string"}, "created_at": {"type": "string", "format": "date-time"}, "status": {"type": "string", "enum": ["pending", "completed", "outcome_unknown"]}, "response": {"type": "object", "additionalProperties": true}}},
      "TimelineItem": {"type": "object", "required": ["kind", "sequence"], "properties": {"kind": {"type": "string", "enum": ["turn", "digest"]}, "sequence": {"type": "integer", "minimum": 1}, "turn": {"$ref": "#/components/schemas/TimelineTurn"}, "digest": {"type": "object", "additionalProperties": true}}},
      "TimelinePage": {"type": "object", "required": ["items", "nextCursor", "previousCursor", "hasMoreNewer"], "properties": {"items": {"type": "array", "items": {"$ref": "#/components/schemas/TimelineItem"}}, "nextCursor": {"type": "string"}, "previousCursor": {"type": "string", "nullable": true}, "hasMoreNewer": {"type": "boolean"}}},
      "DigestReleaseRequest": {"type": "object", "additionalProperties": false, "required": ["company_id", "user_id", "role", "digest"], "properties": {"company_id": {"type": "string", "format": "uuid"}, "user_id": {"type": "string", "format": "uuid"}, "role": {"type": "string"}, "digest": {"type": "object", "additionalProperties": true}}},
      "DigestReleaseResult": {"type": "object", "required": ["conversation_id", "sequence", "messageId"], "properties": {"conversation_id": {"type": "string", "format": "uuid"}, "sequence": {"type": "integer", "minimum": 1}, "messageId": {"type": "string", "format": "uuid"}}},
      "ChatRequest": {"type": "object", "additionalProperties": false, "required": ["company_id", "message"], "properties": {"company_id": {"type": "string", "format": "uuid"}, "message": {"type": "string", "minLength": 1, "maxLength": 8000}, "card_id": {"type": "string", "minLength": 1, "maxLength": 250}, "revision": {"type": "integer", "minimum": 1, "description": "Allowed only when card_id is provided."}, "context_version": {"type": "string", "pattern": "^sha256:[0-9a-f]{64}$"}, "conversation_id": {"type": "string", "format": "uuid", "description": "Optional owned conversation to append to. Omit to create a new conversation for this turn."}, "context_feed_item_id": {"type": "string", "description": "News item UUID (with or without hyphens). Must match the event of any selected card."}, "history": {"type": "array", "maxItems": 20, "description": "Optional ML history in chronological order. If omitted, Insight derives up to 20 messages from the same owned conversation. An explicit empty array means no prior context. Each message has at most 4000 Unicode characters.", "items": {"$ref": "#/components/schemas/ChatTurn"}}}},
      "ChatTurn": {"type": "object", "additionalProperties": false, "required": ["role", "content"], "properties": {"role": {"type": "string", "enum": ["user", "assistant"]}, "content": {"type": "string", "maxLength": 4000}}},
      "ReanalyzeRequest": {"type": "object", "additionalProperties": false, "required": ["company_id", "revision"], "properties": {"company_id": {"type": "string", "format": "uuid"}, "revision": {"type": "integer", "minimum": 1}, "context_version": {"type": "string", "pattern": "^sha256:[0-9a-f]{64}$"}, "instruction": {"type": "string", "minLength": 1, "maxLength": 4000}}},
      "Provenance": {"type": "object", "required": ["company_id", "company_external_id", "bi_context_version", "ml_context_version", "checked_at", "exact_snapshot_guaranteed", "bi_sync_status"], "properties": {"company_id": {"type": "string", "format": "uuid"}, "company_external_id": {"type": "string"}, "bi_context_version": {"type": "string"}, "bi_revision": {"type": "integer"}, "bi_card_id": {"type": "string"}, "ml_context_version": {"type": "string"}, "ml_card_version": {"type": "integer"}, "ml_card_version_before": {"type": "integer"}, "ml_card_version_after": {"type": "integer"}, "card_version_advanced": {"type": "boolean", "description": "True when chat advanced the ML card version while keeping the same event."}, "checked_at": {"type": "string", "format": "date-time"}, "exact_snapshot_guaranteed": {"type": "boolean", "enum": [false]}, "bi_sync_status": {"type": "string", "enum": ["not_requested", "pending", "synced"]}, "bi_revision_unchanged": {"type": "boolean"}}},
      "ChatResponse": {"type": "object", "required": ["replyId", "createdAt", "content", "citations", "trace", "provenance", "conversation_id"], "properties": {"replyId": {"type": "string"}, "createdAt": {"type": "string", "format": "date-time"}, "content": {"type": "string"}, "citations": {"type": "array", "items": {"type": "object", "additionalProperties": true}}, "trace": {"type": "object", "additionalProperties": true}, "changes": {"type": "object", "additionalProperties": true, "description": "Changes to the card when the chat attempts a rebuild."}, "provenance": {"$ref": "#/components/schemas/Provenance"}, "presentation_sync": {"type": "string", "enum": ["not_requested", "pending", "synced"]}, "conversation_id": {"type": "string", "format": "uuid"}}, "additionalProperties": true},
      "ReanalyzeResponse": {"type": "object", "required": ["card", "provenance"], "properties": {"card": {"type": "object", "additionalProperties": true}, "changes": {"type": "object", "additionalProperties": true}, "provenance": {"$ref": "#/components/schemas/Provenance"}, "presentation_sync": {"type": "string", "enum": ["not_requested", "pending", "synced"]}}, "additionalProperties": false}
    }
  }
}`
