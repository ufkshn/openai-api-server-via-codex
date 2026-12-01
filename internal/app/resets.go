package app

// Banked rate-limit resets. ChatGPT grants Codex accounts resets now and then
// (OpenAI's "savable rate-limit resets"): spending one starts the account's
// usage windows over. The Codex app and the IDE extension list and spend them
// through two ChatGPT endpoints, which the console reaches the same way, with
// each account's own login:
//
//	GET  /backend-api/wham/rate-limit-reset-credits          {credits: [...], available_count}
//	POST /backend-api/wham/rate-limit-reset-credits/consume  {credit_id, redeem_request_id}
//
// Neither is a documented API, so everything read from them is optional: an
// answer in another shape leaves the account without a reset list rather than
// failing the status. The list is cached per account, because the listing has
// been rate limited ("connector_rate_limit") when asked often.

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	resetCreditsTTL      = 5 * time.Minute
	resetCreditsTimeout  = 8 * time.Second
	resetConsumeTimeout  = 30 * time.Second
	resetCreditsPath     = "/wham/rate-limit-reset-credits"
	resetCreditsConsume  = "/wham/rate-limit-reset-credits/consume"
	resetCreditsMaxBytes = 1 << 20
)

var (
	resetRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	resetCreditIDPattern  = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,200}$`)
)

// resetList is what the console last learned about one account's resets.
type resetList struct {
	fetched time.Time
	ok      bool
	// credits are the ones ChatGPT lists, each with id, status, granted_at,
	// expires_at and title as ChatGPT sent them.
	credits   []map[string]any
	available int
	err       string
}

type resetBook struct {
	mu       sync.Mutex
	lists    map[string]resetList
	spending map[string]bool
	client   *http.Client
	now      func() time.Time
}

func (s *server) resetBook() *resetBook {
	s.resetsOnce.Do(func() {
		if s.resets == nil {
			s.resets = &resetBook{client: &http.Client{}, now: time.Now}
		}
		s.resets.lists = map[string]resetList{}
		s.resets.spending = map[string]bool{}
	})
	return s.resets
}

// whamBase is ChatGPT's backend root: the Codex backend URL without its
// trailing /codex.
func (s *server) whamBase() string {
	return strings.TrimSuffix(strings.TrimRight(s.cfg.BackendURL, "/"), "/codex")
}

func (s *server) whamRequest(method, path string, cred credentials, body any, timeout time.Duration) (*http.Response, []byte, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, s.whamBase()+path, reader)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+cred.AccessToken)
	if cred.AccountID != "" {
		req.Header.Set("ChatGPT-Account-ID", cred.AccountID)
	}
	originator := s.cfg.Originator
	if originator == "" {
		originator = defaultOriginator
	}
	req.Header.Set("originator", originator)
	userAgent := s.cfg.UserAgent
	if userAgent == "" {
		userAgent = defaultUserAgent
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := *s.resetBook().client
	client.Timeout = timeout
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, resetCreditsMaxBytes))
	return resp, raw, err
}

// fetchResets asks ChatGPT for one account's resets.
func (s *server) fetchResets(id string) resetList {
	book := s.resetBook()
	list := resetList{fetched: book.now()}
	cred, err := s.accountPool().credentialsFor(id)
	if err != nil {
		list.err = "not signed in"
		return list
	}
	resp, raw, err := s.whamRequest(http.MethodGet, resetCreditsPath, cred, nil, resetCreditsTimeout)
	if err != nil {
		list.err = "ChatGPT did not answer"
		return list
	}
	if resp.StatusCode != http.StatusOK {
		list.err = fmt.Sprintf("ChatGPT answered %d", resp.StatusCode)
		return list
	}
	var doc struct {
		Credits        []map[string]any `json:"credits"`
		AvailableCount *float64         `json:"available_count"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		list.err = "ChatGPT's answer was not understood"
		return list
	}
	for _, credit := range doc.Credits {
		kept := map[string]any{}
		for _, key := range []string{"id", "status", "granted_at", "expires_at", "title", "reset_type"} {
			if value, ok := credit[key]; ok {
				kept[key] = value
			}
		}
		if _, ok := kept["id"].(string); !ok {
			continue
		}
		list.credits = append(list.credits, kept)
		if kept["status"] == "available" {
			list.available++
		}
	}
	// The count ChatGPT states wins over the one counted from the list.
	if doc.AvailableCount != nil {
		list.available = int(*doc.AvailableCount)
	}
	list.ok = true
	return list
}

