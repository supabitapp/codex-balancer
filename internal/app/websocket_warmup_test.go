package app

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type recordedWebSocketRequest struct {
	account  string
	previous string
	input    []string
}

func newRecordingWebSocketUpstream(t *testing.T) (*websocketTestUpstream, func() []recordedWebSocketRequest) {
	var mu sync.Mutex
	var requests []recordedWebSocketRequest
	upstream := newWebSocketUpstream(t, func(account string, conn *websocket.Conn, event websocketEnvelope) {
		request := recordedWebSocketRequest{account: account, previous: event.PreviousResponseID}
		for _, item := range event.Input {
			request.input = append(request.input, item.Type)
		}
		mu.Lock()
		requests = append(requests, request)
		mu.Unlock()
		writeWebSocketEvent(t, conn, map[string]any{"type": "response.created", "response": map[string]any{"id": "resp-" + account}})
		writeWebSocketEvent(t, conn, map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp-" + account}})
	})
	return upstream, func() []recordedWebSocketRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedWebSocketRequest(nil), requests...)
	}
}

func sendWebSocketWarmup(t *testing.T, conn *websocket.Conn, model string) string {
	t.Helper()
	writeWebSocketEvent(t, conn, map[string]any{"type": "response.create", "model": model, "generate": false, "input": []any{map[string]any{"type": "warmup_context"}}})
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

func TestWebSocketWarmupIsAnsweredLocallyAndPrefixesTheFirstTurn(t *testing.T) {
	upstream, requests := newRecordingWebSocketUpstream(t)
	defer upstream.Close()
	server, proxy := newWebSocketProxy(t, upstream.URL, []*Account{testAccount("account-a", 0)})
	conn, _ := dialWebSocket(t, proxy.URL, codexWebSocketHeaders("session", "thread"))
	defer conn.CloseNow()

	warmup := sendWebSocketWarmup(t, conn, "gpt-astra")
	if got := len(requests()); got != 0 {
		t.Fatalf("upstream requests after warmup = %d, want none", got)
	}
	completeWebSocketTurn(t, conn, map[string]any{"type": "response.create", "model": "gpt-astra", "previous_response_id": warmup, "input": []any{map[string]any{"type": "message"}}})

	if got := fmt.Sprint(requests()); got != "[{account-a  [warmup_context message]}]" {
		t.Fatalf("upstream requests = %s, want one full request without the local response ID", got)
	}
	if got := server.stats.snapshot().Turns; got != 1 {
		t.Fatalf("turns = %d, want only generated work counted", got)
	}
}

func TestWebSocketFirstTurnAfterWarmupRoutesByItsServiceTier(t *testing.T) {
	upstream, requests := newRecordingWebSocketUpstream(t)
	defer upstream.Close()
	limited, ultrafast := testAccount("account-limited", 0), testAccount("account-ultrafast", 50)
	limited.RoutingMode = routingModePriority
	server, proxy := newWebSocketProxy(t, upstream.URL, []*Account{limited, ultrafast})
	server.fastMode.set(fastModeOn)
	tierSplitCatalog(server, limited, ultrafast)
	conn, _ := dialWebSocket(t, proxy.URL, codexWebSocketHeaders("session", "thread"))
	defer conn.CloseNow()

	warmup := sendWebSocketWarmup(t, conn, "gpt-astra")
	completeWebSocketTurn(t, conn, map[string]any{"type": "response.create", "model": "gpt-astra", "service_tier": "ultrafast", "previous_response_id": warmup, "input": []any{map[string]any{"type": "message"}}})
	completeWebSocketTurn(t, conn, map[string]any{"type": "response.create", "model": "gpt-astra", "service_tier": "ultrafast", "previous_response_id": "resp-account-ultrafast", "input": []any{map[string]any{"type": "message"}}})

	if got := fmt.Sprint(requests()); got != "[{account-ultrafast  [warmup_context message]} {account-ultrafast resp-account-ultrafast [message]}]" {
		t.Fatalf("upstream requests = %s, want the session on the only account with its tier", got)
	}
}

func TestWebSocketCoolingTierOwnerDelaysTurnInsteadOfFallingBack(t *testing.T) {
	upstream, requests := newRecordingWebSocketUpstream(t)
	defer upstream.Close()
	limited, ultrafast := testAccount("account-limited", 0), testAccount("account-ultrafast", 50)
	ultrafast.cooldown = time.Now().Add(30 * time.Second)
	server, proxy := newWebSocketProxy(t, upstream.URL, []*Account{limited, ultrafast})
	tierSplitCatalog(server, limited, ultrafast)
	conn, _ := dialWebSocket(t, proxy.URL, codexWebSocketHeaders("session", "thread"))
	defer conn.CloseNow()

	warmup := sendWebSocketWarmup(t, conn, "gpt-astra")
	writeWebSocketEvent(t, conn, map[string]any{"type": "response.create", "model": "gpt-astra", "service_tier": "ultrafast", "previous_response_id": warmup, "input": []any{map[string]any{"type": "message"}}})

	failure := readWebSocketFailure(t, conn, "route_unavailable")
	if failure.Status != 503 || websocketEventHeaders(failure.Headers).Get("Retry-After") == "" {
		t.Fatalf("failure = %+v, want a retryable 503 that waits for the cooling account", failure)
	}
	readCloseStatus(t, conn, websocket.StatusTryAgainLater)
	if got := len(requests()); got != 0 {
		t.Fatalf("upstream requests = %v, want none on an account without the tier", requests())
	}
}
