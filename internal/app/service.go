package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/bi"
	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/ml"
	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/strictjson"
)

const (
	maxMessageBytes     = 8000
	maxInstructionBytes = 4000

	biSyncNotRequested = "not_requested"
	biSyncPending      = "pending"
	biSyncSynced       = "synced"
)

type Service struct {
	bi              bi.Reader
	chatAccess      bi.ChatAccessReader
	chatAccessToken string
	ml              ml.Reader
}

func New(biReader bi.Reader, mlReader ml.Reader) *Service {
	return NewWithChatAccess(biReader, mlReader, "")
}

func NewWithChatAccess(biReader bi.Reader, mlReader ml.Reader, chatAccessToken string) *Service {
	chatAccess, _ := biReader.(bi.ChatAccessReader)
	return &Service{bi: biReader, chatAccess: chatAccess, chatAccessToken: chatAccessToken, ml: mlReader}
}

type Authorization struct {
	CompanyID         string
	UserID            string
	Role              string
	token             string
	feed              bi.FeedResult
	cardID            string
	card              *bi.ImpactCard
	cardQueryRevision *int64
}

type ChatRequest struct {
	CompanyID         string         `json:"company_id"`
	Message           string         `json:"message"`
	CardID            *string        `json:"card_id,omitempty"`
	Revision          *int64         `json:"revision,omitempty"`
	ContextVersion    *string        `json:"context_version,omitempty"`
	ConversationID    *string        `json:"conversation_id,omitempty"`
	ContextFeedItemID *string        `json:"context_feed_item_id,omitempty"`
	History           *[]ml.ChatTurn `json:"history,omitempty"`
}

type ReanalyzeRequest struct {
	CompanyID      string  `json:"company_id"`
	Revision       int64   `json:"revision"`
	ContextVersion *string `json:"context_version,omitempty"`
	Instruction    *string `json:"instruction,omitempty"`
}

type Failure struct {
	Status  int
	Code    string
	Message string
}

type Result struct {
	Value   any
	Failure *Failure
	Cache   bool
}

type companyIdentity struct {
	ID         string `json:"id"`
	ExternalID string `json:"external_id"`
}

type provenance struct {
	CompanyID               string  `json:"company_id"`
	CompanyExternalID       string  `json:"company_external_id"`
	BIContextVersion        string  `json:"bi_context_version"`
	BIRevision              *int    `json:"bi_revision,omitempty"`
	BICardID                *string `json:"bi_card_id,omitempty"`
	MLContextVersion        string  `json:"ml_context_version"`
	MLCardVersion           *int64  `json:"ml_card_version,omitempty"`
	MLCardVersionBefore     *int64  `json:"ml_card_version_before,omitempty"`
	MLCardVersionAfter      *int64  `json:"ml_card_version_after,omitempty"`
	CardVersionAdvanced     bool    `json:"card_version_advanced,omitempty"`
	CheckedAt               string  `json:"checked_at"`
	ExactSnapshotGuaranteed bool    `json:"exact_snapshot_guaranteed"`
	BISyncStatus            string  `json:"bi_sync_status"`
	BIRevisionUnchanged     *bool   `json:"bi_revision_unchanged,omitempty"`
}

type preflight struct {
	baseContextVersion  string
	companyExternalID   string
	biRevision          *int
	biCardID            *string
	mlContextVersion    string
	mlCompanyID         string
	mlProfileID         string
	mlCardVersion       *int64
	mlCardID            *string
	mlCardEventID       *string
	mlCardContext       string
	cardVersionAdvanced bool
	cardJSON            json.RawMessage
}

// Authorize asks BI to apply its own Account JWT and membership checks before
// the exact-case JWT sub is used as ML's userId. It does not verify signatures.
func (s *Service) Authorize(ctx context.Context, token, companyID, requestID string) (*Authorization, *Failure) {
	canonicalCompany, ok := parseUUID(companyID)
	if !ok {
		return nil, failure(http.StatusBadRequest, "invalid_company_id", "company_id must be a UUID.")
	}
	feed, err := s.bi.Feed(ctx, token, bi.FeedParams{CompanyID: canonicalCompany, PageSize: 1}, requestID)
	if err != nil {
		return nil, biFailure(err)
	}
	if _, err := strictJSONObject(feed.Raw); err != nil {
		return nil, failure(http.StatusBadGateway, "invalid_upstream_response", "The business data service returned an invalid feed document.")
	}
	userID, ok := jwtSubject(token)
	if !ok {
		return nil, failure(http.StatusUnauthorized, "invalid_identity_token", "The authorized Bearer token has no valid UUID subject.")
	}
	if !validTrustedRole(feed.Data.Role) {
		return nil, failure(http.StatusBadGateway, "bi_role_contract_error", "The business data service returned an unsupported role.")
	}
	return &Authorization{CompanyID: canonicalCompany, UserID: userID, Role: feed.Data.Role, token: token, feed: feed}, nil
}