// attachResets adds each signed-in account's resets to the status, from the
// cache, asking ChatGPT again for those it has not asked within the TTL. A
// failed ask keeps what was known before and says why.
func (s *server) attachResets(accounts []map[string]any) {
	book := s.resetBook()
	now := book.now()
	var stale []string
	book.mu.Lock()
	for _, entry := range accounts {
		id, _ := entry["id"].(string)
		if entry["signed_in"] != true || id == "" {
			continue
		}
		if list, ok := book.lists[id]; !ok || now.Sub(list.fetched) >= resetCreditsTTL {
			stale = append(stale, id)
		}
	}
	book.mu.Unlock()

	if len(stale) > 0 {
		var wg sync.WaitGroup
		fresh := make([]resetList, len(stale))
		for i, id := range stale {
			wg.Add(1)
			go func(i int, id string) {
				defer wg.Done()
				fresh[i] = s.fetchResets(id)
			}(i, id)
		}
		wg.Wait()
		book.mu.Lock()
		for i, id := range stale {
			list := fresh[i]
			if !list.ok {
				if known, had := book.lists[id]; had && known.ok {
					known.fetched, known.err = list.fetched, list.err
					list = known
				}
			}
			book.lists[id] = list
		}
		book.mu.Unlock()
	}

	book.mu.Lock()
	defer book.mu.Unlock()
	for _, entry := range accounts {
		id, _ := entry["id"].(string)
		list, ok := book.lists[id]
		if !ok || entry["signed_in"] != true {
			continue
		}
		doc := map[string]any{"checked_at": list.fetched.UTC().Format(time.RFC3339)}
		if list.ok {
			credits := list.credits
			if credits == nil {
				credits = []map[string]any{}
			}
			doc["credits"] = credits
			doc["available_count"] = list.available
		}
		if list.err != "" {
			doc["error"] = list.err
		}
		entry["reset_credits"] = doc
	}
}

