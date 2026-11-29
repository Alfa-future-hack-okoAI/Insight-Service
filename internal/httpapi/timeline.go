package httpapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/conversation"
	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/strictjson"
)

type timelineCursorPayload struct {
	Version        int    `json:"v"`
	ConversationID string `json:"conversation_id"`
	Scope          string `json:"scope"`
	Direction      string `json:"direction"`
	Sequence       int64  `json:"sequence"`
	NextSequence   int64  `json:"next_sequence,omitempty"`
	HasMoreNewer   bool   `json:"has_more_newer,omitempty"`
}

type timelineResponse struct {
	Items          []conversation.TimelineItem `json:"items"`
	NextCursor     string                      `json:"nextCursor"`
	PreviousCursor *string                     `json:"previousCursor"`
	HasMoreNewer   bool                        `json:"hasMoreNewer"`
}

func (h *Handler) defaultConversation(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "Query parameters are not supported when selecting the default conversation.", requestIDFrom(r.Context()))
		return
	}
	var input struct {
		CompanyID string `json:"company_id"`
	}
	if _, ok := h.readJSONBody(w, r, []string{"company_id"}, &input); !ok {
		return
	}
	auth, fail := h.application.AuthorizeConversation(r.Context(), tokenFrom(r.Context()), input.CompanyID, requestIDFrom(r.Context()))
	if fail != nil {
		h.writeAppFailure(w, fail, requestIDFrom(r.Context()))
		return
	}
	if h.store == nil {
		h.writeStorageFailure(w, requestIDFrom(r.Context()))
		return
	}
	ctx, cancel := h.storeContext(r.Context())
	defer cancel()
	item, err := h.store.GetOrCreateDefault(ctx, ownerFrom(auth))
	if err != nil {
		h.writeStorageFailure(w, requestIDFrom(r.Context()))
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (h *Handler) conversationTimeline(w http.ResponseWriter, r *http.Request) {
	conversationID, valid := parseUUID(r.PathValue("conversation_id"))
	if !valid {
		writeError(w, http.StatusBadRequest, "invalid_conversation_id", "conversation_id must be a UUID.", requestIDFrom(r.Context()))
		return
	}
	query, companyID, err := parseCompanyQuery(r.URL.RawQuery, "limit", "after", "before")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), requestIDFrom(r.Context()))
		return
	}
	if _, hasAfter := query["after"]; hasAfter {
		if _, hasBefore := query["before"]; hasBefore {
			writeError(w, http.StatusBadRequest, "invalid_cursor", "Use only one of after or before.", requestIDFrom(r.Context()))
			return
		}
	}
	limit := 20
	if raw := query.Get("limit"); raw != "" {
		limit, err = parseTimelineLimit(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be between 1 and 100.", requestIDFrom(r.Context()))
			return
		}
	}
	auth, fail := h.application.AuthorizeConversation(r.Context(), tokenFrom(r.Context()), companyID, requestIDFrom(r.Context()))
	if fail != nil {
		h.writeAppFailure(w, fail, requestIDFrom(r.Context()))
		return
	}
	owner := ownerFrom(auth)
	scope := timelineScope(conversationID, owner)
	requestCursor := ""
	direction := conversation.TimelineLatest
	sequence := int64(0)
	var beforePayload *timelineCursorPayload
	if raw := query.Get("after"); raw != "" {
		requestCursor = raw
		payload, err := parseTimelineCursor(raw)
		if err != nil || payload.ConversationID != conversationID || payload.Scope != scope || payload.Direction != "after" {
			writeError(w, http.StatusBadRequest, "invalid_cursor", "after cursor is invalid or belongs to a different conversation scope.", requestIDFrom(r.Context()))
			return
		}
		direction, sequence = conversation.TimelineAfter, payload.Sequence
	} else if raw := query.Get("before"); raw != "" {
		requestCursor = raw
		payload, err := parseTimelineCursor(raw)
		if err != nil || payload.ConversationID != conversationID || payload.Scope != scope || payload.Direction != "before" || payload.Sequence < 1 {
			writeError(w, http.StatusBadRequest, "invalid_cursor", "before cursor is invalid or belongs to a different conversation scope.", requestIDFrom(r.Context()))
			return
		}
		direction, sequence = conversation.TimelineBefore, payload.Sequence
		beforePayload = &payload
	}
	if h.store == nil {
		h.writeStorageFailure(w, requestIDFrom(r.Context()))
		return
	}
	ctx, cancel := h.storeContext(r.Context())
	defer cancel()
	page, err := h.store.Timeline(ctx, conversationID, owner, conversation.TimelineQuery{
		Direction: direction, Sequence: sequence, Limit: limit, MaxBytes: h.maxHistoryBytes,
	})
	if errors.Is(err, conversation.ErrTimelineItemTooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "timeline_item_too_large", "A stored timeline item exceeds the configured page limit.", requestIDFrom(r.Context()))
		return
	}
	if err != nil {
		h.writeStorageFailure(w, requestIDFrom(r.Context()))
		return
	}
	if len(page.Items) == 0 {
		metadata, found, getErr := h.getStoredConversation(r.Context(), conversationID, owner)
		if getErr != nil {
			h.writeStorageFailure(w, requestIDFrom(r.Context()))
			return
		}
		if !found || metadata.ID == "" {
			writeError(w, http.StatusNotFound, "not_found", "The conversation was not found.", requestIDFrom(r.Context()))
			return
		}
	}

	items := page.Items
	if items == nil {
		items = []conversation.TimelineItem{}
	}
	response := timelineResponse{Items: items}
	switch direction {
	case conversation.TimelineLatest:
		lastSequence := int64(0)
		if len(page.Items) > 0 {
			lastSequence = page.Items[len(page.Items)-1].Sequence
		}
		response.NextCursor = encodeTimelineCursor(timelineCursorPayload{
			Version: 1, ConversationID: conversationID, Scope: scope, Direction: "after", Sequence: lastSequence,
		})
		if page.HasOlder && len(page.Items) > 0 {
			cursor := encodeTimelineCursor(timelineCursorPayload{
				Version: 1, ConversationID: conversationID, Scope: scope, Direction: "before",
				Sequence: page.Items[0].Sequence, NextSequence: lastSequence,
			})
			response.PreviousCursor = &cursor
		}
	case conversation.TimelineAfter:
		if len(page.Items) == 0 {
			response.NextCursor = requestCursor
		} else {
			lastSequence := page.Items[len(page.Items)-1].Sequence
			response.NextCursor = encodeTimelineCursor(timelineCursorPayload{
				Version: 1, ConversationID: conversationID, Scope: scope, Direction: "after",
				Sequence: lastSequence, HasMoreNewer: page.HasMore,
			})
			if page.HasOlder {
				cursor := encodeTimelineCursor(timelineCursorPayload{
					Version: 1, ConversationID: conversationID, Scope: scope, Direction: "before",
					Sequence: page.Items[0].Sequence, NextSequence: lastSequence, HasMoreNewer: page.HasMore,
				})
				response.PreviousCursor = &cursor
			}
		}
		response.HasMoreNewer = page.HasMore
	case conversation.TimelineBefore:
		response.NextCursor = encodeTimelineCursor(timelineCursorPayload{
			Version: 1, ConversationID: conversationID, Scope: scope, Direction: "after",
			Sequence: beforePayload.NextSequence, HasMoreNewer: beforePayload.HasMoreNewer,
		})
		response.HasMoreNewer = beforePayload.HasMoreNewer
		if page.HasOlder && len(page.Items) > 0 {
			cursor := encodeTimelineCursor(timelineCursorPayload{
				Version: 1, ConversationID: conversationID, Scope: scope, Direction: "before",
				Sequence: page.Items[0].Sequence, NextSequence: beforePayload.NextSequence,
				HasMoreNewer: beforePayload.HasMoreNewer,
			})
			response.PreviousCursor = &cursor
		}
	}
	writeJSON(w, http.StatusOK, response)
}