// AuthorizeConversation uses BI's scoped chat-access endpoint when configured.
// An empty scoped key preserves the feed-based path for compatible rollouts.
func (s *Service) AuthorizeConversation(ctx context.Context, token, companyID, requestID string) (*Authorization, *Failure) {
	if s.chatAccessToken == "" {
		return s.Authorize(ctx, token, companyID, requestID)
	}
	canonicalCompany, ok := parseUUID(companyID)
	if !ok {
		return nil, failure(http.StatusBadRequest, "invalid_company_id", "company_id must be a UUID.")
	}
	subject, ok := jwtSubject(token)
	if !ok {
		return nil, failure(http.StatusUnauthorized, "invalid_identity_token", "The authorized Bearer token has no valid UUID subject.")
	}
	if s.chatAccess == nil {
		return nil, failure(http.StatusBadGateway, "upstream_failure", "The business data service is unavailable.")
	}
	access, err := s.chatAccess.ChatAccess(ctx, token, s.chatAccessToken, canonicalCompany, requestID)
	if err != nil {
		return nil, biFailure(err)
	}
	responseCompany, companyOK := parseUUID(access.CompanyID)
	responseUser, userOK := parseUUID(access.UserID)
	subjectID, subjectOK := parseUUID(subject)
	if !companyOK || responseCompany != canonicalCompany || !userOK || !subjectOK || responseUser != subjectID || !validTrustedRole(access.Role) {
		return nil, failure(http.StatusBadGateway, "bi_authz_contract_error", "The business data service returned an identity that does not match the authorization request.")
	}
	return &Authorization{CompanyID: canonicalCompany, UserID: subject, Role: access.Role, token: token}, nil
}

// AuthorizeCard revalidates the selected BI resource before idempotency lookup.
// The returned card is reused by a new execution; replay hits do no ML reads.
func (s *Service) AuthorizeCard(ctx context.Context, auth *Authorization, cardID string, revision *int64, requestID string) *Failure {
	if !validCardID(cardID) {
		return failure(http.StatusBadRequest, "invalid_card_id", "card_id must be a safe opaque path segment of at most 250 characters.")
	}
	card, err := s.bi.Card(ctx, auth.token, cardID, revision, requestID)
	if err != nil {
		return biFailure(err)
	}
	if _, err := strictJSONObject(card.Raw); err != nil || validateBICard(&card.Data, cardID, auth.CompanyID, revision) != nil {
		return failure(http.StatusBadGateway, "bi_card_contract_error", "The business data service returned a card with inconsistent identity or version fields.")
	}
	requestedRevision := cloneRevision(revision)
	auth.cardID, auth.card, auth.cardQueryRevision = cardID, &card.Data, requestedRevision
	return nil
}

func (s *Service) Chat(ctx context.Context, auth *Authorization, request ChatRequest, requestID string) Result {
	if fail := ValidateChatRequest(request); fail != nil {
		return failed(fail, false)
	}

	state, fail := s.preflight(ctx, auth, request.CardID, request.Revision, request.ContextVersion, true, requestID)
	if fail != nil {
		return failed(fail, false)
	}
	var eventID *string
	if request.ContextFeedItemID != nil {
		canonicalEvent, _ := parseNewsID(*request.ContextFeedItemID)
		if state.mlCardEventID != nil {
			cardEvent, _ := parseNewsID(*state.mlCardEventID)
			if cardEvent != canonicalEvent {
				return failed(failure(http.StatusBadRequest, "card_event_mismatch", "The card belongs to a different news item."), false)
			}
		}
		eventID = &canonicalEvent
	}
	response, err := s.ml.Chat(ctx, ml.ChatRequest{
		CompanyID:         state.mlCompanyID,
		UserID:            auth.UserID,
		ProfileID:         state.mlProfileID,
		Role:              auth.Role,
		Message:           request.Message,
		ContextCardID:     state.mlCardID,
		ContextFeedItemID: eventID,
		History:           request.History,
	}, requestID)
	if err != nil {
		if ml.IsOutcomeUnknown(err) {
			return unknownOutcome()
		}
		return failed(mlFailure(err), false)
	}
	payload, err := strictJSONObject(response)
	if err != nil {
		return unknownOutcome()
	}
	prov := makeProvenance(auth, state, nil, nil)
	if hasPresentationChange(payload) {
		prov.BISyncStatus = s.refreshPresentation(ctx, auth, requestID)
		payload["presentation_sync"], _ = json.Marshal(prov.BISyncStatus)
	}
	payload["provenance"], _ = json.Marshal(prov)
	return Result{Value: payload, Cache: true}
}

