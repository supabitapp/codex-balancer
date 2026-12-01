package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type recordedWebSocketRequest struct {
	account string
	raw     string
	fields  map[string]any
}

type recordingWebSocketUpstream struct {
	*httptest.Server
	mu       sync.Mutex
	requests []recordedWebSocketRequest
}

func newRecordingWebSocketUpstream(t *testing.T) *recordingWebSocketUpstream {
	upstream := &recordingWebSocketUpstream{}
	upstream.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(maxWebSocketMessage)
		account := r.Header.Get("chatgpt-account-id")
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var fields map[string]any
			if err := json.Unmarshal(data, &fields); err != nil {
				t.Error(err)
				return
			}
			upstream.mu.Lock()
			upstream.requests = append(upstream.requests, recordedWebSocketRequest{account: account, raw: string(data), fields: fields})
			upstream.mu.Unlock()
			id := "resp-" + account
			writeWebSocketEvent(t, conn, map[string]any{"type": "response.created", "response": map[string]any{"id": id}})
			writeWebSocketEvent(t, conn, map[string]any{"type": "response.completed", "response": map[string]any{"id": id}})
		}
	}))
	return upstream
}

func (u *recordingWebSocketUpstream) Requests() []recordedWebSocketRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]recordedWebSocketRequest(nil), u.requests...)
}

var (
	warmupContext = map[string]any{"type": "message", "role": "developer", "content": "<rules> keep & check </rules>"}
	firstMessage  = map[string]any{"type": "message", "role": "user", "content": "FIRST_TURN"}
	secondMessage = map[string]any{"type": "message", "role": "user", "content": "SECOND_TURN"}
)

func sendWebSocketWarmup(t *testing.T, conn *websocket.Conn) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	warmup, err := encodeUnescapedJSON(map[string]any{"type": "response.create", "model": "gpt-astra", "generate": false, "input": []any{warmupContext}})
	if err != nil || conn.Write(ctx, websocket.MessageText, warmup) != nil {
		t.Fatalf("write warmup: %v", err)
	}
	created := readWebSocketEvent(t, conn)
	completed := readWebSocketEvent(t, conn)
	if created.Type != "response.created" || completed.Type != "response.completed" || created.Response.ID == "" || completed.Response.ID != created.Response.ID {
		t.Fatalf("warmup events = %s/%q, %s/%q, want one completed response", created.Type, created.Response.ID, completed.Type, completed.Response.ID)
	}
	return created.Response.ID
}

func tierSplitCatalog(server *server, limited, ultrafast *Account) {
	server.catalog.replace(
		[]string{limited.id(), ultrafast.id()},
		map[string][]modelEntry{
			limited.id():   {testModelEntry("gpt-astra", "priority")},
			ultrafast.id(): {testModelEntry("gpt-astra", "priority", "ultrafast")},
		},
		"0.1.0",
	)
}