func (h *Handler) releaseDigest(w http.ResponseWriter, r *http.Request) {
	if !h.validDigestServiceKey(r.Header) {
		writeError(w, http.StatusUnauthorized, "unauthorized", "A valid internal service key is required.", requestIDFrom(r.Context()))
		return
	}
	messageID, valid := parseUUID(r.PathValue("message_id"))
	if !valid {
		writeError(w, http.StatusBadRequest, "invalid_message_id", "message_id must be a UUID.", requestIDFrom(r.Context()))
		return
	}
	if r.URL.RawQuery != "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "Query parameters are not supported for digest releases.", requestIDFrom(r.Context()))
		return
	}
	var input struct {
		CompanyID string          `json:"company_id"`
		UserID    string          `json:"user_id"`
		Role      string          `json:"role"`
		Digest    json.RawMessage `json:"digest"`
	}
	if _, ok := h.readJSONBody(w, r, []string{"company_id", "user_id", "role", "digest"}, &input); !ok {
		return
	}
	companyID, companyOK := parseUUID(input.CompanyID)
	userID, userOK := parseUUID(input.UserID)
	if !companyOK || !userOK || !validInternalRole(input.Role) {
		writeError(w, http.StatusBadRequest, "invalid_identity", "company_id and user_id must be UUIDs and role must be a valid string.", requestIDFrom(r.Context()))
		return
	}
	if err := validateDigestSnapshot(input.Digest, messageID); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_digest", err.Error(), requestIDFrom(r.Context()))
		return
	}
	if h.store == nil {
		h.writeStorageFailure(w, requestIDFrom(r.Context()))
		return
	}
	ctx, cancel := h.storeContext(r.Context())
	defer cancel()
	released, err := h.store.ReleaseDigest(ctx, conversation.DigestReleaseRequest{
		MessageID: messageID,
		Owner:     conversation.Owner{CompanyID: companyID, UserID: userID, Role: input.Role},
		Digest:    input.Digest,
	})
	if errors.Is(err, conversation.ErrDigestConflict) {
		writeError(w, http.StatusConflict, "digest_conflict", "message_id is already associated with a different digest or owner.", requestIDFrom(r.Context()))
		return
	}
	if err != nil {
		h.writeStorageFailure(w, requestIDFrom(r.Context()))
		return
	}
	writeJSON(w, http.StatusOK, released)
}