// resetRedeemID is the redeem_request_id sent for a console request id: the
// same request id always becomes the same UUID, so a retried request is the
// same redemption to ChatGPT rather than a second one.
func resetRedeemID(account, requestID string) string {
	sum := sha256.Sum256([]byte("codex-console-reset\n" + account + "\n" + requestID))
	sum[6] = (sum[6] & 0x0f) | 0x50 // version 5 (name-based, SHA)
	sum[8] = (sum[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

var errResetUnderWay = errors.New("A reset for this account is already under way.")

// uiRedeemReset spends one banked reset of an account. Answers:
//
//	200 {result: reset|not_limited|unavailable, reason, windows_reset, resets_left}
//	409 a reset of this account is under way
//	429 ChatGPT is rate limiting
//	502 {indeterminate: true} when ChatGPT's answer was lost: the reset may
//	    have been spent, so the caller must look before trying again
func (s *server) uiRedeemReset(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Account   string `json:"account"`
		CreditID  string `json:"credit_id"`
		RequestID string `json:"request_id"`
	}
	if !decodeUIBody(w, r, &body) {
		return
	}
	if !resetCreditIDPattern.MatchString(body.CreditID) {
		writeJSON(w, 400, map[string]any{"error": "credit_id is not a reset credit."})
		return
	}
	if !resetRequestIDPattern.MatchString(body.RequestID) {
		writeJSON(w, 400, map[string]any{"error": "request_id must be 1-64 letters, numbers, hyphens or underscores."})
		return
	}
	pool := s.accountPool()
	cred, err := pool.credentialsFor(body.Account)
	if errors.Is(err, errUnknownAccount) {
		writeAccountError(w, err)
		return
	}
	if err != nil {
		writeJSON(w, 409, map[string]any{"error": "The account is not signed in."})
		return
	}
	book := s.resetBook()
	book.mu.Lock()
	if book.spending[body.Account] {
		book.mu.Unlock()
		writeJSON(w, 409, map[string]any{"error": errResetUnderWay.Error()})
		return
	}
	book.spending[body.Account] = true
	book.mu.Unlock()
	defer func() {
		book.mu.Lock()
		delete(book.spending, body.Account)
		delete(book.lists, body.Account) // ask again on the next status
		book.mu.Unlock()
	}()

	redeemID := resetRedeemID(body.Account, body.RequestID)
	resp, raw, err := s.whamRequest(http.MethodPost, resetCreditsConsume, cred,
		map[string]any{"credit_id": body.CreditID, "redeem_request_id": redeemID}, resetConsumeTimeout)
	if err != nil || resp.StatusCode >= 500 {
		status := "no answer"
		if err == nil {
			status = fmt.Sprintf("%d", resp.StatusCode)
		}
		log.Printf("codex.account.reset account=%s credit=%s outcome=unknown status=%s", body.Account, body.CreditID, status)
		writeJSON(w, 502, map[string]any{
			"error":         "ChatGPT did not say whether the reset was spent. Look at the account before trying again.",
			"indeterminate": true,
		})
		return
	}
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	outcome := resetOutcome(resp.StatusCode, doc)
	switch outcome["result"] {
	case "rate_limited":
		writeJSON(w, 429, map[string]any{"error": "ChatGPT is limiting reset requests. Try again in a minute."})
		return
	case "refused":
		writeJSON(w, 502, map[string]any{"error": fmt.Sprintf("ChatGPT refused the reset (%d).", resp.StatusCode)})
		return
	case "reset":
		// The windows Codex last reported are over; the next answer reports
		// the new ones. A usage-limit cooldown ends with them.
		pool.clearUsage(body.Account)
	}
	log.Printf("codex.account.reset account=%s credit=%s outcome=%s", body.Account, body.CreditID, outcome["result"])
	if list := s.fetchResets(body.Account); list.ok {
		outcome["resets_left"] = list.available
	}
	writeJSON(w, 200, outcome)
}

// resetOutcome reads ChatGPT's answer to a consume. 200 with code "reset" (or
// windows reset) spent the credit; ChatGPT's "does not need a reset" refusal
// (usage under its threshold) spent nothing.
func resetOutcome(status int, doc map[string]any) map[string]any {
	code := stringValue(doc["code"])
	message := ""
	if detail := doc["detail"]; detail != nil {
		if text, ok := detail.(string); ok {
			message = text
		} else {
			inner := mapAny(detail)
			message = stringValue(inner["message"])
			if code == "" {
				code = stringValue(inner["code"])
				if code == "" {
					code = stringValue(inner["type"])
				}
			}
		}
	}
	if message == "" {
		message = stringValue(doc["message"])
	}
	windows, _ := numberValue(doc["windows_reset"])
	outcome := map[string]any{"result": "unavailable", "reason": nil, "windows_reset": int(windows)}
	reason := code
	if reason == "" {
		reason = message
	}
	if reason != "" {
		outcome["reason"] = reason
	}
	switch {
	case status == http.StatusTooManyRequests:
		outcome["result"] = "rate_limited"
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		outcome["result"] = "refused"
	case status/100 == 2 && (code == "reset" || windows > 0):
		outcome["result"] = "reset"
	case strings.Contains(strings.ToLower(message+" "+code), "not need"):
		outcome["result"] = "not_limited"
	}
	return outcome
}

// credentialsFor is the login of one account, for the console's own calls.
func (p *accountPool) credentialsFor(id string) (credentials, error) {
	p.mu.Lock()
	p.rescanLocked()
	acct := p.accounts[id]
	p.mu.Unlock()
	if acct == nil {
		return credentials{}, errUnknownAccount
	}
	return acct.auth.borrow()
}

// clearUsage forgets an account's reported windows and any cooldown, after a
// reset started its windows over.
func (p *accountPool) clearUsage(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if acct := p.accounts[id]; acct != nil {
		acct.usage = accountUsage{}
		acct.coolUntil, acct.coolReason, acct.coolStamp = time.Time{}, "", ""
	}
}
