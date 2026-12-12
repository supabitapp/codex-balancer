package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

type resetTestAPI struct {
	mu         sync.Mutex
	credits    map[string][]resetCredit
	redeemedAt map[string]time.Time
	consumed   []string
}

func resetTestHandler(t *testing.T, accounts ...*Account) (*resetTestAPI, http.HandlerFunc) {
	t.Helper()
	api := &resetTestAPI{
		credits:    map[string][]resetCredit{},
		redeemedAt: map[string]time.Time{},
	}
	for _, account := range accounts {
		_, credits, _ := account.bankedResets()
		api.credits[account.id()] = credits
	}
	return api, func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		defer api.mu.Unlock()
		id := r.Header.Get("chatgpt-account-id")
		switch r.Method + " " + r.URL.Path {
		case "GET /rate-limit-reset-credits":
			json.NewEncoder(w).Encode(resetCreditsPayload{AvailableCount: int64(len(api.credits[id])), Credits: api.credits[id]})
		case "POST /rate-limit-reset-credits/consume":
			var request consumeResetCreditRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			if request.CreditID == "" || request.RedeemRequestID != request.CreditID {
				t.Errorf("consume request = %+v", request)
			}
			api.consumed = append(api.consumed, request.CreditID)
			api.redeemedAt[id] = time.Now()
			api.credits[id] = slices.DeleteFunc(api.credits[id], func(c resetCredit) bool { return c.ID == request.CreditID })
			json.NewEncoder(w).Encode(consumeResetCreditResponse{Code: "reset", WindowsReset: 2})
		case "GET /usage":
			used := 100.0
			if at, ok := api.redeemedAt[id]; ok && time.Since(at) >= 3*time.Second {
				used = 0
			}
			json.NewEncoder(w).Encode(map[string]any{
				"rate_limit": map[string]any{
					"limit_reached":    used == 100,
					"primary_window":   map[string]any{"used_percent": used, "limit_window_seconds": 18000},
					"secondary_window": map[string]any{"used_percent": used, "limit_window_seconds": 604800},
				},
				"rate_limit_reset_credits": map[string]any{"available_count": len(api.credits[id])},
			})
		default:
			t.Errorf("unexpected reset API request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}
}

func newResetTestAPI(t *testing.T, accounts ...*Account) *resetTestAPI {
	t.Helper()
	api, handler := resetTestHandler(t, accounts...)
	upstream := httptest.NewServer(handler)
	previous := accountAPIBaseURL
	accountAPIBaseURL = upstream.URL
	t.Cleanup(func() {
		upstream.Close()
		accountAPIBaseURL = previous
	})
	return api
}

func (api *resetTestAPI) assertConsumed(t *testing.T, want ...string) {
	t.Helper()
	api.mu.Lock()
	defer api.mu.Unlock()
	if !reflect.DeepEqual(api.consumed, want) {
		t.Fatalf("consumed = %v, want %v", api.consumed, want)
	}
}

func testSpentAccountWithReset(id string, expiresAt time.Time) *Account {
	account := testAccount(id, 100)
	account.markSpent()
	adoptTestResetCredit(account, expiresAt)
	return account
}

func resetRecoveryServer(accounts ...*Account) *server {
	return &server{
		pool:   &Pool{accounts: accounts},
		client: http.DefaultClient,
		stats:  newStatsWithPrices(priceSnapshot{}),
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestNextResetCreditOrdersUndatedCreditsLast(t *testing.T) {
	now := time.Now()
	later := now.Add(72 * time.Hour)
	credits := []resetCredit{
		{ID: "undated", ResetType: "codex_rate_limits", Status: "available"},
		{ID: "dated", ResetType: "codex_rate_limits", Status: "available", ExpiresAt: &later},
	}
	if credit, ok := nextResetCredit(credits, now, 0); !ok || credit.ID != "dated" {
		t.Fatalf("credit = %q, %v, want dated", credit.ID, ok)
	}
	if credit, ok := nextResetCredit(credits[:1], now, 0); !ok || credit.ID != "undated" {
		t.Fatalf("credit = %q, %v, want undated", credit.ID, ok)
	}
	if credit, ok := expiringResetCredit(credits, now); ok {
		t.Fatalf("priority credit = %q, want none", credit.ID)
	}
}

func resetWatchServer(t *testing.T, accounts ...*Account) (*server, *resetTestAPI) {
	t.Helper()
	api, handler := resetTestHandler(t, accounts...)
	s := newTestServer(t, accounts)
	s.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		r = r.Clone(r.Context())
		r.URL.Path = strings.TrimPrefix(r.URL.String(), accountAPIBaseURL)
		handler(w, r)
		return w.Result(), nil
	})}
	return s, api
}

func TestAutomaticResetIgnoresStaleUsageAcrossFiveMinuteDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		expires := start.Add(8*time.Minute + 15*time.Second)
		account := testSpentAccountWithReset("account", expires)
		s, api := resetWatchServer(t, account)
		transport := s.client.Transport
		s.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp, err := transport.RoundTrip(r)
			if strings.HasSuffix(r.URL.Path, "/usage") && time.Since(start) == 2*time.Minute {
				time.Sleep(80 * time.Second)
			}
			return resp, err
		})
		s.startUsagePolling(ctx, 10*time.Minute)
		time.Sleep(3*time.Minute + 30*time.Second)
		synctest.Wait()
		api.assertConsumed(t, "credit-account")
		if got, want := api.redeemedAt[account.id()], expires.Add(-5*time.Minute); !got.Equal(want) {
			t.Fatalf("redeemed at %s, want %s", got, want)
		}
		if count, _, known := account.bankedResets(); !known || count != 0 || account.routingCandidate().pressure != 0 {
			t.Fatal("account quota and banked credits did not refresh after redemption")
		}
	})
}