func (s *Service) Reanalyze(ctx context.Context, auth *Authorization, cardID string, request ReanalyzeRequest, requestID string) Result {
	if fail := ValidateReanalyzeRequest(cardID, request); fail != nil {
		return failed(fail, false)
	}
	state, fail := s.preflight(ctx, auth, &cardID, &request.Revision, request.ContextVersion, false, requestID)
	if fail != nil {
		return failed(fail, false)
	}
	if state.mlCardID == nil || state.mlCardVersion == nil || state.mlCardEventID == nil {
		return failed(failure(http.StatusBadGateway, "bi_card_contract_error", "The business data service returned an incomplete ML card."), false)
	}
	cardJSON, err := s.ml.Rebuild(ctx, *state.mlCardID, request.Instruction, requestID)
	if err != nil {
		if ml.IsOutcomeUnknown(err) {
			return unknownOutcome()
		}
		return failed(mlFailure(err), false)
	}
	returnedCard, err := strictJSONObject(cardJSON)
	if err != nil {
		return unknownOutcome()
	}
	returnedID, okID := stringField(returnedCard, "card_id")
	returnedCompany, okCompany := stringField(returnedCard, "company_id")
	returnedEvent, okEvent := stringField(returnedCard, "event_id")
	returnedVersion, okVersion := intField(returnedCard, "version")
	changes := returnedCard["changes"]
	var rebuild struct {
		Rebuilt *bool `json:"rebuilt"`
	}
	if !isNullJSON(changes) && json.Unmarshal(changes, &rebuild) != nil {
		return unknownOutcome()
	}
	unchanged := rebuild.Rebuilt != nil && !*rebuild.Rebuilt
	returnedContext, okContext := nativeContextVersion(returnedCard, unchanged && isArchivedCompany(state.mlCompanyID, state.companyExternalID))
	validVersion := returnedVersion > *state.mlCardVersion && returnedContext == state.mlContextVersion
	if unchanged {
		validVersion = returnedVersion == *state.mlCardVersion && returnedContext == state.mlCardContext
	}
	if !okID || returnedID != *state.mlCardID || !okCompany || returnedCompany != state.mlCompanyID ||
		!okEvent || returnedEvent != *state.mlCardEventID || !okVersion || !validVersion ||
		!okContext {
		return unknownOutcome()
	}
	currentContext, err := s.ml.CompanyContext(ctx, state.mlCompanyID, requestID)
	if err != nil {
		return unknownOutcome()
	}
	postVersion, postExternal, okContext := currentMLContextForBase(currentContext, state.baseContextVersion)
	if !okContext || postExternal != state.companyExternalID || postVersion != state.mlContextVersion {
		return unknownOutcome()
	}
	prov := makeProvenance(auth, state, state.mlCardVersion, &returnedVersion)
	if !unchanged {
		prov.BISyncStatus = s.refreshPresentation(ctx, auth, requestID)
	}
	if prov.BISyncStatus == biSyncNotRequested {
		sameRevision := true
		prov.BIRevisionUnchanged = &sameRevision
	}
	payload := map[string]any{
		"card":              json.RawMessage(cardJSON),
		"provenance":        prov,
		"presentation_sync": prov.BISyncStatus,
	}
	if !isNullJSON(changes) {
		payload["changes"] = changes
	}
	return Result{Value: payload, Cache: true}
}

func hasPresentationChange(payload map[string]json.RawMessage) bool {
	for _, field := range []string{"profile", "company"} {
		if !isNullJSON(payload[field]) {
			return true
		}
	}
	if isNullJSON(payload["card"]) {
		return false
	}
	var changes struct {
		Rebuilt *bool `json:"rebuilt"`
	}
	_ = json.Unmarshal(payload["changes"], &changes)
	return changes.Rebuilt == nil || *changes.Rebuilt
}

func (s *Service) refreshPresentation(ctx context.Context, auth *Authorization, requestID string) string {
	refresher, ok := s.bi.(bi.PresentationRefresher)
	if !ok {
		return biSyncNotRequested
	}
	if err := refresher.RefreshPresentation(ctx, auth.token, auth.CompanyID, requestID); err != nil {
		return biSyncPending
	}
	return biSyncSynced
}

