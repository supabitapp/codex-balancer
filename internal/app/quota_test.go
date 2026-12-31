package app

import (
	"encoding/base64"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func quotaRequest(handler http.Handler, method, key string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "/v1/quota", nil)
	if key != "" {
		request.Header.Set("Authorization", "Bearer "+key)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestQuotaClientKey(t *testing.T) {
	srv := newTestServer(t, nil)
	store := srv.pool.store
	key := storedAPIKey{Name: "usage", Secret: "fixture-client-key", CreatedAt: time.Now()}
	if err := store.addAPIKey(key); err != nil {
		t.Fatal(err)
	}
	srv.lookupAPIKey = store.apiKeyName
	handler := srv.routes()
	for _, secret := range []string{"", "invalid"} {
		if got := quotaRequest(handler, http.MethodGet, secret); got.Code != http.StatusUnauthorized || strings.Contains(got.Body.String(), "accounts") {
			t.Fatalf("unauthorized response = %d %s", got.Code, got.Body)
		}
	}
	if got := quotaRequest(handler, http.MethodPost, key.Secret); got.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d", got.Code)
	}
	got := quotaRequest(handler, http.MethodGet, key.Secret)
	if got.Code != http.StatusOK || strings.TrimSpace(got.Body.String()) != `{"version":1,"accounts":[]}` {
		t.Fatalf("empty pool = %d %s", got.Code, got.Body)
	}
	if revoked, err := store.revokeAPIKey(key.Name, time.Now()); err != nil || !revoked {
		t.Fatalf("revoke = %t, %v", revoked, err)
	}
	if got := quotaRequest(handler, http.MethodGet, key.Secret); got.Code != http.StatusUnauthorized {
		t.Fatalf("revoked key status = %d", got.Code)
	}
}

func TestQuotaReturnsOnlyRedactedCachedWindows(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(2 * time.Hour)
	paid := testAccountWithPlan("private-paid", 0, "private-plan")
	paid.Paused = true
	paid.primary = window{seenAt: now, minutes: 300, resetsAt: reset}
	paid.secondary = window{seenAt: now, usedPercent: 73.25}
	paid.credits = &creditsPayload{Balance: "private-balance"}
	adoptTestResetCredit(paid, reset)
	managed := testAccountWithPlan("private-managed", 98, "business")
	managed.primary = window{}
	managed.secondary.resetsAt = now.Add(-time.Minute)
	managed.spendControl = &spendControlPayload{IndividualLimit: &spendControlLimit{
		Source: "private-source", Limit: "private-cap", RemainingPercent: new(64.5), ResetAt: reset.Unix(),
	}}
	srv := &server{
		pool:         &Pool{accounts: []*Account{paid, managed}},
		lookupAPIKey: func(key string) (string, bool, error) { return "private-client", key == "private-key", nil },
		client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			t.Fatalf("quota read called upstream %s", r.URL)
			return nil, nil
		})},
	}
	handler := srv.routes()
	type accountJSON struct {
		ID      string           `json:"id"`
		Label   string           `json:"label"`
		Windows []map[string]any `json:"windows"`
	}
	read := func() []accountJSON {
		t.Helper()
		got := quotaRequest(handler, http.MethodGet, "private-key")
		if got.Code != http.StatusOK || got.Header().Get("Content-Type") != "application/json" || got.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("response = %d %v", got.Code, got.Header())
		}
		for _, secret := range []string{"private-", "example.com", paid.IDToken, managed.IDToken, "providerInstanceId"} {
			if strings.Contains(got.Body.String(), secret) {
				t.Fatalf("unexpected account data in %s", got.Body)
			}
		}
		var out struct {
			Version  int           `json:"version"`
			Accounts []accountJSON `json:"accounts"`
		}
		decoder := json.NewDecoder(got.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&out); err != nil || out.Version != 1 || len(out.Accounts) != 2 {
			t.Fatalf("quota = %+v, error = %v", out, err)
		}
		return out.Accounts
	}
	accounts := read()
	a, b := accounts[0], accounts[1]
	if a.ID == "" || b.ID == "" || a.ID == b.ID || a.Label != "p***d@***.com·"+a.ID[:6] || b.Label != "p***d@***.com·"+b.ID[:6] {
		t.Fatalf("indistinguishable accounts = %+v", accounts)
	}
	want := []map[string]any{
		{"id": "five_hour", "kind": "session", "label": "5h", "usedPercent": 0.0, "resetsAt": reset.Format(time.RFC3339)},
		{"id": "seven_day", "kind": "weekly", "label": "Weekly", "usedPercent": 73.25},
	}
	if !reflect.DeepEqual(a.Windows, want) {
		t.Fatalf("paid windows = %+v", a.Windows)
	}
	want = []map[string]any{
		{"id": "individual", "kind": "monthly", "label": "Monthly credit limit", "usedPercent": 35.5, "resetsAt": reset.Format(time.RFC3339)},
	}
	if !reflect.DeepEqual(b.Windows, want) {
		t.Fatalf("workspace windows = %+v", b.Windows)
	}
	paid.observe(http.Header{
		"X-Codex-Primary-Used-Percent": {"15"},
		"X-Codex-Primary-Reset-At":     {"0"},
	})
	srv.pool.accounts = []*Account{managed, paid}
	updated := read()[1]
	if updated.ID != a.ID || updated.Label != a.Label {
		t.Fatalf("identity changed after reordering = %+v", updated)
	}
	if len(updated.Windows) != 2 || updated.Windows[0]["usedPercent"] != 15.0 || updated.Windows[0]["resetsAt"] != nil {
		t.Fatalf("fresh usage with unknown reset = %+v", updated.Windows)
	}
}