func TestWebSocketWarmupLetsTheFirstTurnChooseAnAccountForItsTier(t *testing.T) {
	upstream := newRecordingWebSocketUpstream(t)
	defer upstream.Close()
	limited, ultrafast := testAccount("account-limited", 0), testAccount("account-ultrafast", 50)
	limited.RoutingMode = routingModePriority
	server, proxy := newWebSocketProxy(t, upstream.URL, []*Account{limited, ultrafast})
	server.fastMode.set(fastModeOn)
	tierSplitCatalog(server, limited, ultrafast)
	conn, _ := dialWebSocket(t, proxy.URL, codexWebSocketHeaders("session", "thread"))
	defer conn.CloseNow()

	warmup := sendWebSocketWarmup(t, conn)
	if got := len(upstream.Requests()); got != 0 {
		t.Fatalf("upstream requests after warmup = %d, want none", got)
	}
	completeWebSocketTurn(t, conn, map[string]any{"type": "response.create", "model": "gpt-astra", "service_tier": "ultrafast", "previous_response_id": warmup, "input": []any{firstMessage}})
	completeWebSocketTurn(t, conn, map[string]any{"type": "response.create", "model": "gpt-astra", "service_tier": "ultrafast", "previous_response_id": "resp-account-ultrafast", "input": []any{secondMessage}})

	requests := upstream.Requests()
	if len(requests) != 2 {
		t.Fatalf("upstream requests = %d, want two turns", len(requests))
	}
	first, second := requests[0], requests[1]
	if first.account != "account-ultrafast" || second.account != "account-ultrafast" {
		t.Fatalf("accounts = %s, %s, want the only account with ultrafast", first.account, second.account)
	}
	if _, ok := first.fields["previous_response_id"]; ok || first.fields["service_tier"] != "ultrafast" {
		t.Fatalf("first turn = %s, want an ultrafast full request without the local response ID", first.raw)
	}
	if !reflect.DeepEqual(first.fields["input"], []any{warmupContext, firstMessage}) || !strings.Contains(first.raw, `"<rules> keep & check </rules>"`) {
		t.Fatalf("first turn input = %s, want the warmup input followed by the turn input, unescaped", first.raw)
	}
	if second.fields["previous_response_id"] != "resp-account-ultrafast" || !reflect.DeepEqual(second.fields["input"], []any{secondMessage}) {
		t.Fatalf("second turn = %s, want the unchanged increment on the upstream response", second.raw)
	}
	if got := server.stats.snapshot().Turns; got != 2 {
		t.Fatalf("turns = %d, want only generated work counted", got)
	}
}

func TestWebSocketForwardsAnAccountBoundWarmup(t *testing.T) {
	upstream := newRecordingWebSocketUpstream(t)
	defer upstream.Close()
	_, proxy := newWebSocketProxy(t, upstream.URL, []*Account{testAccount("account-a", 0)})
	conn, _ := dialWebSocket(t, proxy.URL, codexWebSocketHeaders("session", "thread"))
	defer conn.CloseNow()

	completeWebSocketTurn(t, conn, map[string]any{"type": "response.create", "generate": false, "previous_response_id": "upstream-response", "input": []any{firstMessage}})

	requests := upstream.Requests()
	if len(requests) != 1 || requests[0].fields["previous_response_id"] != "upstream-response" {
		t.Fatalf("upstream requests = %+v, want the account-bound warmup forwarded unchanged", requests)
	}
}

func TestWebSocketCoolingTierOwnerDelaysTurnInsteadOfFallingBack(t *testing.T) {
	upstream := newRecordingWebSocketUpstream(t)
	defer upstream.Close()
	limited, ultrafast := testAccount("account-limited", 0), testAccount("account-ultrafast", 50)
	ultrafast.cooldown = time.Now().Add(30 * time.Second)
	server, proxy := newWebSocketProxy(t, upstream.URL, []*Account{limited, ultrafast})
	tierSplitCatalog(server, limited, ultrafast)
	conn, _ := dialWebSocket(t, proxy.URL, codexWebSocketHeaders("session", "thread"))
	defer conn.CloseNow()

	warmup := sendWebSocketWarmup(t, conn)
	writeWebSocketEvent(t, conn, map[string]any{"type": "response.create", "model": "gpt-astra", "service_tier": "ultrafast", "previous_response_id": warmup, "input": []any{firstMessage}})

	failure := readWebSocketFailure(t, conn, "route_unavailable")
	retryAfter := websocketEventHeaders(failure.Headers).Get("Retry-After")
	if failure.Status != 503 || retryAfter != "30" {
		t.Fatalf("failure = %+v, Retry-After = %q, want a 503 that waits out the 30s cooldown", failure, retryAfter)
	}
	readCloseStatus(t, conn, websocket.StatusTryAgainLater)
	if requests := upstream.Requests(); len(requests) != 0 {
		t.Fatalf("upstream requests = %+v, want none on an account without the tier", requests)
	}
}
