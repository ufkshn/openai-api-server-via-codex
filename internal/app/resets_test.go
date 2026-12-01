package app

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// fakeWham is ChatGPT's reset endpoints for the accounts of a poolFixture,
// told apart by their "tok-<id>" access tokens.
type fakeWham struct {
	mu       sync.Mutex
	credits  map[string][]map[string]any
	lists    int
	consumes []map[string]any
	callers  []string
	// answer is what a consume gets: status and body. Zero means a reset.
	status int
	body   string
}

func (f *fakeWham) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	caller := callerOf(r)
	f.callers = append(f.callers, caller+" "+r.Header.Get("ChatGPT-Account-ID")+" "+r.Method+" "+r.URL.Path)
	switch r.URL.Path {
	case "/backend-api/wham/rate-limit-reset-credits":
		f.lists++
		credits := f.credits[caller]
		available := 0
		for _, c := range credits {
			if c["status"] == "available" {
				available++
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"credits": credits, "available_count": available})
	case "/backend-api/wham/rate-limit-reset-credits/consume":
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.consumes = append(f.consumes, body)
		if f.status != 0 {
			w.WriteHeader(f.status)
			_, _ = io.WriteString(w, f.body)
			return
		}
		for _, c := range f.credits[caller] {
			if c["id"] == body["credit_id"] {
				c["status"] = "redeemed"
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "reset", "windows_reset": 2,
			"credit": map[string]any{"id": body["credit_id"], "redeemed_at": "2026-12-01T10:00:00Z"}})
	default:
		http.NotFound(w, r)
	}
}

func newResetsFixture(t *testing.T) (*server, *http.Cookie, *fakeWham, *poolFixture) {
	t.Helper()
	pool := newPoolFixture(t, defaultAccountID, "b")
	wham := &fakeWham{credits: map[string][]map[string]any{
		defaultAccountID: {
			{"id": "RateLimitResetCredit_a1", "status": "available", "granted_at": "2026-11-24T09:00:00Z",
				"expires_at": "2026-12-24T09:00:00Z", "title": "One free rate limit reset", "reset_type": "codex_rate_limits",
				"internal": "not passed on"},
			{"id": "RateLimitResetCredit_a0", "status": "redeemed", "granted_at": "2026-10-01T09:00:00Z"},
		},
	}}
	upstream := httptest.NewServer(http.HandlerFunc(wham.serve))
	t.Cleanup(upstream.Close)
	s, _ := newUITestServer(t, "secret")
	s.cfg.AuthJSON = pool.authJSON()
	s.cfg.BackendURL = upstream.URL + "/backend-api/codex"
	session := uiRequest(s, http.MethodPost, "/ui/api/login", `{"key":"secret"}`, nil).Result().Cookies()[0]
	return s, session, wham, pool
}