func ValidateChatRequest(request ChatRequest) *Failure {
	if len(request.Message) == 0 || len(request.Message) > maxMessageBytes || !utf8.ValidString(request.Message) {
		return failure(http.StatusBadRequest, "invalid_message", "message must contain between 1 and 8000 UTF-8 bytes.")
	}
	if request.Revision != nil && request.CardID == nil {
		return failure(http.StatusBadRequest, "invalid_revision", "revision is allowed only when card_id is provided.")
	}
	if request.ContextVersion != nil && !validContextVersion(*request.ContextVersion) {
		return failure(http.StatusBadRequest, "invalid_context_version", "context_version must be a BI sha256 context version.")
	}
	if request.CardID != nil && !validCardID(*request.CardID) {
		return failure(http.StatusBadRequest, "invalid_card_id", "card_id must be a safe opaque path segment of at most 250 characters.")
	}
	if request.ContextFeedItemID != nil {
		if _, ok := parseNewsID(*request.ContextFeedItemID); !ok {
			return failure(http.StatusBadRequest, "invalid_context_feed_item_id", "context_feed_item_id must be a UUID.")
		}
	}
	if request.History != nil {
		if len(*request.History) > 20 {
			return failure(http.StatusBadRequest, "invalid_history", "history may contain at most 20 turns.")
		}
		for _, turn := range *request.History {
			if (turn.Role != "user" && turn.Role != "assistant") || !utf8.ValidString(turn.Content) || utf8.RuneCountInString(turn.Content) > 4000 {
				return failure(http.StatusBadRequest, "invalid_history", "Each turn requires a user or assistant role and content of at most 4000 characters.")
			}
		}
	}
	if request.ConversationID != nil {
		if _, ok := parseUUID(*request.ConversationID); !ok {
			return failure(http.StatusBadRequest, "invalid_conversation_id", "conversation_id must be a UUID.")
		}
	}
	return nil
}

func ValidateReanalyzeRequest(cardID string, request ReanalyzeRequest) *Failure {
	if request.Revision < 1 {
		return failure(http.StatusBadRequest, "invalid_revision", "revision must be a positive integer.")
	}
	if request.ContextVersion != nil && !validContextVersion(*request.ContextVersion) {
		return failure(http.StatusBadRequest, "invalid_context_version", "context_version must be a BI sha256 context version.")
	}
	if request.Instruction != nil && (len(*request.Instruction) == 0 || len(*request.Instruction) > maxInstructionBytes || !utf8.ValidString(*request.Instruction)) {
		return failure(http.StatusBadRequest, "invalid_instruction", "instruction must contain between 1 and 4000 UTF-8 bytes when provided.")
	}
	if !validCardID(cardID) {
		return failure(http.StatusBadRequest, "invalid_card_id", "card_id must be a safe opaque path segment of at most 250 characters.")
	}
	return nil
}