func TestAutomaticResetRechecksExpiringCreditsOnStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		soon := time.Now().Add(time.Minute)
		later := time.Now().Add(time.Hour)
		due := testSpentAccountWithReset("due", soon)
		stale := testSpentAccountWithReset("stale", soon)
		paused := testSpentAccountWithReset("paused", soon)
		paused.Paused = true
		signedOut := testSpentAccountWithReset("signed-out", soon)
		signedOut.Reauth = "reauth required"
		s, api := resetWatchServer(t, paused, signedOut, stale, due)
		api.credits["stale"] = []resetCredit{{ID: "later", ResetType: "codex_rate_limits", Status: "available", ExpiresAt: &later}}
		s.startUsagePolling(ctx, 10*time.Minute)
		synctest.Wait()
		api.assertConsumed(t, "credit-due")
	})
}

func TestAutomaticResetOnCreditDiscoveryDuringSlowPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		account := testAccount("account", 30)
		slow := testAccount("slow", 10)
		slow.adoptResetCredits(start, 0, nil)
		s, api := resetWatchServer(t, account, slow)
		transport := s.client.Transport
		s.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("chatgpt-account-id") == "slow" && time.Since(start) > 0 {
				time.Sleep(40 * time.Second)
			}
			return transport.RoundTrip(r)
		})
		expires := start.Add(6 * time.Minute)
		s.startUsagePolling(ctx, 10*time.Minute)
		api.mu.Lock()
		api.credits["account"] = []resetCredit{{ID: "new", ResetType: "codex_rate_limits", Status: "available", ExpiresAt: &expires}}
		api.mu.Unlock()
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		api.assertConsumed(t, "new")
		if got := api.redeemedAt["account"]; !got.Equal(start.Add(2 * time.Minute)) {
			t.Fatalf("redeemed after %s, want redemption on discovery at 2m", got.Sub(start))
		}
	})
}

func TestAutomaticResetOnOutOfBandCreditRefresh(t *testing.T) {
	for _, interval := range []time.Duration{0, 10 * time.Minute} {
		t.Run(interval.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				account := testAccount("account", 30)
				s, api := resetWatchServer(t, account)
				s.startUsagePolling(ctx, interval)
				time.Sleep(30 * time.Second)
				expires := time.Now().Add(time.Minute)
				api.mu.Lock()
				api.credits["account"] = []resetCredit{
					{ID: "undated", ResetType: "codex_rate_limits", Status: "available"},
					{ID: "new", ResetType: "codex_rate_limits", Status: "available", ExpiresAt: &expires},
				}
				api.mu.Unlock()
				if err := s.pollResetCredits(ctx, account); err != nil {
					t.Fatal(err)
				}
				time.Sleep(4 * time.Second)
				synctest.Wait()
				if interval == 0 {
					api.assertConsumed(t)
				} else {
					api.assertConsumed(t, "new")
				}
			})
		})
	}
}