func (h *Handler) validDigestServiceKey(headers http.Header) bool {
	if h.digestServiceToken == "" {
		return false
	}
	values := headerValues(headers, "X-Service-Key")
	if len(values) != 1 || values[0] == "" || len(values[0]) > 1024 || strings.TrimSpace(values[0]) != values[0] {
		return false
	}
	expected := sha256.Sum256([]byte(h.digestServiceToken))
	provided := sha256.Sum256([]byte(values[0]))
	return subtle.ConstantTimeCompare(expected[:], provided[:]) == 1
}

func validInternalRole(role string) bool {
	if role == "" || strings.TrimSpace(role) != role || len(role) > 160 || !utf8.ValidString(role) {
		return false
	}
	for _, char := range role {
		if unicode.IsControl(char) {
			return false
		}
	}
	return true
}

func validateDigestSnapshot(raw json.RawMessage, messageID string) error {
	if len(raw) == 0 {
		return errors.New("digest is required")
	}
	allowed := []string{"messageId", "createdAt", "greeting", "triggers", "businessImpact", "recommendedActions", "entry"}
	var digest struct {
		MessageID          string          `json:"messageId"`
		CreatedAt          string          `json:"createdAt"`
		Greeting           string          `json:"greeting"`
		Triggers           json.RawMessage `json:"triggers"`
		BusinessImpact     json.RawMessage `json:"businessImpact"`
		RecommendedActions json.RawMessage `json:"recommendedActions"`
		Entry              json.RawMessage `json:"entry"`
	}
	if err := strictjson.DecodeObject(raw, allowed, &digest); err != nil {
		return errors.New("digest must match the supported snapshot shape")
	}
	if canonicalID, ok := parseUUID(digest.MessageID); !ok || canonicalID != messageID {
		return errors.New("digest.messageId must match the UUID in the path")
	}
	if _, err := time.Parse(time.RFC3339Nano, digest.CreatedAt); err != nil {
		return errors.New("digest.createdAt must be an RFC3339 timestamp")
	}
	if strings.TrimSpace(digest.Greeting) == "" || !utf8.ValidString(digest.Greeting) {
		return errors.New("digest.greeting is required")
	}
	var triggers []struct {
		ID      string            `json:"id"`
		Text    string            `json:"text"`
		Sources []json.RawMessage `json:"sources"`
	}
	if !isJSONArray(digest.Triggers) || json.Unmarshal(digest.Triggers, &triggers) != nil {
		return errors.New("digest.triggers must be an array")
	}
	for _, trigger := range triggers {
		if strings.TrimSpace(trigger.ID) == "" || strings.TrimSpace(trigger.Text) == "" || trigger.Sources == nil {
			return errors.New("each digest trigger requires id, text, and sources")
		}
		for _, source := range trigger.Sources {
			var citation struct {
				ID              string  `json:"id"`
				Label           string  `json:"label"`
				Title           string  `json:"title"`
				URL             *string `json:"url"`
				IsBankAnalytics *bool   `json:"isBankAnalytics"`
				SourceName      *string `json:"sourceName"`
				PublishedAt     *string `json:"publishedAt"`
				Quote           *string `json:"quote"`
			}
			fields, err := strictjson.Object(source)
			if err != nil {
				return errors.New("digest sources must be JSON objects")
			}
			if err := json.Unmarshal(source, &citation); err != nil || strings.TrimSpace(citation.ID) == "" || strings.TrimSpace(citation.Label) == "" || strings.TrimSpace(citation.Title) == "" || citation.IsBankAnalytics == nil {
				return errors.New("each digest source requires id, label, title, and isBankAnalytics")
			}
			if _, ok := fields["url"]; !ok {
				return errors.New("each digest source requires url, which may be null")
			}
		}
	}
	if err := validateDigestEntry(digest.Entry); err != nil {
		return err
	}
	var impacts, actions []string
	if !isJSONArray(digest.BusinessImpact) || json.Unmarshal(digest.BusinessImpact, &impacts) != nil || !isJSONArray(digest.RecommendedActions) || json.Unmarshal(digest.RecommendedActions, &actions) != nil {
		return errors.New("digest.businessImpact and recommendedActions must be arrays of strings")
	}
	for _, value := range append(impacts, actions...) {
		if !utf8.ValidString(value) {
			return errors.New("digest text values must be valid UTF-8")
		}
	}
	return nil
}