func (s *Service) preflight(ctx context.Context, auth *Authorization, cardID *string, revision *int64, expectedContext *string, allowNewerMLCard bool, requestID string) (*preflight, *Failure) {
	var sourceCard *bi.ImpactCard
	if cardID != nil {
		if auth.card != nil && auth.cardID == *cardID && equalRevision(auth.cardQueryRevision, revision) {
			sourceCard = auth.card
		} else {
			card, err := s.bi.Card(ctx, auth.token, *cardID, revision, requestID)
			if err != nil {
				return nil, biFailure(err)
			}
			if _, err := strictJSONObject(card.Raw); err != nil || validateBICard(&card.Data, *cardID, auth.CompanyID, revision) != nil {
				return nil, failure(http.StatusBadGateway, "bi_card_contract_error", "The business data service returned a card with inconsistent identity or version fields.")
			}
			sourceCard = &card.Data
		}
	} else {
		if isNullJSON(auth.feed.Data.Company) || auth.feed.Data.Analysis == nil || !validContextVersion(auth.feed.Data.Analysis.ContextVersion) {
			return nil, failure(http.StatusConflict, "context_not_ready", "A prepared company context is not available yet.")
		}
	}

	var baseVersion, externalID string
	var biRevision *int
	var sourceCardID *string
	if sourceCard != nil {
		baseVersion, externalID = sourceCard.ContextVersion, sourceCard.CompanyExternalID
		revisionCopy, idCopy := sourceCard.Revision, sourceCard.CardID
		biRevision, sourceCardID = &revisionCopy, &idCopy
	} else {
		feedCompany, ok := companyFromJSON(auth.feed.Data.Company)
		if !ok || feedCompany.ID != auth.CompanyID || feedCompany.ExternalID == "" {
			return nil, failure(http.StatusConflict, "context_not_ready", "A prepared company context is not available yet.")
		}
		baseVersion, externalID = auth.feed.Data.Analysis.ContextVersion, feedCompany.ExternalID
	}
	if expectedContext != nil && *expectedContext != baseVersion {
		return nil, failure(http.StatusConflict, "context_version_conflict", "The requested BI context version is no longer current.")
	}

	snapshot, err := s.bi.CompanyContext(ctx, auth.token, auth.CompanyID, baseVersion, requestID)
	if err != nil {
		if isBIStatus(err, http.StatusNotFound) {
			return nil, failure(http.StatusConflict, "context_not_ready", "The requested BI context snapshot is not available.")
		}
		return nil, biFailure(err)
	}
	snapshotCompany, ok := snapshotCompany(snapshot)
	if !ok || snapshotCompany.ID != auth.CompanyID || snapshotCompany.ExternalID != externalID {
		return nil, failure(http.StatusConflict, "context_identity_conflict", "The stored BI context does not match the authorized company.")
	}

	var nativeCard nativeCardRef
	mlCompanyID, mlProfileID := auth.CompanyID, ""
	if usesArchivePresentation(auth.feed.Data.DisplayCompany, externalID) {
		mlCompanyID, mlProfileID = externalID, auth.UserID+":"+externalID
	}
	if sourceCard != nil {
		nativeCard, ok = cardFromBI(sourceCard.MLCard, sourceCard.CardID, auth.CompanyID, externalID, baseVersion)
		if !ok {
			return nil, failure(http.StatusBadGateway, "bi_card_contract_error", "The business data service returned an invalid native ML card reference.")
		}
		mlCompanyID = nativeCard.CompanyID
	}
	mlContextJSON, err := s.ml.CompanyContext(ctx, mlCompanyID, requestID)
	if err != nil {
		if isMLStatus(err, http.StatusNotFound) {
			return nil, failure(http.StatusConflict, "ml_context_conflict", "The ML company context is missing for the authorized company.")
		}
		return nil, mlFailure(err)
	}
	mlVersion, mlExternal, ok := currentMLContextForBase(mlContextJSON, baseVersion)
	if !ok || mlExternal != externalID {
		return nil, failure(http.StatusConflict, "ml_context_conflict", "The current ML company context does not match the authorized BI context.")
	}

	state := &preflight{
		baseContextVersion: baseVersion,
		companyExternalID:  externalID,
		biRevision:         biRevision,
		biCardID:           sourceCardID,
		mlContextVersion:   mlVersion,
		mlCompanyID:        mlCompanyID,
		mlProfileID:        mlProfileID,
	}
	if sourceCard == nil {
		return state, nil
	}
	mlCardJSON, err := s.ml.Card(ctx, nativeCard.ID, requestID)
	if err != nil {
		if isMLStatus(err, http.StatusNotFound) {
			return nil, failure(http.StatusConflict, "ml_card_conflict", "The current ML card is missing or stale relative to BI.")
		}
		return nil, mlFailure(err)
	}
	mlCard, err := strictJSONObject(mlCardJSON)
	if err != nil {
		return nil, failure(http.StatusBadGateway, "invalid_ml_response", "The ML service returned an invalid card document.")
	}
	currentID, idOK := stringField(mlCard, "card_id")
	currentCompany, companyOK := stringField(mlCard, "company_id")
	currentVersion, versionOK := intField(mlCard, "version")
	archived := isArchivedCompany(nativeCard.CompanyID, externalID)
	currentContext, contextOK := nativeContextVersion(mlCard, archived)
	currentEvent, eventOK := stringField(mlCard, "event_id")
	if !idOK || currentID != nativeCard.ID || !companyOK || currentCompany != nativeCard.CompanyID || !versionOK ||
		!contextOK || !eventOK || currentEvent == "" {
		return nil, failure(http.StatusConflict, "ml_card_conflict", "The current ML card is missing or stale relative to BI and company context.")
	}
	sameVersion := currentVersion == nativeCard.Version
	versionAdvanced := currentVersion > nativeCard.Version
	if !sameVersion && (!allowNewerMLCard || !versionAdvanced || !sameAuthorizedCardEvent(sourceCard, currentEvent)) {
		return nil, failure(http.StatusConflict, "ml_card_conflict", "The current ML card is missing or stale relative to BI and company context.")
	}
	contextMatches := false
	if sameVersion {
		contextMatches = currentContext == nativeCard.ContextVersion && (archived || currentContext == mlVersion)
	} else if archived {
		// Archive references can retain historical contexts, so they may only
		// advance within the exact context already authorized by BI.
		contextMatches = currentContext == nativeCard.ContextVersion
	} else {
		// For account cards, cardFromBI has already verified that the BI
		// reference uses this base context. A newer ML version may have moved
		// to a later effective override under the same base.
		contextMatches = currentContext == mlVersion && effectiveContextAtOrBefore(nativeCard.ContextVersion, mlVersion, baseVersion)
	}
	if !contextMatches {
		return nil, failure(http.StatusConflict, "ml_card_conflict", "The current ML card is missing or stale relative to BI and company context.")
	}
	state.mlCardID = &nativeCard.ID
	state.mlCardVersion = &currentVersion
	state.mlCardEventID = &currentEvent
	state.mlCardContext = currentContext
	state.cardVersionAdvanced = versionAdvanced
	state.cardJSON = append(json.RawMessage(nil), mlCardJSON...)
	return state, nil
}