func TestAutomaticResetWaitsFiveMinutesAfterManualRedemption(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		account := testSpentAccountWithReset("account", start.Add(6*time.Minute))
		s, api := resetWatchServer(t, account)
		api.credits["account"] = append(api.credits["account"], resetCredit{ID: "manual", ResetType: "codex_rate_limits", Status: "available"})
		s.startUsagePolling(ctx, 10*time.Minute)
		time.Sleep(30 * time.Second)
		if _, err := s.redeemManualReset(ctx, account, "manual"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(6 * time.Minute)
		synctest.Wait()
		api.assertConsumed(t, "manual", "credit-account")
		if elapsed := api.redeemedAt["account"].Sub(start); elapsed != 5*time.Minute+30*time.Second {
			t.Fatalf("automatic redemption after %s, want 5m30s", elapsed)
		}
	})
}

func TestFailedAutomaticResetLeavesManualRedemptionAvailable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		account := testSpentAccountWithReset("account", time.Now().Add(5*time.Minute))
		s, api := resetWatchServer(t, account)
		transport := s.client.Transport
		attempts := 0
		s.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost {
				attempts++
				if attempts == 1 {
					return nil, context.DeadlineExceeded
				}
			}
			return transport.RoundTrip(r)
		})
		s.startUsagePolling(ctx, time.Minute)
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if attempts != 1 {
			t.Fatalf("automatic attempts after an uncertain response = %d, want 1", attempts)
		}
		result, err := s.redeemManualReset(ctx, account, "credit-account")
		if err != nil || result.Code != "reset" {
			t.Fatalf("manual redemption = %+v, %v", result, err)
		}
		api.assertConsumed(t, "credit-account")
	})
}

func TestAutomaticResetOnlyOncePerAccountAcrossPollsAndRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := testSpentAccountWithReset("account", time.Now().Add(5*time.Minute))
		_, credits, _ := account.bankedResets()
		second := credits[0]
		second.ID = "second"
		account.adoptResetCredits(time.Now(), 2, append(credits, second))
		s, api := resetWatchServer(t, account)
		ctx, cancel := context.WithCancel(t.Context())
		s.startUsagePolling(ctx, time.Minute)
		time.Sleep(90 * time.Second)
		cancel()
		synctest.Wait()
		api.assertConsumed(t, "credit-account")

		store, err := openStateStore(s.pool.store.path)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		restarted := resetRecoveryServer()
		restarted.pool, err = loadPool(store)
		if err != nil {
			t.Fatal(err)
		}
		restarted.client = s.client
		ctx, cancel = context.WithCancel(t.Context())
		defer cancel()
		restarted.startUsagePolling(ctx, time.Minute)
		time.Sleep(4 * time.Minute)
		synctest.Wait()
		api.assertConsumed(t, "credit-account")
	})
}

func TestUsagePollingPreservesResetsWhenPoolIsExhausted(t *testing.T) {
	for _, force := range []bool{true, false} {
		name := "scheduled"
		if force {
			name = "full"
		}
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			later := testSpentAccountWithReset("later", now.Add(7*24*time.Hour))
			soon := testSpentAccountWithReset("soon", now.Add(time.Hour))
			api := newResetTestAPI(t, later, soon)
			s := resetRecoveryServer(later, soon)
			if force {
				s.pollAccountData(context.Background(), 0)
			} else {
				s.pollAccountData(context.Background(), time.Minute)
			}
			api.assertConsumed(t)
			if got := s.pool.route(nil, nil).account; got != nil {
				t.Fatalf("route after polling = %v, want none", got)
			}
		})
	}
}