func readQuotaWindows(t *testing.T, account *Account) []quotaWindow {
	t.Helper()
	srv := &server{pool: &Pool{accounts: []*Account{account}}}
	got := quotaRequest(srv.routes(), http.MethodGet, "")
	var out quotaResponse
	if err := json.Unmarshal(got.Body.Bytes(), &out); err != nil || len(out.Accounts) != 1 || out.Accounts[0].Windows == nil {
		t.Fatalf("quota = %s, error = %v", got.Body, err)
	}
	return out.Accounts[0].Windows
}

func TestQuotaWeeklyPrimary(t *testing.T) {
	now := time.Now()
	account := testAccountWithPlan("fixture", 0, "promax")
	account.primary = window{seenAt: now, minutes: weekMinutes, usedPercent: 86, resetsAt: now.Add(5 * 24 * time.Hour)}
	for _, minutes := range []int{0, weekMinutes} {
		account.secondary = window{seenAt: now, minutes: minutes}
		got := readQuotaWindows(t, account)
		if len(got) != 1 || got[0].ID != "seven_day" || got[0].UsedPercent != 86 || !got[0].ResetsAt.Equal(account.primary.resetsAt) {
			t.Fatalf("weekly primary with empty secondary (%d minutes) = %+v", minutes, got)
		}
	}
	account.primary, account.secondary = account.secondary, account.primary
	if got := readQuotaWindows(t, account); len(got) != 1 || got[0].UsedPercent != 86 {
		t.Fatalf("weekly secondary with an undated primary = %+v", got)
	}
	account.primary = account.secondary
	account.secondary = window{seenAt: now, minutes: fiveHourMinutes}
	got := readQuotaWindows(t, account)
	if len(got) != 2 || got[1].ID != "five_hour" || got[1].UsedPercent != 0 {
		t.Fatalf("reversed windows with unused five-hour allowance = %+v", got)
	}
}

func TestQuotaWindowDurations(t *testing.T) {
	for _, tc := range []struct {
		plan                       string
		primary, secondary         int
		wantPrimary, wantSecondary string
	}{
		{"pro", 0, 0, "session", "weekly"},
		{"free", 0, 0, "monthly", "weekly"},
		{" GO ", 0, 0, "monthly", "weekly"},
		{"free", 10080, 300, "weekly", "session"},
		{"plus", 300, 43200, "session", "monthly"},
	} {
		account := testAccountWithPlan("fixture", 10, tc.plan)
		account.primary.minutes, account.secondary.minutes = tc.primary, tc.secondary
		got := readQuotaWindows(t, account)
		if len(got) != 2 || got[0].Kind != tc.wantPrimary || got[1].Kind != tc.wantSecondary {
			t.Errorf("%+v produced %+v", tc, got)
		}
	}
}

func TestQuotaUnknownExpiredAndOutOfRange(t *testing.T) {
	now := time.Now()
	account := testAccount("fixture", 100)
	account.primary = window{}
	account.secondary.resetsAt = now
	account.spendControl = &spendControlPayload{Reached: true, IndividualLimit: &spendControlLimit{}}
	if got := readQuotaWindows(t, account); len(got) != 0 {
		t.Fatalf("unknown and expired windows = %#v, want []", got)
	}
	account.observe(http.Header{"X-Codex-Primary-Used-Percent": {"NaN"}, "X-Codex-Secondary-Used-Percent": {"+Inf"}})
	account.spendControl.IndividualLimit = &spendControlLimit{UsedPercent: new(75.0), ResetAt: now.Add(-time.Minute).Unix()}
	if got := readQuotaWindows(t, account); len(got) != 0 {
		t.Fatalf("non-finite and expired readings = %+v", got)
	}
	account.primary.usedPercent, account.secondary.usedPercent = -1, 105
	account.primary.resetsAt = time.Unix(math.MaxInt64, 0)
	account.spendControl.IndividualLimit = &spendControlLimit{UsedPercent: new(0.0)}
	got := readQuotaWindows(t, account)
	if len(got) != 3 || got[0].UsedPercent != 0 || !got[0].ResetsAt.IsZero() || got[1].UsedPercent != 100 || got[2].UsedPercent != 0 {
		t.Fatalf("bounded windows = %+v", got)
	}
}

func TestQuotaAccountLabels(t *testing.T) {
	known := testAccount("alex", 0)
	unknown := testAccount("unknown", 0)
	unknown.IDToken = "x." + base64.RawURLEncoding.EncodeToString([]byte(`{"https://api.openai.com/auth":{"chatgpt_account_id":"unknown"}}`)) + ".x"
	malformed := testAccount("malformed", 0)
	malformed.IDToken = "x." + base64.RawURLEncoding.EncodeToString([]byte(`{"email":"invalid","https://api.openai.com/auth":{"chatgpt_account_id":"malformed"}}`)) + ".x"
	s := newTestServer(t, []*Account{known, unknown, malformed})
	w := quotaRequest(s.routes(), http.MethodGet, "")
	var out quotaResponse
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out.Accounts) != 3 {
		t.Fatalf("quota = %s, error = %v", w.Body, err)
	}
	if got := out.Accounts[0].Label; got != "a***x@***.com" {
		t.Fatalf("masked label = %q", got)
	}
	for _, entry := range out.Accounts[1:] {
		if entry.Label != "Codex "+entry.ID[:10] {
			t.Fatalf("fallback label = %q", entry.Label)
		}
	}
}