// sameAuthorizedCardEvent allows a newer ML version to satisfy an older BI
// reference only when it still represents the BI-authorized news item. The
// nested ML event, when present, provides a second consistency check.
func sameAuthorizedCardEvent(sourceCard *bi.ImpactCard, currentEvent string) bool {
	authorizedEvent, ok := parseNewsID(sourceCard.NewsID)
	if !ok {
		return false
	}
	currentEventID, ok := parseNewsID(currentEvent)
	if !ok || currentEventID != authorizedEvent {
		return false
	}

	reference, err := strictJSONObject(sourceCard.MLCard)
	if err != nil {
		return false
	}
	if originalRaw, exists := reference["event_id"]; exists && !isNullJSON(originalRaw) {
		var originalEvent string
		if json.Unmarshal(originalRaw, &originalEvent) != nil || originalEvent == "" {
			return false
		}
		originalEventID, ok := parseNewsID(originalEvent)
		if !ok || originalEventID != authorizedEvent {
			return false
		}
	}
	return true
}

type nativeCardRef struct {
	ID             string
	CompanyID      string
	Version        int64
	ContextVersion string
}

func cardFromBI(raw json.RawMessage, outerID, companyID, externalID, contextVersion string) (nativeCardRef, bool) {
	fields, err := strictJSONObject(raw)
	if err != nil {
		return nativeCardRef{}, false
	}
	id, idOK := stringField(fields, "card_id")
	nativeCompany, companyOK := stringField(fields, "company_id")
	version, versionOK := intField(fields, "version")
	archived := isArchivedCompany(nativeCompany, externalID)
	nativeContext, contextOK := nativeContextVersion(fields, archived)
	if !idOK || id == "" || id != outerID || !companyOK || (!archived && nativeCompany != companyID) || !versionOK || version < 1 ||
		!contextOK || (!archived && !validEffectiveContextVersion(nativeContext, contextVersion)) {
		return nativeCardRef{}, false
	}
	return nativeCardRef{ID: id, CompanyID: nativeCompany, Version: version, ContextVersion: nativeContext}, true
}

func nativeContextVersion(fields map[string]json.RawMessage, archived bool) (string, bool) {
	if value, ok := stringField(fields, "context_version"); ok {
		return value, true
	}
	return "", archived && isNullJSON(fields["context_version"])
}

func validateBICard(card *bi.ImpactCard, cardID, companyID string, revision *int64) error {
	if card.CardID != cardID || card.CompanyID != companyID || card.Revision < 1 ||
		(revision != nil && int64(card.Revision) != *revision) || card.CompanyExternalID == "" ||
		!validContextVersion(card.ContextVersion) {
		return errors.New("BI card identity mismatch")
	}
	if _, ok := cardFromBI(card.MLCard, card.CardID, companyID, card.CompanyExternalID, card.ContextVersion); !ok {
		return errors.New("BI native ML card reference mismatch")
	}
	return nil
}

func cloneRevision(value *int64) *int64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func equalRevision(left, right *int64) bool {
	return left == nil && right == nil || left != nil && right != nil && *left == *right
}

func currentMLContextForBase(raw json.RawMessage, baseVersion string) (effectiveVersion, externalID string, ok bool) {
	fields, err := strictJSONObject(raw)
	if err != nil {
		return "", "", false
	}
	origin, okOrigin := stringField(fields, "origin")
	current, okCurrent := stringField(fields, "context_version")
	rawCompany, rawOK := objectField(fields, "raw")
	external, okExternal := stringField(rawCompany, "external_id")
	if !okOrigin || origin != "account" || !okCurrent || !rawOK || !okExternal || external == "" || !validContextVersion(baseVersion) {
		return "", "", false
	}
	if current != baseVersion {
		return "", "", false
	}
	expected := baseVersion
	versions, present := fields["overrides"]
	if !present || isNullJSON(versions) {
		return "", "", false
	}
	var history []map[string]json.RawMessage
	if json.Unmarshal(versions, &history) != nil || history == nil {
		return "", "", false
	}
	if len(history) > 0 {
		version, ok := intField(history[len(history)-1], "version")
		if !ok || version < 1 {
			return "", "", false
		}
		expected += "|u" + strconv.FormatInt(version, 10)
	}
	return expected, external, true
}