func TestHTTPPreservesResetsWhenPoolIsExhausted(t *testing.T) {
	account := testSpentAccountWithReset("account", time.Now().Add(time.Hour))
	api := newResetTestAPI(t, account)
	s := resetRecoveryServer(account)
	router, err := newResponseAccountRouter(s, httptest.NewRequest(http.MethodPost, "/v1/responses", nil), websocketRoute{}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	selected, err := router.selectHTTPAccount(websocketEnvelope{})
	if selected != nil || !errors.Is(err, errNoAccountAvailable) {
		t.Fatalf("selected = %v, error = %v, want no account available", selected, err)
	}
	api.assertConsumed(t)
}

func TestWebSocketPreservesResetsWhenPoolIsExhausted(t *testing.T) {
	account := testSpentAccountWithReset("account", time.Now().Add(time.Hour))
	api := newResetTestAPI(t, account)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("exhausted pool must not dial upstream")
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer upstream.Close()
	s := resetRecoveryServer(account)
	s.upstream = upstream.URL
	dialer, err := newResponsesWebSocketDialer(s, httptest.NewRequest(http.MethodGet, "/v1/responses", nil), websocketRoute{}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	dial, response, err := dialer.dial()
	if dial != nil || response != nil || !errors.Is(err, errNoAccountAvailable) {
		t.Fatalf("dial = %v, response = %v, error = %v, want no account available", dial, response, err)
	}
	api.assertConsumed(t)
}

func TestWebSocketUsageLimitPreservesResets(t *testing.T) {
	for _, healthyFallback := range []bool{false, true} {
		name := "exhausted pool"
		if healthyFallback {
			name = "healthy fallback"
		}
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			spent := testSpentAccountWithReset("spent", now.Add(30*time.Minute))
			limited := testSpentAccountWithReset("limited", now.Add(2*time.Hour))
			limited.spent = false
			limited.RoutingMode = routingModePriority
			accounts := []*Account{spent, limited}
			var healthy *Account
			if healthyFallback {
				healthy = testAccount("healthy", 20)
				accounts = append(accounts, healthy)
			}
			api := newResetTestAPI(t, accounts...)
			var requestedMu sync.Mutex
			var requested []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id := r.Header.Get("chatgpt-account-id")
				requestedMu.Lock()
				requested = append(requested, id)
				requestedMu.Unlock()
				if id == limited.id() {
					w.WriteHeader(http.StatusTooManyRequests)
					io.WriteString(w, `{"error":{"code":"usage_limit_reached"}}`)
					return
				}
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.CloseNow()
				conn.Read(r.Context())
			}))
			defer upstream.Close()
			s := resetRecoveryServer(accounts...)
			s.upstream = upstream.URL
			dialer, err := newResponsesWebSocketDialer(s, httptest.NewRequest(http.MethodGet, "/v1/responses", nil), websocketRoute{}, "", "")
			if err != nil {
				t.Fatal(err)
			}
			dial, response, err := dialer.dial()
			if dial != nil {
				defer dial.conn.CloseNow()
			}
			wantRequests := []string{limited.id()}
			if healthyFallback {
				if err != nil || response != nil || dial == nil || dial.account != healthy {
					t.Fatalf("dial = %v, response = %v, error = %v, want healthy account", dial, response, err)
				}
				wantRequests = append(wantRequests, healthy.id())
			} else {
				if dial != nil || response != nil || !errors.Is(err, errNoAccountAvailable) {
					t.Fatalf("dial = %v, response = %v, error = %v, want no account available", dial, response, err)
				}
				var rejection *websocketSetupError
				if !errors.As(err, &rejection) || rejection.status != http.StatusTooManyRequests || rejection.details.Code != "usage_limit_reached" {
					t.Fatalf("error = %v, want upstream usage limit", err)
				}
			}
			api.assertConsumed(t)
			if !limited.routingCandidate().spent || !spent.routingCandidate().spent {
				t.Fatal("exhausted accounts must remain spent")
			}
			requestedMu.Lock()
			defer requestedMu.Unlock()
			if !reflect.DeepEqual(requested, wantRequests) {
				t.Fatalf("upstream accounts = %v, want %v", requested, wantRequests)
			}
		})
	}
}
