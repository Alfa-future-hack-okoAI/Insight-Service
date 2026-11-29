package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/conversation"
	"github.com/jackc/pgx/v5"
)

func TestPostgresMigrateSerializesConcurrentFirstOpen(t *testing.T) {
	baseURL, schema, drop := isolatedSchema(t)
	defer drop()
	databaseURL := withSearchPath(t, baseURL, schema)

	start := make(chan struct{})
	results := make(chan error, 2)
	var stores [2]*Postgres
	var wg sync.WaitGroup
	for i := range stores {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			opened, err := Open(ctx, databaseURL, PoolConfig{Timeout: 5 * time.Second})
			if err == nil {
				stores[index] = opened
			}
			results <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatalf("concurrent initial migration failed: %v", err)
		}
	}
	for _, opened := range stores {
		if opened != nil {
			defer opened.Close()
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := stores[0].Migrate(ctx); err != nil {
		t.Fatalf("re-running the migration failed: %v", err)
	}
	if err := stores[1].Ping(ctx); err != nil {
		t.Fatalf("second migrated pool is not usable: %v", err)
	}
}

func TestPostgresPersistsReplayAndFencesExpiredFinalizeAndAbort(t *testing.T) {
	baseURL, schema, drop := isolatedSchema(t)
	defer drop()
	databaseURL := withSearchPath(t, baseURL, schema)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	first, err := Open(ctx, databaseURL, PoolConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal("first store open failed")
	}
	owner := testOwner()
	conversationID := testUUID(t)
	if _, err := first.pool.Exec(ctx, `INSERT INTO conversations (id, company_id, owner_user_id, owner_role) VALUES ($1,$2,$3,$4)`, conversationID, owner.CompanyID, owner.UserID, owner.Role); err != nil {
		t.Fatal("conversation fixture insert failed")
	}

	completedKey := testUUID(t)
	completed := reserveTestTurn(t, first, owner, conversationID, completedKey, time.Minute)
	response := conversation.Response{Status: 200, Body: []byte(`{"replyId":"synthetic","content":"test-only"}`)}
	if changed, err := first.Finalize(ctx, completedKey, completed.ExecutionToken, response, conversation.StateSucceeded); err != nil || !changed {
		t.Fatalf("finalize failed: changed=%v err=%v", changed, err)
	}
	first.Close()

	second, err := Open(ctx, databaseURL, PoolConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal("reopened store failed")
	}
	defer second.Close()
	replayed, err := second.Lookup(ctx, completedKey, owner, testDigest, conversation.KindChat)
	if err != nil || replayed.Disposition != conversation.Replayed || replayed.Response.Status != response.Status || string(replayed.Response.Body) != string(response.Body) {
		t.Fatalf("terminal response did not survive reopen: result=%+v err=%v", replayed, err)
	}

	finalizeKey := testUUID(t)
	lateFinalize := reserveTestTurn(t, second, owner, conversationID, finalizeKey, 40*time.Millisecond)
	time.Sleep(70 * time.Millisecond)
	if changed, err := second.Finalize(ctx, finalizeKey, lateFinalize.ExecutionToken, response, conversation.StateSucceeded); err != nil || changed {
		t.Fatalf("late finalize was accepted: changed=%v err=%v", changed, err)
	}

	abortKey := testUUID(t)
	lateAbort := reserveTestTurn(t, second, owner, conversationID, abortKey, 40*time.Millisecond)
	time.Sleep(70 * time.Millisecond)
	if removed, err := second.Abort(ctx, abortKey, lateAbort.ExecutionToken); err != nil || removed {
		t.Fatalf("late abort deleted an expired reservation: removed=%v err=%v", removed, err)
	}

	historyKey := testUUID(t)
	reserveTestTurn(t, second, owner, conversationID, historyKey, 40*time.Millisecond)
	time.Sleep(70 * time.Millisecond)
	page, err := second.History(ctx, conversationID, owner, 0, 20, 2<<20)
	if err != nil {
		t.Fatalf("history recovery failed: %v", err)
	}
	if len(page.Turns) != 4 {
		t.Fatalf("history has %d turns, want completed plus 3 expired reservations", len(page.Turns))
	}
	for _, turn := range page.Turns[1:] {
		if turn.Status != string(conversation.StateOutcomeUnknown) {
			t.Errorf("expired abandoned turn %d has status %q", turn.Sequence, turn.Status)
		}
	}
	for _, key := range []string{finalizeKey, abortKey, historyKey} {
		stored, err := second.Lookup(ctx, key, owner, testDigest, conversation.KindChat)
		if err != nil || stored.Disposition != conversation.Replayed || stored.State != conversation.StateOutcomeUnknown {
			t.Errorf("expired operation %s was not persisted as unknown: result=%+v err=%v", key, stored, err)
		}
	}
	firstPage, err := second.History(ctx, conversationID, owner, 0, 2, 2<<20)
	if err != nil || len(firstPage.Turns) != 2 || firstPage.NextAfter == nil || *firstPage.NextAfter != 2 {
		t.Fatalf("first ordered history page is malformed: page=%+v err=%v", firstPage, err)
	}
	secondPage, err := second.History(ctx, conversationID, owner, *firstPage.NextAfter, 2, 2<<20)
	if err != nil || len(secondPage.Turns) != 2 || secondPage.Turns[0].Sequence != 3 || secondPage.NextAfter != nil {
		t.Fatalf("second ordered history page is malformed: page=%+v err=%v", secondPage, err)
	}

	largeKey := testUUID(t)
	largeTurn := reserveTestTurn(t, second, owner, conversationID, largeKey, time.Minute)
	largeResponse := conversation.Response{Status: 200, Body: []byte(`{"content":"` + strings.Repeat("<", 5<<20) + `"}`)}
	if changed, err := second.Finalize(ctx, largeKey, largeTurn.ExecutionToken, largeResponse, conversation.StateSucceeded); err != nil || !changed {
		t.Fatalf("large synthetic response finalize failed: changed=%v err=%v", changed, err)
	}
	largePage, err := second.History(ctx, conversationID, owner, 4, 1, 6<<20)
	if err != nil || len(largePage.Turns) != 1 || largePage.Turns[0].Sequence != 5 {
		t.Fatalf("large HTML response did not fit one bounded page: turns=%d err=%v", len(largePage.Turns), err)
	}
	encodedPage, err := encodeJSONNoEscape(largePage)
	if err != nil || len(encodedPage) > 6<<20 {
		t.Fatalf("large history page exceeded its byte bound: bytes=%d err=%v", len(encodedPage), err)
	}
}

func TestPostgresGlobalLedgerAndConcurrentTurnSequences(t *testing.T) {
	baseURL, schema, drop := isolatedSchema(t)
	defer drop()
	db, err := Open(context.Background(), withSearchPath(t, baseURL, schema), PoolConfig{Timeout: 5 * time.Second, MaxConns: 20})
	if err != nil {
		t.Fatal("test store open failed")
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	owner := testOwner()
	conversationID := testUUID(t)
	if _, err := db.pool.Exec(ctx, `INSERT INTO conversations (id, company_id, owner_user_id, owner_role) VALUES ($1,$2,$3,$4)`, conversationID, owner.CompanyID, owner.UserID, owner.Role); err != nil {
		t.Fatal("conversation fixture insert failed")
	}

	const turnCount = 12
	type result struct {
		key    string
		result conversation.OperationResult
		err    error
	}
	results := make(chan result, turnCount)
	for i := 0; i < turnCount; i++ {
		key, err := newUUID()
		if err != nil {
			t.Fatal("test UUID generation failed")
		}
		go func(key string) {
			operation, err := db.Reserve(ctx, conversation.OperationRequest{
				Key: key, Owner: owner, Digest: testDigest, Kind: conversation.KindChat, ConversationID: conversationID,
				Turn: &conversation.TurnInput{Message: "concurrent synthetic turn"}, Deadline: time.Minute,
				PendingResponse: conversation.Response{Status: 504, Body: []byte(`{"error":{"code":"outcome_unknown"}}`)},
			})
			results <- result{key: key, result: operation, err: err}
		}(key)
	}
	keys := make([]string, 0, turnCount)
	for i := 0; i < turnCount; i++ {
		item := <-results
		if item.err != nil || item.result.Disposition != conversation.Reserved {
			t.Fatalf("concurrent turn reservation failed: result=%+v err=%v", item.result, item.err)
		}
		keys = append(keys, item.key)
	}
	var sequence int64
	rows, err := db.pool.Query(ctx, `SELECT sequence FROM chat_turns WHERE conversation_id=$1 ORDER BY sequence`, conversationID)
	if err != nil {
		t.Fatal("concurrent turns could not be read")
	}
	defer rows.Close()
	for expected := int64(1); rows.Next(); expected++ {
		if err := rows.Scan(&sequence); err != nil || sequence != expected {
			t.Fatalf("sequence is not stable and contiguous: got=%d want=%d err=%v", sequence, expected, err)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal("concurrent turn query failed")
	}
	if expected := int64(turnCount + 1); sequence != int64(turnCount) {
		t.Fatalf("stored %d concurrent turns, final sequence=%d", expected-1, sequence)
	}

	for _, tc := range []struct {
		name   string
		owner  conversation.Owner
		digest string
		kind   conversation.Kind
	}{
		{name: "different role owner", owner: conversation.Owner{UserID: owner.UserID, CompanyID: owner.CompanyID, Role: "другая роль"}, digest: testDigest, kind: conversation.KindChat},
		{name: "different body", owner: owner, digest: strings.Repeat("b", 64), kind: conversation.KindChat},
		{name: "different route", owner: owner, digest: testDigest, kind: conversation.KindReanalyze},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := db.Lookup(ctx, keys[0], tc.owner, tc.digest, tc.kind)
			if err != nil || result.Disposition != conversation.Conflict {
				t.Fatalf("global idempotency conflict was not enforced: result=%+v err=%v", result, err)
			}
		})
	}

	createKey, createID := testUUID(t), testUUID(t)
	created, err := db.CreateConversation(ctx, conversation.CreateRequest{
		Key: createKey, Owner: owner, Digest: testDigest, ConversationID: createID,
		PendingResponse: conversation.Response{Status: 504, Body: []byte(`{"error":{"code":"outcome_unknown"}}`)},
	})
	if err != nil || created.Response.Status != 201 {
		t.Fatalf("conversation creation operation failed: result=%+v err=%v", created, err)
	}
	chatConflict, err := db.Lookup(ctx, createKey, owner, testDigest, conversation.KindChat)
	if err != nil || chatConflict.Disposition != conversation.Conflict {
		t.Fatalf("conversation-create key was reusable for chat: result=%+v err=%v", chatConflict, err)
	}
}

func TestPostgresPriorChatHistoryIsBoundedScopedAndBeforeReservation(t *testing.T) {
	baseURL, schema, drop := isolatedSchema(t)
	defer drop()
	db, err := Open(context.Background(), withSearchPath(t, baseURL, schema), PoolConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal("test store open failed")
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	owner := testOwner()
	conversationA, conversationB := testUUID(t), testUUID(t)
	for _, id := range []string{conversationA, conversationB} {
		if _, err := db.pool.Exec(ctx, `INSERT INTO conversations (id, company_id, owner_user_id, owner_role) VALUES ($1,$2,$3,$4)`, id, owner.CompanyID, owner.UserID, owner.Role); err != nil {
			t.Fatalf("conversation fixture insert failed: %v", err)
		}
	}
	reserve := func(conversationID, message string) (string, conversation.OperationResult) {
		t.Helper()
		key := testUUID(t)
		result, err := db.Reserve(ctx, conversation.OperationRequest{
			Key: key, Owner: owner, Digest: testDigest, Kind: conversation.KindChat, ConversationID: conversationID,
			Turn: &conversation.TurnInput{Message: message}, Deadline: time.Minute,
			PendingResponse: conversation.Response{Status: 504, Body: []byte(`{"error":{"code":"outcome_unknown"}}`)},
		})
		if err != nil || result.Disposition != conversation.Reserved {
			t.Fatalf("turn reservation failed: result=%+v err=%v", result, err)
		}
		return key, result
	}
	finalize := func(key string, operation conversation.OperationResult, message string, state conversation.State) {
		t.Helper()
		body, err := json.Marshal(map[string]string{"content": message})
		if err != nil {
			t.Fatal(err)
		}
		if changed, err := db.Finalize(ctx, key, operation.ExecutionToken, conversation.Response{Status: 200, Body: body}, state); err != nil || !changed {
			t.Fatalf("turn finalization failed: changed=%v err=%v", changed, err)
		}
	}

	for sequence := 1; sequence <= 12; sequence++ {
		userMessage := fmt.Sprintf("A-question-%02d", sequence)
		assistantMessage := fmt.Sprintf("A-answer-%02d", sequence)
		if sequence == 12 {
			userMessage += strings.Repeat("я", 4001)
			assistantMessage += strings.Repeat("😀", 4001)
		}
		key, operation := reserve(conversationA, userMessage)
		finalize(key, operation, assistantMessage, conversation.StateSucceeded)
	}
	_, _ = reserve(conversationA, "A-pending")
	unknownKey, unknown := reserve(conversationA, "A-unknown")
	finalize(unknownKey, unknown, "must not enter context", conversation.StateOutcomeUnknown)
	currentKey, _ := reserve(conversationA, "A-current")
	laterKey, later := reserve(conversationA, "A-later")
	finalize(laterKey, later, "must not enter earlier context", conversation.StateSucceeded)

	bKey, bTurn := reserve(conversationB, "B-question")
	finalize(bKey, bTurn, "B-answer", conversation.StateSucceeded)
	bCurrentKey, _ := reserve(conversationB, "B-current")

	pairs, err := db.PriorChatHistory(ctx, conversationA, owner, currentKey, conversation.MaxChatHistoryPairs)
	if err != nil {
		t.Fatalf("reading prior conversation A history failed: %v", err)
	}
	if len(pairs) != conversation.MaxChatHistoryPairs {
		t.Fatalf("conversation A returned %d pairs, want %d", len(pairs), conversation.MaxChatHistoryPairs)
	}
	if pairs[0].UserMessage != "A-question-03" || pairs[0].AssistantMessage != "A-answer-03" || !strings.HasPrefix(pairs[len(pairs)-1].UserMessage, "A-question-12") {
		t.Fatalf("history was not the latest prior pairs in chronological order: first=%+v last=%+v", pairs[0], pairs[len(pairs)-1])
	}
	if strings.Contains(pairs[len(pairs)-1].AssistantMessage, "must not") {
		t.Fatal("a later turn entered the history before the reserved operation")
	}
	if utf8.RuneCountInString(pairs[len(pairs)-1].UserMessage) != 4000 || utf8.RuneCountInString(pairs[len(pairs)-1].AssistantMessage) != 4000 {
		t.Fatalf("stored messages were not truncated to 4000 Unicode characters: user=%d assistant=%d", utf8.RuneCountInString(pairs[len(pairs)-1].UserMessage), utf8.RuneCountInString(pairs[len(pairs)-1].AssistantMessage))
	}
	bPairs, err := db.PriorChatHistory(ctx, conversationB, owner, bCurrentKey, conversation.MaxChatHistoryPairs)
	if err != nil || len(bPairs) != 1 || bPairs[0].UserMessage != "B-question" || bPairs[0].AssistantMessage != "B-answer" {
		t.Fatalf("history crossed conversation boundaries: pairs=%+v err=%v", bPairs, err)
	}
	wrongOwner := owner
	wrongOwner.Role = "other role"
	if unauthorized, err := db.PriorChatHistory(ctx, conversationA, wrongOwner, currentKey, conversation.MaxChatHistoryPairs); err == nil || len(unauthorized) != 0 {
		t.Fatalf("history query accepted the wrong owner tuple: pairs=%+v err=%v", unauthorized, err)
	}
}

func TestPostgresDigestAndChatShareSequenceAndReplayWithoutGap(t *testing.T) {
	baseURL, schema, drop := isolatedSchema(t)
	defer drop()
	db, err := Open(context.Background(), withSearchPath(t, baseURL, schema), PoolConfig{Timeout: 5 * time.Second, MaxConns: 10})
	if err != nil {
		t.Fatal("test store open failed")
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	owner := testOwner()
	firstID := "00000000-0000-4000-8000-000000000100"
	secondID := "00000000-0000-4000-8000-000000000200"
	for _, id := range []string{firstID, secondID} {
		if _, err := db.pool.Exec(ctx, `INSERT INTO conversations (id, company_id, owner_user_id, owner_role, created_at, updated_at)
			VALUES ($1,$2,$3,$4,'2026-11-20T00:00:00Z','2026-11-21T00:00:00Z')`, id, owner.CompanyID, owner.UserID, owner.Role); err != nil {
			t.Fatal("conversation fixture insert failed")
		}
	}
	defaultConversation, err := db.GetOrCreateDefault(ctx, owner)
	if err != nil || defaultConversation.ID != secondID {
		t.Fatalf("default selection did not use stable ID tie-break: conversation=%+v err=%v", defaultConversation, err)
	}
	firstTurnKey := testUUID(t)
	reserveTestTurn(t, db, owner, defaultConversation.ID, firstTurnKey, 30*time.Millisecond)
	messageID := testUUID(t)
	digest := json.RawMessage(`{"messageId":"` + messageID + `","createdAt":"2026-11-28T08:30:00Z","greeting":"saved snapshot","triggers":[],"businessImpact":[],"recommendedActions":[],"futureField":{"preserved":true}}`)
	released, err := db.ReleaseDigest(ctx, conversation.DigestReleaseRequest{MessageID: messageID, Owner: owner, Digest: digest})
	if err != nil || released.ConversationID != defaultConversation.ID || released.Sequence != 2 {
		t.Fatalf("digest was not appended after existing chat history: result=%+v err=%v", released, err)
	}
	replay, err := db.ReleaseDigest(ctx, conversation.DigestReleaseRequest{MessageID: messageID, Owner: owner, Digest: digest})
	if err != nil || replay != released {
		t.Fatalf("identical digest replay changed its stored sequence: first=%+v replay=%+v err=%v", released, replay, err)
	}
	if _, err := db.ReleaseDigest(ctx, conversation.DigestReleaseRequest{MessageID: messageID, Owner: owner, Digest: json.RawMessage(`{"messageId":"` + messageID + `","createdAt":"2026-11-28T08:30:00Z","greeting":"changed","triggers":[],"businessImpact":[],"recommendedActions":[]}`)}); err != conversation.ErrDigestConflict {
		t.Fatalf("mismatched replay did not conflict: err=%v", err)
	}
	time.Sleep(50 * time.Millisecond)
	secondTurnKey := testUUID(t)
	secondTurn := reserveTestTurn(t, db, owner, defaultConversation.ID, secondTurnKey, time.Minute)
	response := conversation.Response{Status: 200, Body: []byte(`{"replyId":"stored"}`)}
	if changed, err := db.Finalize(ctx, secondTurnKey, secondTurn.ExecutionToken, response, conversation.StateSucceeded); err != nil || !changed {
		t.Fatalf("second chat turn finalization failed: changed=%v err=%v", changed, err)
	}
	if secondTurn.ConversationID != defaultConversation.ID {
		t.Fatalf("second chat turn changed conversation: %+v", secondTurn)
	}
	page, err := db.Timeline(ctx, defaultConversation.ID, owner, conversation.TimelineQuery{Direction: conversation.TimelineLatest, Sequence: 0, Limit: 3, MaxBytes: 2 << 20})
	if err != nil || len(page.Items) != 3 || page.Items[0].Sequence != 1 || page.Items[0].Kind != "turn" || page.Items[1].Sequence != 2 || page.Items[1].Kind != "digest" || page.Items[2].Sequence != 3 || page.Items[2].Kind != "turn" {
		t.Fatalf("mixed timeline is not ordered on one sequence: page=%+v err=%v", page, err)
	}
	if page.Items[0].Turn.Status != string(conversation.StateOutcomeUnknown) || len(page.Items[0].Turn.Response) != 0 {
		t.Fatalf("timeline did not recover expired pending turn like history: %+v", page.Items[0].Turn)
	}
	if string(page.Items[1].Digest) != `{"businessImpact": [], "createdAt": "2026-11-28T08:30:00Z", "futureField": {"preserved": true}, "greeting": "saved snapshot", "messageId": "`+messageID+`", "recommendedActions": [], "triggers": []}` {
		var saved map[string]any
		if err := json.Unmarshal(page.Items[1].Digest, &saved); err != nil || saved["futureField"] == nil {
			t.Fatalf("digest snapshot did not preserve all JSON properties: %s err=%v", page.Items[1].Digest, err)
		}
	}
	if page.HasOlder || page.HasMore {
		t.Fatalf("latest mixed page unexpectedly reports another page: %+v", page)
	}
	before, err := db.Timeline(ctx, defaultConversation.ID, owner, conversation.TimelineQuery{Direction: conversation.TimelineBefore, Sequence: 2, Limit: 1, MaxBytes: 2 << 20})
	if err != nil || len(before.Items) != 1 || before.Items[0].Sequence != 1 || before.HasMore {
		t.Fatalf("before timeline cursor did not return the strictly older event: page=%+v err=%v", before, err)
	}
	after, err := db.Timeline(ctx, defaultConversation.ID, owner, conversation.TimelineQuery{Direction: conversation.TimelineAfter, Sequence: 3, Limit: 1, MaxBytes: 2 << 20})
	if err != nil || len(after.Items) != 0 {
		t.Fatalf("empty after page returned events: page=%+v err=%v", after, err)
	}
}

const testDigest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func reserveTestTurn(t *testing.T, db *Postgres, owner conversation.Owner, conversationID, key string, deadline time.Duration) conversation.OperationResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := db.Reserve(ctx, conversation.OperationRequest{
		Key: key, Owner: owner, Digest: testDigest, Kind: conversation.KindChat, ConversationID: conversationID,
		Turn: &conversation.TurnInput{Message: "synthetic question"}, Deadline: deadline,
		PendingResponse: conversation.Response{Status: 504, Body: []byte(`{"error":{"code":"outcome_unknown"}}`)},
	})
	if err != nil || result.Disposition != conversation.Reserved {
		t.Fatalf("reserve failed: result=%+v err=%v", result, err)
	}
	return result
}

func testOwner() conversation.Owner {
	return conversation.Owner{UserID: "00000000-0000-4000-8000-000000000002", CompanyID: "00000000-0000-4000-8000-000000000001", Role: "финансовый директор"}
}

func testUUID(t *testing.T) string {
	t.Helper()
	id, err := newUUID()
	if err != nil {
		t.Fatal("test UUID generation failed")
	}
	return id
}

func isolatedSchema(t *testing.T) (string, string, func()) {
	t.Helper()
	baseURL := os.Getenv("TEST_DATABASE_URL")
	if baseURL == "" {
		t.Skip("TEST_DATABASE_URL is not configured for isolated PostgreSQL integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, baseURL)
	if err != nil {
		t.Fatal("TEST_DATABASE_URL is unavailable")
	}
	nameBytes := make([]byte, 8)
	if _, err := rand.Read(nameBytes); err != nil {
		t.Fatal("could not generate isolated schema name")
	}
	schema := "insight_test_" + hex.EncodeToString(nameBytes)
	if _, err := admin.Exec(ctx, `CREATE SCHEMA `+schema); err != nil {
		_ = admin.Close(context.Background())
		t.Fatal("could not create an isolated test schema")
	}
	drop := func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = admin.Exec(cleanupCtx, `DROP SCHEMA `+schema+` CASCADE`)
		_ = admin.Close(cleanupCtx)
	}
	return baseURL, schema, drop
}

func withSearchPath(t *testing.T, baseURL, schema string) string {
	t.Helper()
	parsed, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal("TEST_DATABASE_URL could not be parsed")
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}