func validEffectiveContextVersion(value, baseVersion string) bool {
	if !validContextVersion(baseVersion) {
		return false
	}
	if value == baseVersion {
		return true
	}
	prefix := baseVersion + "|u"
	if !strings.HasPrefix(value, prefix) {
		return false
	}
	versionText := strings.TrimPrefix(value, prefix)
	version, err := strconv.ParseInt(versionText, 10, 64)
	return err == nil && version > 0 && strconv.FormatInt(version, 10) == versionText
}

func effectiveContextAtOrBefore(reference, current, baseVersion string) bool {
	version := func(value string) (int64, bool) {
		if value == baseVersion {
			return 0, true
		}
		if !validEffectiveContextVersion(value, baseVersion) {
			return 0, false
		}
		number, err := strconv.ParseInt(strings.TrimPrefix(value, baseVersion+"|u"), 10, 64)
		return number, err == nil
	}
	referenceVersion, referenceOK := version(reference)
	currentVersion, currentOK := version(current)
	return referenceOK && currentOK && referenceVersion <= currentVersion
}

func makeProvenance(auth *Authorization, state *preflight, before, after *int64) provenance {
	var nativeVersion *int64
	if after == nil {
		nativeVersion = state.mlCardVersion
	}
	return provenance{
		CompanyID:               auth.CompanyID,
		CompanyExternalID:       state.companyExternalID,
		BIContextVersion:        state.baseContextVersion,
		BIRevision:              state.biRevision,
		BICardID:                state.biCardID,
		MLContextVersion:        state.mlContextVersion,
		MLCardVersion:           nativeVersion,
		MLCardVersionBefore:     before,
		MLCardVersionAfter:      after,
		CardVersionAdvanced:     state.cardVersionAdvanced,
		CheckedAt:               time.Now().UTC().Format(time.RFC3339Nano),
		ExactSnapshotGuaranteed: false,
		BISyncStatus:            biSyncNotRequested,
	}
}

func jwtSubject(token string) (string, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[1] == "" {
		return "", false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", false
	}
	fields, err := strictjson.Object(payload)
	if err != nil {
		return "", false
	}
	value, exists := fields["sub"]
	if !exists {
		return "", false
	}
	var subject string
	if json.Unmarshal(value, &subject) != nil {
		return "", false
	}
	_, ok := parseUUID(subject)
	return subject, ok
}

func strictJSONObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	return strictjson.Object(raw)
}

func companyFromJSON(raw json.RawMessage) (companyIdentity, bool) {
	fields, err := strictJSONObject(raw)
	if err != nil {
		return companyIdentity{}, false
	}
	id, okID := stringField(fields, "id")
	external, okExternal := stringField(fields, "external_id")
	return companyIdentity{ID: id, ExternalID: external}, okID && okExternal
}

func usesArchivePresentation(raw json.RawMessage, externalID string) bool {
	fields, err := strictJSONObject(raw)
	if err != nil {
		return false
	}
	id, ok := stringField(fields, "id")
	return ok && isArchivedCompany(id, externalID)
}

func isArchivedCompany(companyID, externalID string) bool {
	return companyID == externalID && strings.HasPrefix(externalID, "U_")
}

func snapshotCompany(raw json.RawMessage) (companyIdentity, bool) {
	fields, err := strictJSONObject(raw)
	if err != nil {
		return companyIdentity{}, false
	}
	company, ok := objectField(fields, "company")
	if !ok {
		return companyIdentity{}, false
	}
	id, okID := stringField(company, "id")
	external, okExternal := stringField(company, "external_id")
	return companyIdentity{ID: id, ExternalID: external}, okID && okExternal
}

func objectField(fields map[string]json.RawMessage, key string) (map[string]json.RawMessage, bool) {
	raw, ok := fields[key]
	if !ok {
		return nil, false
	}
	value, err := strictJSONObject(raw)
	return value, err == nil
}