func statusAccounts(t *testing.T, s *server, session *http.Cookie) map[string]map[string]any {
	t.Helper()
	rec := uiRequest(s, http.MethodGet, "/ui/api/status", "", session)
	var status struct {
		Accounts []map[string]any `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	byID := map[string]map[string]any{}
	for _, acct := range status.Accounts {
		byID[acct["id"].(string)] = acct
	}
	return byID
}

func TestUIStatusListsEachAccountsBankedResetsAndCachesThem(t *testing.T) {
	s, session, wham, _ := newResetsFixture(t)
	accounts := statusAccounts(t, s, session)
	resets := accounts[defaultAccountID]["reset_credits"].(map[string]any)
	if resets["available_count"] != float64(1) {
		t.Fatalf("default resets = %#v", resets)
	}
	credits := resets["credits"].([]any)
	first := credits[0].(map[string]any)
	if len(credits) != 2 || first["id"] != "RateLimitResetCredit_a1" || first["expires_at"] != "2026-12-24T09:00:00Z" ||
		first["internal"] != nil {
		t.Fatalf("credits = %#v", credits)
	}
	other := accounts["b"]["reset_credits"].(map[string]any)
	if other["available_count"] != float64(0) || len(other["credits"].([]any)) != 0 {
		t.Fatalf("b resets = %#v", other)
	}
	// Each account asks with its own login.
	wham.mu.Lock()
	callers := strings.Join(wham.callers, "\n")
	wham.mu.Unlock()
	if !strings.Contains(callers, "default acct-default GET") || !strings.Contains(callers, "b acct-b GET") {
		t.Fatalf("callers = %s", callers)
	}

	statusAccounts(t, s, session)
	if wham.lists != 2 {
		t.Fatalf("a second status within the TTL asked ChatGPT again: %d lists", wham.lists)
	}
}

func TestUIStatusSaysWhyResetsAreMissing(t *testing.T) {
	s, session, _, _ := newResetsFixture(t)
	s.cfg.BackendURL = "http://127.0.0.1:1/backend-api/codex"
	resets := statusAccounts(t, s, session)[defaultAccountID]["reset_credits"].(map[string]any)
	if resets["error"] != "ChatGPT did not answer" || resets["credits"] != nil {
		t.Fatalf("resets = %#v", resets)
	}
}

func TestUIRedeemResetSpendsOneWithAStableRedeemID(t *testing.T) {
	s, session, wham, _ := newResetsFixture(t)
	pool := s.accountPool()
	pool.mu.Lock()
	pool.accounts[defaultAccountID].usage = accountUsage{HasSecondary: true, SecondaryPercent: 100}
	pool.mu.Unlock()
	statusAccounts(t, s, session)

	body := `{"account":"default","credit_id":"RateLimitResetCredit_a1","request_id":"auto-1"}`
	rec := uiRequest(s, http.MethodPost, "/ui/api/accounts/reset", body, session)
	if rec.Code != 200 {
		t.Fatalf("reset = %d %s", rec.Code, rec.Body.String())
	}
	var outcome map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &outcome)
	if outcome["result"] != "reset" || outcome["windows_reset"] != float64(2) || outcome["resets_left"] != float64(0) {
		t.Fatalf("outcome = %#v", outcome)
	}
	sent := wham.consumes[0]
	uuid := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-5[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	if sent["credit_id"] != "RateLimitResetCredit_a1" || !uuid.MatchString(sent["redeem_request_id"].(string)) {
		t.Fatalf("consume body = %#v", sent)
	}
	if resetRedeemID("default", "auto-1") != sent["redeem_request_id"] || resetRedeemID("default", "auto-2") == sent["redeem_request_id"] {
		t.Fatal("the redeem id is not stable per request id")
	}
	pool.mu.Lock()
	usage := pool.accounts[defaultAccountID].usage
	pool.mu.Unlock()
	if usage.HasSecondary {
		t.Fatalf("usage after a reset = %#v", usage)
	}
	// The cache was dropped: the next status shows what is left.
	if statusAccounts(t, s, session)[defaultAccountID]["reset_credits"].(map[string]any)["available_count"] != float64(0) {
		t.Fatal("status still shows the spent reset")
	}
}

func TestUIRedeemResetSaysWhatChatGPTDid(t *testing.T) {
	s, session, wham, _ := newResetsFixture(t)
	reset := func(body string) (int, map[string]any) {
		rec := uiRequest(s, http.MethodPost, "/ui/api/accounts/reset", body, session)
		var doc map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &doc)
		return rec.Code, doc
	}
	good := `{"account":"default","credit_id":"RateLimitResetCredit_a1","request_id":"r1"}`

	wham.status, wham.body = 400, `{"detail":{"code":"reset_not_needed","message":"Your usage does not need a reset right now"}}`
	if code, doc := reset(good); code != 200 || doc["result"] != "not_limited" || doc["reason"] != "reset_not_needed" {
		t.Fatalf("not needed = %d %#v", code, doc)
	}
	wham.status, wham.body = 503, `upstream`
	if code, doc := reset(good); code != 502 || doc["indeterminate"] != true {
		t.Fatalf("lost = %d %#v", code, doc)
	}
	wham.status, wham.body = 429, `{"detail":{"type":"connector_rate_limit"}}`
	if code, _ := reset(good); code != 429 {
		t.Fatalf("limited = %d", code)
	}
	wham.status, wham.body = 403, `{}`
	if code, _ := reset(good); code != 502 {
		t.Fatalf("refused = %d", code)
	}
	calls := len(wham.consumes)
	if code, _ := reset(`{"account":"default","credit_id":"RateLimitResetCredit_a1","request_id":"no spaces"}`); code != 400 {
		t.Fatalf("bad request id = %d", code)
	}
	if code, _ := reset(`{"account":"default","credit_id":"","request_id":"r1"}`); code != 400 {
		t.Fatalf("no credit = %d", code)
	}
	if code, _ := reset(`{"account":"nope","credit_id":"RateLimitResetCredit_a1","request_id":"r1"}`); code != 404 {
		t.Fatalf("unknown account = %d", code)
	}
	book := s.resetBook()
	book.mu.Lock()
	book.spending[defaultAccountID] = true
	book.mu.Unlock()
	if code, _ := reset(good); code != 409 {
		t.Fatalf("second at once = %d", code)
	}
	if len(wham.consumes) != calls {
		t.Fatalf("refused requests reached ChatGPT: %d", len(wham.consumes)-calls)
	}
}
