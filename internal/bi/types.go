package bi

import "encoding/json"

// FeedResult exposes the stable BI view fields to application code and keeps
// the original payload for lossless API forwarding.
type FeedResult struct {
	Data FeedView
	Raw  json.RawMessage
}

type FeedView struct {
	CompanyID      string          `json:"company_id"`
	Role           string          `json:"role"`
	Period         string          `json:"period"`
	Analysis       *FeedAnalysis   `json:"analysis"`
	Scope          string          `json:"scope"`
	Company        json.RawMessage `json:"company"`
	DisplayCompany json.RawMessage `json:"display_company"`
	Items          []FeedItem      `json:"items"`
	Total          int             `json:"total"`
	Page           int             `json:"page"`
	PageSize       int             `json:"page_size"`
	Counts         FeedCounts      `json:"counts"`
	Outcomes       []FeedOutcome   `json:"outcomes"`
}

type FeedAnalysis struct {
	RequestID      string          `json:"request_id"`
	RequestedBy    string          `json:"requested_by"`
	ContextVersion string          `json:"context_version"`
	Status         string          `json:"status"`
	Processing     json.RawMessage `json:"processing"`
	Error          json.RawMessage `json:"error"`
}

type FeedItem struct {
	Article         json.RawMessage `json:"article"`
	Card            *ImpactCard     `json:"card"`
	Status          string          `json:"status"`
	Rank            *int            `json:"rank"`
	RankRaw         float64         `json:"rank_raw"`
	HiddenByProfile bool            `json:"hidden_by_profile"`
	Display         json.RawMessage `json:"display"`
	Highlight       json.RawMessage `json:"highlight"`
	AnalysisID      *string         `json:"analysis_id"`
	ContextVersion  *string         `json:"context_version"`
}

type FeedCounts struct {
	News        int `json:"news"`
	HighRisk    int `json:"high_risk"`
	Opportunity int `json:"opportunity"`
	Unaccounted int `json:"unaccounted"`
	NotAnalyzed int `json:"not_analyzed"`
}

type FeedOutcome struct {
	NewsID string          `json:"news_id"`
	Status string          `json:"status"`
	CardID *string         `json:"card_id"`
	Reason json.RawMessage `json:"reason"`
}

// CardResult gives consumers typed BI identity/version fields while retaining
// the exact JSON document. Raw also exists on nested cards inside a feed.
type CardResult struct {
	Data ImpactCard
	Raw  json.RawMessage
}

// ChatAccessResult is the small trusted identity returned by BI's scoped
// internal authorization endpoint.
type ChatAccessResult struct {
	CompanyID string `json:"company_id"`
	UserID    string `json:"user_id"`
	Role      string `json:"role"`
}

// ImpactCard models the stable BI card contract. The source JSON remains
// available on Raw, and ml_card stays opaque so every original ML field lasts.
type ImpactCard struct {
	SchemaVersion      string          `json:"schema_version"`
	CardID             string          `json:"card_id"`
	Revision           int             `json:"revision"`
	NewsID             string          `json:"news_id"`
	NewsRevision       int             `json:"news_revision"`
	CompanyID          string          `json:"company_id"`
	CompanyExternalID  string          `json:"company_external_id"`
	ContextVersion     string          `json:"context_version"`
	Status             string          `json:"status"`
	Level              string          `json:"level"`
	Score              float64         `json:"score"`
	WhatHappened       json.RawMessage `json:"what_happened"`
	WhyImportant       json.RawMessage `json:"why_important"`
	Consequences       json.RawMessage `json:"consequences"`
	Actions            json.RawMessage `json:"actions"`
	BankView           json.RawMessage `json:"bank_view"`
	Hypotheses         json.RawMessage `json:"hypotheses"`
	Channels           json.RawMessage `json:"channels"`
	Factors            json.RawMessage `json:"factors"`
	Sources            json.RawMessage `json:"sources"`
	Disclaimer         string          `json:"disclaimer"`
	Trace              json.RawMessage `json:"trace"`
	CreatedAt          string          `json:"created_at"`
	MLCard             json.RawMessage `json:"ml_card"`
	ValidationWarnings []string        `json:"validation_warnings"`
	Raw                json.RawMessage `json:"-"`
}

func (card *ImpactCard) UnmarshalJSON(data []byte) error {
	type cardFields ImpactCard
	var fields cardFields
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*card = ImpactCard(fields)
	card.Raw = append(card.Raw[:0], data...)
	return nil
}