func stringField(fields map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := fields[key]
	if !ok || isNullJSON(raw) {
		return "", false
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func intField(fields map[string]json.RawMessage, key string) (int64, bool) {
	raw, ok := fields[key]
	if !ok || isNullJSON(raw) {
		return 0, false
	}
	var number json.Number
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if decoder.Decode(&number) != nil {
		return 0, false
	}
	value, err := strconv.ParseInt(number.String(), 10, 64)
	return value, err == nil
}

func isNullJSON(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null" || len(raw) == 0
}

func validTrustedRole(role string) bool {
	switch role {
	case "собственник бизнеса", "генеральный директор", "финансовый директор", "главный бухгалтер", "руководитель казначейства", "другие руководители":
		return true
	default:
		return false
	}
}

func validContextVersion(value string) bool {
	if len(value) != len("sha256:")+64 || !strings.HasPrefix(value, "sha256:") || value != strings.ToLower(value) {
		return false
	}
	for _, char := range strings.TrimPrefix(value, "sha256:") {
		if !(char >= '0' && char <= '9' || char >= 'a' && char <= 'f') {
			return false
		}
	}
	return true
}

func validCardID(value string) bool {
	if value == "" || value == "." || value == ".." || !utf8.ValidString(value) || len([]rune(value)) > 250 || strings.ContainsAny(value, "/\\") {
		return false
	}
	for _, char := range value {
		if char < 0x20 || char == 0x7f {
			return false
		}
	}
	return true
}

func parseNewsID(value string) (string, bool) {
	if len(value) == 32 {
		value = value[:8] + "-" + value[8:12] + "-" + value[12:16] + "-" + value[16:20] + "-" + value[20:]
	}
	return parseUUID(value)
}

func parseUUID(value string) (string, bool) {
	if len(value) != 36 {
		return "", false
	}
	for index, char := range value {
		switch index {
		case 8, 13, 18, 23:
			if char != '-' {
				return "", false
			}
		default:
			if !(char >= '0' && char <= '9' || char >= 'a' && char <= 'f' || char >= 'A' && char <= 'F') {
				return "", false
			}
		}
	}
	return strings.ToLower(value), true
}

func biFailure(err error) *Failure {
	var upstream *bi.UpstreamError
	if errors.As(err, &upstream) && upstream.Kind == bi.ErrorHTTP && upstream.StatusCode >= 400 && upstream.StatusCode <= 499 {
		switch upstream.StatusCode {
		case http.StatusUnauthorized:
			return failure(http.StatusUnauthorized, "unauthorized", "The business data service rejected the credentials.")
		case http.StatusForbidden:
			return failure(http.StatusForbidden, "forbidden", "The business data service denied access.")
		case http.StatusNotFound:
			return failure(http.StatusNotFound, "not_found", "The requested business data was not found.")
		case http.StatusUnprocessableEntity:
			return failure(http.StatusUnprocessableEntity, "upstream_rejected", "The business data service rejected the request.")
		default:
			return failure(upstream.StatusCode, "upstream_rejected", "The business data service rejected the request.")
		}
	}
	if errors.As(err, &upstream) {
		if upstream.Kind == bi.ErrorTooLarge {
			return failure(http.StatusBadGateway, "upstream_response_too_large", "The business data response exceeded the configured limit.")
		}
		if upstream.Kind == bi.ErrorInvalidJSON {
			return failure(http.StatusBadGateway, "invalid_upstream_response", "The business data service returned an invalid response.")
		}
	}
	return failure(http.StatusBadGateway, "business_data_unavailable", "The business data service is unavailable.")
}

func mlFailure(err error) *Failure {
	var upstream *ml.UpstreamError
	if errors.As(err, &upstream) {
		if upstream.Kind == ml.ErrorTooLarge {
			return failure(http.StatusBadGateway, "upstream_response_too_large", "The ML response exceeded the configured limit.")
		}
		if upstream.Kind == ml.ErrorInvalidJSON {
			return failure(http.StatusBadGateway, "invalid_ml_response", "The ML service returned an invalid response.")
		}
		if upstream.Kind == ml.ErrorHTTP && upstream.StatusCode >= 400 && upstream.StatusCode <= 499 {
			return failure(http.StatusBadGateway, "ml_rejected", "The ML service rejected the request.")
		}
	}
	return failure(http.StatusBadGateway, "ml_unavailable", "The ML service is unavailable.")
}

func isBIStatus(err error, status int) bool {
	var upstream *bi.UpstreamError
	return errors.As(err, &upstream) && upstream.StatusCode == status && upstream.Kind == bi.ErrorHTTP
}

func isMLStatus(err error, status int) bool {
	var upstream *ml.UpstreamError
	return errors.As(err, &upstream) && upstream.StatusCode == status && upstream.Kind == ml.ErrorHTTP
}

func failure(status int, code, message string) *Failure {
	return &Failure{Status: status, Code: code, Message: message}
}

func failed(err *Failure, cache bool) Result { return Result{Failure: err, Cache: cache} }

func unknownOutcome() Result {
	return failed(failure(http.StatusGatewayTimeout, "outcome_unknown", "The ML request outcome is unknown; do not retry this mutation automatically."), true)
}