// validateDigestEntry checks the optional two-sentence entry from BI: risks and opportunities,
// each with text (string or null) and the cards it summarizes.
func validateDigestEntry(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var entry map[string]struct {
		Text  *string `json:"text"`
		Cards []struct {
			CardID string `json:"cardId"`
		} `json:"cards"`
	}
	if err := json.Unmarshal(raw, &entry); err != nil {
		return errors.New("digest.entry must be an object with risks and opportunities")
	}
	for _, side := range []string{"risks", "opportunities"} {
		part, ok := entry[side]
		if !ok || part.Cards == nil {
			return errors.New("digest.entry requires risks and opportunities with cards")
		}
		if part.Text != nil && !utf8.ValidString(*part.Text) {
			return errors.New("digest text values must be valid UTF-8")
		}
		for _, card := range part.Cards {
			if strings.TrimSpace(card.CardID) == "" {
				return errors.New("each digest entry card requires cardId")
			}
		}
	}
	return nil
}

func isJSONArray(raw json.RawMessage) bool {
	return len(raw) > 0 && strings.HasPrefix(strings.TrimSpace(string(raw)), "[")
}

func parseTimelineLimit(raw string) (int, error) {
	value, err := parsePositiveInt(raw)
	if err != nil || value > 100 {
		return 0, errors.New("invalid timeline limit")
	}
	return value, nil
}

func parsePositiveInt(raw string) (int, error) {
	var value int
	if _, err := fmt.Sscanf(raw, "%d", &value); err != nil || value < 1 || fmt.Sprint(value) != raw {
		return 0, errors.New("invalid integer")
	}
	return value, nil
}

func timelineScope(conversationID string, owner conversation.Owner) string {
	material := fmt.Sprintf("%d:%s%d:%s%d:%s%d:%s", len(conversationID), conversationID, len(owner.CompanyID), owner.CompanyID, len(owner.UserID), owner.UserID, len(owner.Role), owner.Role)
	sum := sha256.Sum256([]byte(material))
	return hex.EncodeToString(sum[:])
}

func encodeTimelineCursor(cursor timelineCursorPayload) string {
	body, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(body)
}

func parseTimelineCursor(value string) (timelineCursorPayload, error) {
	if len(value) == 0 || len(value) > 2048 {
		return timelineCursorPayload{}, errors.New("invalid cursor")
	}
	body, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return timelineCursorPayload{}, errors.New("invalid cursor")
	}
	var cursor timelineCursorPayload
	if err := strictjson.DecodeObject(body, []string{"v", "conversation_id", "scope", "direction", "sequence", "next_sequence", "has_more_newer"}, &cursor); err != nil {
		return timelineCursorPayload{}, errors.New("invalid cursor")
	}
	canonicalID, validID := parseUUID(cursor.ConversationID)
	if cursor.Version != 1 || !validID || canonicalID != cursor.ConversationID || len(cursor.Scope) != 64 || cursor.Scope != strings.ToLower(cursor.Scope) || cursor.Sequence < 0 {
		return timelineCursorPayload{}, errors.New("invalid cursor")
	}
	if _, err := hex.DecodeString(cursor.Scope); err != nil {
		return timelineCursorPayload{}, errors.New("invalid cursor")
	}
	switch cursor.Direction {
	case "after":
		if cursor.NextSequence != 0 {
			return timelineCursorPayload{}, errors.New("invalid cursor")
		}
	case "before":
		if cursor.Sequence < 1 || cursor.NextSequence < 0 {
			return timelineCursorPayload{}, errors.New("invalid cursor")
		}
	default:
		return timelineCursorPayload{}, errors.New("invalid cursor")
	}
	return cursor, nil
}
