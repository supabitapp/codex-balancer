package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRootRedirectsToDashboard(t *testing.T) {
	server := &server{pool: &Pool{}, stats: newStatsWithPrices(testPriceSnapshot(t))}
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	response := httptest.NewRecorder()

	server.routes().ServeHTTP(response, request)

	if response.Code != http.StatusPermanentRedirect || response.Header().Get("Location") != "/dashboard" {
		t.Fatalf("status = %d, location = %q", response.Code, response.Header().Get("Location"))
	}
}

func TestDashboardPageConnectsHTMXSSE(t *testing.T) {
	server := &server{pool: &Pool{}, stats: newStatsWithPrices(testPriceSnapshot(t))}
	httpServer := httptest.NewServer(server.routes())
	defer httpServer.Close()

	response, err := http.Get(httpServer.URL + "/dashboard")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	body := string(payload)
	if response.StatusCode != http.StatusOK || !strings.Contains(response.Header.Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatalf("status = %s, CSP = %q", response.Status, response.Header.Get("Content-Security-Policy"))
	}
	if !strings.Contains(response.Header.Get("Content-Security-Policy"), "connect-src 'self'") || strings.Contains(response.Header.Get("Content-Security-Policy"), "ws:") {
		t.Fatalf("dashboard CSP permits obsolete WebSocket connections: %q", response.Header.Get("Content-Security-Policy"))
	}
	for _, expected := range []string{
		`<link rel="icon" href="/favicon.svg" type="image/svg+xml">`,
		`<link rel="stylesheet" href="` + waterCSSURL + `">`,
		`src="` + dashboardAssetURL("dashboard.js") + `"`,
		`src="/dashboard/assets/htmx-2.0.10.min.js"`,
		`src="/dashboard/assets/idiomorph-0.7.4.min.js"`,
		`src="/dashboard/assets/sse-2.2.4.min.js"`,
		`hx-ext="sse,morph"`,
		`sse-connect="/dashboard/events"`,
		`sse-swap="dashboard"`,
		`hx-swap="none"`,
		`id="stream-status" data-state="connecting" aria-live="polite">connecting`,
		`id="dashboard"`,
		`<link rel="stylesheet" href="` + dashboardAssetURL("dashboard.css") + `">`,
		`<section id="workspace-section" hidden>`,
		`<h2>Active Threads&nbsp; <span id="routing-count">0</span></h2>`,
		`no live threads`,
		`colspan="10"`,
	} {
		if !strings.Contains(body, expected) {
			t.Fatalf("dashboard missing %q", expected)
		}
	}
	for _, admin := range []string{"/admin", "admin.css", "admin.js", "htmx-config", `name="csrf"`} {
		if strings.Contains(body, admin) {
			t.Fatalf("public dashboard contains admin markup %q", admin)
		}
	}
	overview := strings.Index(body, `<h2>Overview `)
	accounts := strings.Index(body, `<h2>Accounts <span id="summary">`)
	if overview < 0 || accounts < 0 || overview > accounts {
		t.Fatalf("dashboard section order: overview = %d, accounts = %d", overview, accounts)
	}
	if strings.Contains(body, `<h2>Resources</h2>`) || strings.Contains(body, `id="resources"`) {
		t.Fatal("dashboard has a Resources section")
	}
	for _, obsolete := range []string{`ws-connect=`, `hx-ext="ws`, `/dashboard/ws`} {
		if strings.Contains(body, obsolete) {
			t.Fatalf("dashboard still contains WebSocket markup %q", obsolete)
		}
	}
}

func TestWebAssetsAreServedFromBinary(t *testing.T) {
	server := &server{pool: &Pool{}, stats: newStatsWithPrices(testPriceSnapshot(t))}
	httpServer := httptest.NewServer(server.routes())
	defer httpServer.Close()

	for _, asset := range []struct {
		path         string
		contentType  string
		cacheControl string
		min          int
	}{
		{"/favicon.svg", "image/svg+xml", "public, max-age=3600", 100},
		{"/dashboard/assets/dashboard.js", "text/javascript; charset=utf-8", "public, max-age=31536000, immutable", 500},
		{"/dashboard/assets/dashboard.css", "text/css; charset=utf-8", "public, max-age=31536000, immutable", 500},
		{"/dashboard/assets/admin.css", "text/css; charset=utf-8", "public, max-age=31536000, immutable", 500},
		{"/dashboard/assets/admin.js", "text/javascript; charset=utf-8", "public, max-age=31536000, immutable", 500},
		{"/dashboard/assets/htmx-2.0.10.min.js", "text/javascript; charset=utf-8", "public, max-age=31536000, immutable", 1_000},
		{"/dashboard/assets/idiomorph-0.7.4.min.js", "text/javascript; charset=utf-8", "public, max-age=31536000, immutable", 1_000},
		{"/dashboard/assets/sse-2.2.4.min.js", "text/javascript; charset=utf-8", "public, max-age=31536000, immutable", 1_000},
	} {
		response, err := http.Get(httpServer.URL + asset.path)
		if err != nil {
			t.Fatal(err)
		}
		payload, readErr := io.ReadAll(response.Body)
		response.Body.Close()
		if readErr != nil {
			t.Fatal(readErr)
		}
		if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != asset.contentType || len(payload) < asset.min {
			t.Fatalf("%s returned status %s, content type %q, length %d", asset.path, response.Status, response.Header.Get("Content-Type"), len(payload))
		}
		if response.Header.Get("Cache-Control") != asset.cacheControl {
			t.Fatalf("%s cache control = %q", asset.path, response.Header.Get("Cache-Control"))
		}
	}
}

func TestDashboardSSEStreamsEscapedHTML(t *testing.T) {
	stats := newStatsWithPrices(testPriceSnapshot(t))
	stats.activateThread("019fe5c2private")
	stats.accepted("", "019fe5c2private", "019fe5c2private", "203.0.113.42", apiKeyIdentity{name: "laptop", suffix: "ret"}, "unused", "gpt-5.6-sol", "high", "ultrafast", transportWebSocket, turnMetadata{}, true)
	stats.recordUsage("019fe5c2private", "unused", "gpt-5.6-sol", "high", "default", responseUsage{OutputTokens: 1_000_000})
	stats.failedOver("unused", "<script>upstream unavailable</script>")
	stats.note("admin account refresh", "unused", "Quota and banked credits refreshed for alice@example.com.")
	stats.note("admin key add", "", "private-key-owner")
	stats.note("admin key revoke", "", "private-key-owner")
	tokenPayload := base64.RawURLEncoding.EncodeToString([]byte(`{"email":"alice@example.com","https://api.openai.com/auth":{"chatgpt_account_id":"unused","chatgpt_plan_type":"pro"}}`))
	account := accountFromState(accountState{IDToken: "x." + tokenPayload + ".x"})
	server := &server{
		pool:      &Pool{accounts: []*Account{account}},
		stats:     stats,
		countries: countryResolver{states: map[string]countryState{"203.0.113.42": {code: "US", ready: true}}},
	}
	httpServer := httptest.NewServer(server.routes())
	defer httpServer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL+"/dashboard/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status = %s, content type = %q", response.Status, response.Header.Get("Content-Type"))
	}
	if response.Header.Get("Cache-Control") != "no-cache" || response.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("cache control = %q, buffering = %q", response.Header.Get("Cache-Control"), response.Header.Get("X-Accel-Buffering"))
	}
	event, payload, err := readSSEEvent(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if event != dashboardEventName {
		t.Fatalf("event = %q, want %q", event, dashboardEventName)
	}
	body := payload
	for _, expected := range []string{
		`id="overview" class="overview" hx-swap-oob="morph"`,
		`id="summary" hx-swap-oob="morph"`,
		`id="accounts" class="scroll" hx-swap-oob="morph"`,
		`id="workspace-section" hx-swap-oob="morph" hidden`,
		`id="routing-count" hx-swap-oob="morph"`,
		`id="threads" class="scroll" hx-swap-oob="morph"`,
		`id="events" class="scroll" hx-swap-oob="morph"`,
		`a***e@***.com`,
		`<td class="dim">pro</td>`,
		`2private`,
		`>🇺🇸</span> ret</td>`,
		`<td>gpt-5.6-sol high</td>`,
		`<td class="status"><span class="status-mark status-checking">◌</span> checking</td>`,
		`<span>1 checking</span>`,
		`<th>WS</th>`,
		`<th>Via</th>`,
		`<td>WS</td>`,
		`<th>Tier</th>`,
		`<td><span`,
		`class="has-tooltip" data-tooltip="ultrafast"`,
		`role="img" aria-label="ultrafast"`,
		`>🚀</span></td>`,
		`USD burnt this month`,
		`$30.00`,
		`<td>connection retry</td>`,
		`&lt;script&gt;upstream unavailable&lt;/script&gt;`,
		`Quota and banked credits refreshed for a***e@***.com.`,
		"<td>admin key add</td>\n<td></td>\n<td class=\"dim\"></td>",
		"<td>admin key revoke</td>\n<td></td>\n<td class=\"dim\"></td>",
	} {
		if !strings.Contains(body, expected) {
			t.Fatalf("dashboard update missing %q:\n%s", expected, body)
		}
	}
	for _, replaced := range []string{`id="dashboard"`, `hx-swap-oob="outerHTML"`} {
		if strings.Contains(body, replaced) {
			t.Fatalf("dashboard update replaces stable container %q", replaced)
		}
	}
	for _, private := range []string{"alice@example.com", "019fe5c2private", "203.0.113.42", "<script>", "private-key-owner", "laptop", "/admin/", `name="csrf"`} {
		if strings.Contains(body, private) {
			t.Fatalf("dashboard update exposed %q", private)
		}
	}
}

func readSSEEvent(r io.Reader) (string, string, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 1_024), 4<<20)
	event := ""
	data := make([]string, 0)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			return event, strings.Join(data, "\n"), nil
		}
		if value, found := strings.CutPrefix(line, "event:"); found {
			event = strings.TrimSpace(value)
		}
		if value, found := strings.CutPrefix(line, "data:"); found {
			data = append(data, strings.TrimPrefix(value, " "))
		}
	}
	if err := scanner.Err(); err != nil {
		return "", "", err
	}
	return "", "", io.ErrUnexpectedEOF
}

func TestWriteSSEEventPreservesMultilineHTML(t *testing.T) {
	var output bytes.Buffer
	if err := writeSSEEvent(&output, dashboardEventName, []byte("first\n\nthird")); err != nil {
		t.Fatal(err)
	}
	want := "event: dashboard\ndata: first\ndata: \ndata: third\n\n"
	if output.String() != want {
		t.Fatalf("SSE event = %q, want %q", output.String(), want)
	}
}

func TestDashboardChangesOnlyRenderChangedFragments(t *testing.T) {
	previous := make(map[string][]byte)
	view := dashboardView{}

	initial, err := renderDashboardChanges(view, previous)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"overview", "summary", "accounts", "workspace-section", "routing-count", "threads", "events"} {
		if !strings.Contains(string(initial), `id="`+id+`"`) {
			t.Fatalf("initial dashboard update missing %q: %s", id, initial)
		}
	}

	unchanged, err := renderDashboardChanges(view, previous)
	if err != nil {
		t.Fatal(err)
	}
	if len(unchanged) != 0 {
		t.Fatalf("unchanged dashboard rendered %q", unchanged)
	}

	view.Summary = []dashboardCount{{Count: 1, Label: "live"}}
	changed, err := renderDashboardChanges(view, previous)
	if err != nil {
		t.Fatal(err)
	}
	body := string(changed)
	if !strings.Contains(body, `id="summary"`) || !strings.Contains(body, `1 live`) {
		t.Fatalf("changed dashboard missing summary: %s", body)
	}
	for _, id := range []string{"overview", "accounts", "workspace-section", "routing-count", "threads", "events"} {
		if strings.Contains(body, `id="`+id+`"`) {
			t.Fatalf("summary change unnecessarily rendered %q: %s", id, body)
		}
	}

	full := string(fullDashboardUpdate(previous))
	for _, id := range []string{"overview", "summary", "accounts", "workspace-section", "routing-count", "threads", "events"} {
		if !strings.Contains(full, `id="`+id+`"`) {
			t.Fatalf("full dashboard update missing %q: %s", id, full)
		}
	}
	if !strings.Contains(full, `1 live`) {
		t.Fatalf("full dashboard update contains stale summary: %s", full)
	}
}

func TestDashboardWorkspaceSectionTracksContent(t *testing.T) {
	previous := make(map[string][]byte)
	for _, test := range []struct {
		workspaces []dashboardWorkspaceView
		hidden     bool
	}{
		{hidden: true},
		{workspaces: []dashboardWorkspaceView{{Name: "workspace"}}},
		{hidden: true},
	} {
		payload, err := renderDashboardChanges(dashboardView{Workspaces: test.workspaces}, previous)
		if err != nil {
			t.Fatal(err)
		}
		tag := dashboardOpeningTag(t, string(payload), "workspace-section")
		if hidden := strings.Contains(tag, " hidden"); hidden != test.hidden {
			t.Fatalf("workspace section hidden = %t, want %t: %s", hidden, test.hidden, tag)
		}
	}
}

func TestDashboardBroadcasterSharesUpdatesAndProducer(t *testing.T) {
	var broadcaster dashboardBroadcaster
	first, start := broadcaster.subscribe()
	if !start {
		t.Fatal("first subscriber did not start the producer")
	}
	second, start := broadcaster.subscribe()
	if start {
		t.Fatal("second subscriber started another producer")
	}

	broadcaster.publish([]byte("first delta"), []byte("first full snapshot"))
	if got := readDashboardUpdate(t, first); got != "first delta" {
		t.Fatalf("first subscriber update = %q", got)
	}
	if got := readDashboardUpdate(t, second); got != "first delta" {
		t.Fatalf("second subscriber update = %q", got)
	}

	late, start := broadcaster.subscribe()
	if start {
		t.Fatal("late subscriber started another producer")
	}
	if got := readDashboardUpdate(t, late); got != "first full snapshot" {
		t.Fatalf("late subscriber initial update = %q", got)
	}

	broadcaster.publish([]byte("second delta"), []byte("second full snapshot"))
	for name, updates := range map[string]chan []byte{"first": first, "second": second, "late": late} {
		if got := readDashboardUpdate(t, updates); got != "second delta" {
			t.Fatalf("%s subscriber update = %q", name, got)
		}
		broadcaster.unsubscribe(updates)
	}
	if !broadcaster.stopIfIdle() {
		t.Fatal("producer did not stop without subscribers")
	}

	restarted, start := broadcaster.subscribe()
	if !start {
		t.Fatal("subscriber did not restart an idle producer")
	}
	select {
	case update := <-restarted:
		t.Fatalf("restarted producer reused stale snapshot %q", update)
	default:
	}
	broadcaster.unsubscribe(restarted)
	broadcaster.stopIfIdle()
}

func TestDashboardBroadcasterIsolatesStalledSubscriber(t *testing.T) {
	var broadcaster dashboardBroadcaster
	updates, _ := broadcaster.subscribe()
	for range dashboardSubscriberQueue + 1 {
		broadcaster.publish([]byte("update"), []byte("full"))
	}

	count := 0
	for range updates {
		count++
	}
	if count != dashboardSubscriberQueue {
		t.Fatalf("stalled subscriber retained %d updates, want %d", count, dashboardSubscriberQueue)
	}
	if !broadcaster.stopIfIdle() {
		t.Fatal("stalled subscriber remained connected")
	}
}

func readDashboardUpdate(t *testing.T, updates <-chan []byte) string {
	t.Helper()
	select {
	case update, ok := <-updates:
		if !ok {
			t.Fatal("dashboard updates closed")
		}
		return string(update)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for dashboard update")
		return ""
	}
}

func TestDashboardBroadcastInterval(t *testing.T) {
	if dashboardInterval != time.Second {
		t.Fatalf("dashboard interval = %s, want 1s", dashboardInterval)
	}
}

func TestDashboardStreamRootAttributesMatchPage(t *testing.T) {
	view := dashboardView{}
	page, err := renderDashboard("dashboard", view)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := renderDashboardChanges(view, make(map[string][]byte))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"overview", "summary", "accounts", "workspace-section", "routing-count", "threads", "events"} {
		pageTag := dashboardOpeningTag(t, string(page), id)
		streamTag := dashboardOpeningTag(t, string(stream), id)
		streamTag = strings.Replace(streamTag, ` hx-swap-oob="morph"`, "", 1)
		if streamTag != pageTag {
			t.Errorf("%s root differs:\npage:   %s\nstream: %s", id, pageTag, streamTag)
		}
	}
}

func dashboardOpeningTag(t *testing.T, payload, id string) string {
	t.Helper()
	marker := `id="` + id + `"`
	idStart := strings.Index(payload, marker)
	if idStart < 0 {
		t.Fatalf("missing %q in %s", marker, payload)
	}
	tagStart := strings.LastIndex(payload[:idStart], "<")
	tagEnd := strings.Index(payload[idStart:], ">")
	if tagStart < 0 || tagEnd < 0 {
		t.Fatalf("invalid opening tag for %q in %s", marker, payload)
	}
	return payload[tagStart : idStart+tagEnd+1]
}

func TestDashboardDOMIDsAreStableAndOpaque(t *testing.T) {
	const secret = "private-account-or-thread-key"
	first := dashboardDOMID("thread", secret)
	second := dashboardDOMID("thread", secret)
	if first != second {
		t.Fatalf("dashboard DOM ID changed from %q to %q", first, second)
	}
	if !strings.HasPrefix(first, "thread-") || strings.Contains(first, secret) {
		t.Fatalf("dashboard DOM ID %q is not opaque", first)
	}
	if first == dashboardDOMID("thread", "other-key") {
		t.Fatalf("different keys produced dashboard DOM ID %q", first)
	}
}

func TestDashboardShowsSeparateQuotaResetsWhileCooling(t *testing.T) {
	now := time.Now()
	account := testAccountWithPlan("account", 0, "plus")
	account.spent = true
	account.primary = window{usedPercent: 100, minutes: 300, seenAt: now, resetsAt: now.Add(40 * time.Minute)}
	account.secondary = window{usedPercent: 47, minutes: 10080, seenAt: now, resetsAt: now.Add(153 * time.Hour)}
	s := &server{pool: &Pool{accounts: []*Account{account}}, stats: newStatsWithPrices(priceSnapshot{})}
	for _, view := range []dashboardView{s.currentDashboard(now), s.adminDashboard(now, adminSession{}, nil)} {
		page, err := renderDashboard("page", view)
		if err != nil {
			t.Fatal(err)
		}
		update, err := renderDashboardChanges(view, make(map[string][]byte))
		if err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string][]byte{"page": page, "stream": update} {
			for _, want := range []string{"5h left", "Weekly left", "5-hour limit reached.", "0%<small>Resets <span>in 40m", "53%<small>Resets <span>in 6d9h"} {
				if !bytes.Contains(body, []byte(want)) {
					t.Errorf("%s (admin %t) missing %q", name, view.Admin != nil, want)
				}
			}
		}
	}
}

func TestDashboardMatchesQuotaByDuration(t *testing.T) {
	now := time.Now()
	account := testAccount("account", 0)
	s := &server{pool: &Pool{accounts: []*Account{account}}, stats: newStatsWithPrices(priceSnapshot{})}
	account.primary = window{usedPercent: 52, minutes: 10080, seenAt: now}
	account.secondary = window{usedPercent: 15, minutes: 300, seenAt: now, resetsAt: now.Add(time.Minute)}
	if got := s.currentDashboard(now).Accounts[0]; got.FiveHour.Remaining != "85%" || got.Weekly.Remaining != "48%" {
		t.Fatalf("reversed windows = %+v", got)
	}
	if got := s.currentDashboard(now.Add(time.Minute)).Accounts[0]; got.FiveHour.Remaining != "--" || got.Weekly.Remaining != "48%" {
		t.Fatalf("expired session = %+v", got)
	}
	account.primary, account.secondary = account.secondary, window{}
	if got := s.currentDashboard(now).Accounts[0]; got.FiveHour.Remaining != "85%" || got.Weekly.Remaining != "--" {
		t.Fatalf("session alone = %+v", got)
	}
}

func TestDashboardAccountValuesOmitRedundantUnitsAndZeros(t *testing.T) {
	now := time.Now()
	account := testAccount("account-a", 20)
	account.adoptResetCredits(now, 0, nil)
	resetAt := now.Add(3 * 24 * time.Hour)
	account.secondary = window{usedPercent: 20, minutes: 7 * 24 * 60, resetsAt: resetAt, seenAt: now}
	other := testAccount("account-b", 20)
	stats := newStatsWithPrices(testPriceSnapshot(t))
	stats.applyUsageAt(calendarMonthStart(now), "", "account-a", "gpt-5.6-sol", "", "default", responseUsage{InputTokens: 12_345_600})
	stats.applyRouted(now.Add(-25*time.Hour), "", "", "account-a", "", "", "", turnMetadata{})
	stats.applyRouted(now, "", "", "account-a", "", "", "", turnMetadata{})
	for range 100 {
		stats.applyRouted(now, "", "", "account-b", "", "", "", turnMetadata{})
	}
	server := &server{pool: &Pool{accounts: []*Account{other, account}}, stats: stats}

	view := server.currentDashboard(now)
	if len(view.Accounts) != 2 {
		t.Fatalf("accounts = %d, want two", len(view.Accounts))
	}
	accountView := view.Accounts[0]
	wantValueInfo := calendarMonthStart(now).Format("From Jan 2") + ". Prices from models.dev, updated " + stats.prices.fetchedAt.In(now.Location()).Format("2 January 2006, 15:04 MST")
	if accountView.Weekly.Remaining != "80%" || accountView.Banked != "" || accountView.MonthlyBurn != "$123.46" || accountView.MonthlyBurnInfo != wantValueInfo || accountView.Traffic != "1" {
		t.Fatalf("account values = %+v", accountView)
	}
	if view.Accounts[1].MonthlyBurn != "$0.00" || view.Accounts[1].MonthlyBurnInfo != wantValueInfo {
		t.Fatalf("unused account burn = %+v", view.Accounts[1])
	}
	if view.Accounts[1].Traffic != "99" {
		t.Fatalf("other account traffic = %q, want 99", view.Accounts[1].Traffic)
	}
	payload, err := renderDashboard("dashboard", view)
	if err != nil {
		t.Fatal(err)
	}
	body := string(payload)
	for _, expected := range []string{"<th>Burnt this month</th>", "<th>Traffic 24h %</th>", "<th>Activity 24h</th>", ">$123.46</span>"} {
		if !strings.Contains(body, expected) {
			t.Fatalf("dashboard missing %q", expected)
		}
	}
	for _, removed := range []string{"<th>Turns</th>", "<th>Limits 24h</th>", "Burnt since last reset"} {
		if strings.Contains(body, removed) {
			t.Fatalf("dashboard contains removed column %q", removed)
		}
	}
}

func TestDashboardPlanLeavesOtherPlansUnchanged(t *testing.T) {
	for _, plan := range []string{"pro", "prolite", "business", "enterprise", "self_serve_business_unknown", ""} {
		if got := dashboardPlan(plan); got != plan {
			t.Errorf("dashboardPlan(%q) = %q, want unchanged", plan, got)
		}
	}
}

func TestDashboardShortensPlanLabelOnlyInPresentation(t *testing.T) {
	const plan = "self_serve_business_prolite"
	account := testAccountWithPlan("business", 2, plan)
	s := &server{
		pool:  &Pool{accounts: []*Account{account}},
		stats: newStatsWithPrices(priceSnapshot{}),
	}
	now := time.Now()
	view := s.currentDashboard(now)
	page, err := renderDashboard("page", view)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := renderDashboardChanges(view, make(map[string][]byte))
	if err != nil {
		t.Fatal(err)
	}
	for name, payload := range map[string][]byte{"page": page, "stream": stream} {
		if !bytes.Contains(payload, []byte(`<td class="dim">business_prolite</td>`)) || bytes.Contains(payload, []byte(plan)) {
			t.Errorf("%s must display the shortened plan label", name)
		}
	}
	if view.Accounts[0].Plan != plan || s.currentStats(now).Accounts[0].Plan != plan || account.plan() != plan {
		t.Error("dashboard rendering changed the underlying plan value")
	}
	tui := dashboard{pool: s.pool, stats: s.stats, width: 160}
	if !strings.Contains(tui.accounts(1), fit(plan, 4)) {
		t.Error("TUI must continue using the original plan value")
	}
}

func TestDashboardIncludesSelfServeBusinessProliteInRouting(t *testing.T) {
	const plan = "self_serve_business_prolite"
	server := &server{
		pool:  &Pool{accounts: []*Account{testAccountWithPlan("workspace", 2, plan)}},
		stats: newStatsWithPrices(priceSnapshot{}),
	}
	view := server.currentDashboard(time.Now())
	if len(view.Accounts) != 1 || len(view.Workspaces) != 0 {
		t.Fatalf("accounts = %+v, workspaces = %+v, want one routable account", view.Accounts, view.Workspaces)
	}
	if account := view.Accounts[0]; account.Plan != plan || account.Status != accountLive || account.Weekly.Remaining != "98%" {
		t.Fatalf("account = %+v, want live %s with 98 percent remaining", account, plan)
	}
	if len(view.Summary) != 1 || view.Summary[0] != (dashboardCount{Count: 1, Label: "live"}) {
		t.Fatalf("routable summary = %+v", view.Summary)
	}
	server.pool.all()[0].spendControl = &spendControlPayload{Reached: true}
	view = server.currentDashboard(time.Now())
	if account := view.Accounts[0]; account.Status != accountCooling || !strings.Contains(account.StatusInfo, "Spend limit reached") {
		t.Fatalf("account = %+v, want the spend limit explained despite remaining quota", account)
	}
}

func TestDashboardSeparatesManagedWorkspacesAndShowsSpendControl(t *testing.T) {
	now := time.Date(2026, time.August, 28, 14, 0, 0, 0, time.UTC)
	usedPercent := 48.0
	remainingPercent := 52.0
	business := testAccountWithPlan("business", 0, "business")
	business.spendControl = &spendControlPayload{
		IndividualLimit: &spendControlLimit{
			Source:           "account_user_spend_controls",
			Limit:            "150000",
			Used:             "71549.42661845684",
			Remaining:        "78450.57338154316",
			UsedPercent:      &usedPercent,
			RemainingPercent: &remainingPercent,
			ResetAt:          now.Add(4 * 24 * time.Hour).Unix(),
		},
	}
	enterprise := testAccountWithPlan("enterprise", 0, "enterprise")
	routable := testAccount("routable", 20)
	server := &server{
		pool:  &Pool{accounts: []*Account{enterprise, business, routable}},
		stats: newStatsWithPrices(testPriceSnapshot(t)),
	}

	view := server.currentDashboard(now)
	if len(view.Accounts) != 1 || view.Accounts[0].Plan != "pro" {
		t.Fatalf("routable accounts = %+v", view.Accounts)
	}
	if len(view.Workspaces) != 2 {
		t.Fatalf("workspaces = %+v, want business and enterprise", view.Workspaces)
	}
	workspace := view.Workspaces[0]
	if workspace.Plan != "business" || workspace.Status != accountNotRouted || workspace.Limit != "150000" || workspace.Used != "71549.43" || workspace.Remaining != "78450.57" || workspace.UsedPercent != "48" || workspace.ResetIn != "4d0h" {
		t.Fatalf("business workspace = %+v", workspace)
	}
	if view.Workspaces[1].Limit != "--" || view.Workspaces[1].Used != "--" || view.Workspaces[1].ResetIn != "--" {
		t.Fatalf("enterprise workspace without spend data = %+v", view.Workspaces[1])
	}
	if len(view.Summary) != 1 || view.Summary[0] != (dashboardCount{Count: 1, Label: "live"}) {
		t.Fatalf("routable summary = %+v", view.Summary)
	}

	payload, err := renderDashboard("dashboard", view)
	if err != nil {
		t.Fatal(err)
	}
	body := string(payload)
	for _, expected := range []string{
		`<section id="workspace-section">`,
		`<h2>Business &amp; Enterprise <span id="workspace-summary"><span>2 not routed</span></span></h2>`,
		`<th>Credit limit</th>`,
		`<th>Remaining</th>`,
		`<span class="status-mark status-not_routed">○</span> not routed`,
		`>71549.43</td>`,
		`>78450.57</td>`,
		`>4d0h</td>`,
	} {
		if !strings.Contains(body, expected) {
			t.Fatalf("dashboard missing %q:\n%s", expected, body)
		}
	}
}

func TestTrafficPercentagesSumToOneHundred(t *testing.T) {
	accounts := []accountStatsResponse{
		{Activity: []int64{841}},
		{Activity: []int64{86}},
		{Activity: []int64{27_629}},
		{},
	}

	got := trafficPercentages(accounts)
	if len(got) != 4 || got[0] != 3 || got[1] != 0 || got[2] != 97 || got[3] != 0 {
		t.Fatalf("traffic percentages = %v, want [3 0 97 0]", got)
	}
}

func TestDashboardBankedResetTooltipShowsExpirations(t *testing.T) {
	now := time.Date(2026, time.August, 9, 12, 0, 0, 0, time.UTC)
	expiresAt := now.Add(4 * time.Minute)
	laterExpiresAt := now.Add(2 * time.Hour)
	account := testAccount("account-a", 20)
	account.adoptResetCredits(now, 2, []resetCredit{
		{
			ID:          "private-credit-id",
			ResetType:   "codex_rate_limits",
			Status:      "available",
			ExpiresAt:   &expiresAt,
			Title:       "Full <reset>",
			Description: "Weekly & five-hour windows",
		},
		{
			ID:          "second-private-credit-id",
			ResetType:   "codex_rate_limits",
			Status:      "available",
			ExpiresAt:   &laterExpiresAt,
			Title:       "Another reset",
			Description: "More detail",
		},
	})
	server := &server{pool: &Pool{accounts: []*Account{account}}, stats: newStatsWithPrices(testPriceSnapshot(t))}

	stats := server.currentStats(now)
	if len(stats.Accounts) != 1 || len(stats.Accounts[0].ResetCredits) != 2 {
		t.Fatalf("reset credits = %+v", stats.Accounts)
	}
	view := server.currentDashboard(now)
	wantInfo := "Expires in 4m at 2026-08-09 12:04 UTC\nExpires in 2h00m at 2026-08-09 14:00 UTC"
	if len(view.Accounts) != 1 {
		t.Fatalf("accounts = %d, want one", len(view.Accounts))
	}
	if view.Accounts[0].Banked != "2" || view.Accounts[0].BankedInfo != wantInfo {
		t.Fatalf("banked account = %+v", view.Accounts[0])
	}
	payload, err := renderDashboard("dashboard", view)
	if err != nil {
		t.Fatal(err)
	}
	body := string(payload)
	for _, expected := range []string{`class="has-tooltip"`, `data-tooltip="Expires in 4m at 2026-08-09 12:04 UTC`, `Expires in 2h00m at 2026-08-09 14:00 UTC`, `aria-describedby="dashboard-tooltip"`, `tabindex="0"`} {
		if !strings.Contains(body, expected) {
			t.Fatalf("dashboard missing %q:\n%s", expected, body)
		}
	}
	for _, absent := range []string{"private-credit-id", "second-private-credit-id", "Full &lt;reset&gt;", "Weekly &amp; five-hour windows", "Another reset", "More detail"} {
		if strings.Contains(body, absent) {
			t.Fatalf("dashboard exposed %q", absent)
		}
	}
}

func TestDashboardExplainsResetPriorityStatus(t *testing.T) {
	now := time.Date(2026, time.August, 11, 9, 0, 0, 0, time.UTC)
	account := testAccount("account-a", 80)
	account.primary = window{usedPercent: 10, minutes: 300, resetsAt: now.Add(4 * time.Hour), seenAt: now}
	account.secondary = window{usedPercent: 80, minutes: 7 * 24 * 60, resetsAt: now.Add(6 * 24 * time.Hour), seenAt: now}
	adoptTestResetCredit(account, now.Add(30*time.Minute))
	server := &server{pool: &Pool{accounts: []*Account{account}}, stats: newStatsWithPrices(testPriceSnapshot(t))}

	payload, err := renderDashboard("dashboard", server.currentDashboard(now))
	if err != nil {
		t.Fatal(err)
	}
	body := string(payload)
	for _, expected := range []string{
		`<span>1 priority</span>`,
		`class="status-mark status-priority"`,
		`>◆</span> priority</span>`,
		`data-tooltip="Prioritized for new connections: a banked reset expires in 30m; 20% weekly capacity remains."`,
		`aria-describedby="dashboard-tooltip"`,
		`tabindex="0"`,
	} {
		if !strings.Contains(body, expected) {
			t.Fatalf("dashboard missing %q:\n%s", expected, body)
		}
	}
}

func TestDashboardExplainsManualRoutingStatus(t *testing.T) {
	now := time.Date(2026, time.August, 12, 20, 0, 0, 0, time.UTC)
	account := testAccount("account-a", 20)
	account.RoutingMode = routingModePriority
	server := &server{pool: &Pool{accounts: []*Account{account}}, stats: newStatsWithPrices(testPriceSnapshot(t))}

	view := server.currentDashboard(now)
	if len(view.Accounts) != 1 || view.Accounts[0].StatusInfo != "Manual priority for new connections." {
		t.Fatalf("account view = %+v", view.Accounts)
	}
}

func TestDashboardMonthlyBurnWithoutResetWindow(t *testing.T) {
	now := time.Now()
	account := testAccount("account", 0)
	account.primary, account.secondary = window{}, window{}
	stats := newStatsWithPrices(testPriceSnapshot(t))
	stats.applyUsageAt(calendarMonthStart(now), "", "account", "gpt-5.4-mini", "", "default", responseUsage{InputTokens: 1_000, OutputTokens: 100})
	server := &server{pool: &Pool{accounts: []*Account{account}}, stats: stats}
	view := server.currentDashboard(now)
	if got := view.Accounts[0]; got.MonthlyBurn != "$0.0012" || got.Weekly.ResetIn != "" {
		t.Fatalf("account monthly burn without reset = %+v", got)
	}
	for _, metric := range view.Overview {
		if metric.Name == "USD burnt this month" && metric.Value != view.Accounts[0].MonthlyBurn {
			t.Fatalf("account burn %q differs from total %q", view.Accounts[0].MonthlyBurn, metric.Value)
		}
	}
	stats.applyUsageAt(now, "", "account", "unknown", "", "default", responseUsage{InputTokens: 100})
	view = server.currentDashboard(now)
	if got := view.Accounts[0]; got.MonthlyBurn != "--" || !strings.Contains(got.MonthlyBurnInfo, "Some responses have no available price.") {
		t.Fatalf("unpriced monthly burn = %+v", got)
	}
}

func TestDashboardOverview(t *testing.T) {
	now := time.Now().In(time.FixedZone("BST", 60*60))
	stats := newStatsWithPrices(testPriceSnapshot(t))
	stats.started = time.Now().Add(-28 * time.Minute)
	stats.syncUsageMonth(calendarMonth(now))
	usage := responseUsage{InputTokens: 2_000, OutputTokens: 300}
	usage.InputDetails.CachedTokens = 1_500
	stats.applyUsageAt(now, "", "", "gpt-5.6-sol", "", "default", usage)
	miniUsage := responseUsage{InputTokens: 1_000, OutputTokens: 100}
	stats.applyUsageAt(now, "", "", "gpt-5.4-mini", "", "default", miniUsage)
	stats.wsOpen = 3
	server := &server{pool: &Pool{}, stats: stats}
	view := server.currentDashboard(now)
	wantValues := map[string]string{
		"fast mode":     "default",
		"active WS":     "3",
		"CPU":           "--",
		"RAM":           "--",
		"network in":    "--",
		"network out":   "--",
		"input tokens":  "3K",
		"cached input":  "1.5K",
		"output tokens": "400",
		"uptime":        "28m",
	}
	wantNames := []string{"fast mode", "active WS", "CPU", "RAM", "network in", "network out", "uptime", "input tokens", "cached input", "output tokens", "USD burnt this month"}
	if len(view.Overview) != len(wantNames) {
		t.Fatalf("overview metrics = %+v", view.Overview)
	}
	wantInfo := calendarMonthStart(now).Format("From Jan 2")
	wantPriceInfo := "gpt-5.6-sol: $0.012\ngpt-5.4-mini: $0.0012\n" + wantInfo + ". Prices from models.dev, updated 11 August 2026, 16:00 BST"
	monthlyBurnFound := false
	for i, metric := range view.Overview {
		if metric.Name != wantNames[i] {
			t.Fatalf("overview metric %d = %q, want %q", i, metric.Name, wantNames[i])
		}
		if wantValue, ok := wantValues[metric.Name]; ok {
			if metric.Value != wantValue {
				t.Fatalf("%s overview metric = %+v, want value %q", metric.Name, metric, wantValue)
			}
			if metric.Name != "fast mode" && metric.Name != "active WS" && metric.Name != "CPU" && metric.Name != "RAM" && metric.Name != "network in" && metric.Name != "network out" && metric.Name != "uptime" && metric.Info != wantInfo {
				t.Fatalf("%s overview info = %q, want %q", metric.Name, metric.Info, wantInfo)
			}
			delete(wantValues, metric.Name)
		}
		if metric.Name == "USD burnt this month" {
			monthlyBurnFound = true
			if metric.Value != "$0.013" {
				t.Fatalf("monthly burn value = %q, want $0.013", metric.Value)
			}
			if metric.Info != wantPriceInfo {
				t.Fatalf("monthly burn info = %q, want %q", metric.Info, wantPriceInfo)
			}
		}
	}
	if len(wantValues) != 0 {
		t.Fatalf("missing overview metrics: %v", wantValues)
	}
	if !monthlyBurnFound {
		t.Fatal("monthly burn overview metric missing")
	}
}

func TestDashboardMonthlyBurnShowsLastMonth(t *testing.T) {
	now := time.Now()
	stats := newStatsWithPrices(testPriceSnapshot(t))
	lastMonth := calendarMonthStart(now).Add(-time.Hour)
	stats.applyUsageAt(lastMonth, "", "account", "gpt-5.6-sol", "", "default", responseUsage{InputTokens: 200_000})
	stats.applyUsageAt(lastMonth, "", "account", "gpt-5.4-mini", "", "default", responseUsage{InputTokens: 1_000_000})
	stats.applyUsageAt(now, "", "account", "gpt-5.4-mini", "", "default", responseUsage{InputTokens: 1_000})
	server := &server{pool: &Pool{}, stats: stats}

	want := "\n\n" + lastMonth.Format("January") + ": $1.75\ngpt-5.6-sol: $1.00\ngpt-5.4-mini: $0.750"
	for _, metric := range server.currentDashboard(now).Overview {
		if metric.Name != "USD burnt this month" {
			continue
		}
		if metric.Value != "$0.0008" || !strings.HasSuffix(metric.Info, want) {
			t.Fatalf("monthly burn = %q with info %q, want last month suffix %q", metric.Value, metric.Info, want)
		}
		return
	}
	t.Fatal("monthly burn overview metric missing")
}

func TestFormatModelCosts(t *testing.T) {
	costs := []ModelCostSnapshot{
		{Model: "gpt-5.6-sol", APICostNanoDollars: 52_050_000_000},
		{Model: "unknown", UnpricedResponses: 2},
		{UnpricedResponses: 1},
	}
	want := "gpt-5.6-sol: $52.05\nunknown: -- (2 unpriced responses)\nunknown model: -- (1 unpriced response)"
	if got := formatModelCosts(costs); got != want {
		t.Fatalf("model costs = %q, want %q", got, want)
	}
}

func TestDashboardThreadKeysUseSuffix(t *testing.T) {
	first := shortKeySuffix("01a04dfe-34e1-7912-89fb-c9c86b6ebf04")
	second := shortKeySuffix("01a04dfe-34e1-7912-89fb-c9c80f23e94c")
	if first != "6b6ebf04" || second != "0f23e94c" {
		t.Fatalf("thread keys = %q and %q", first, second)
	}
}

func TestDashboardRoutingShowsTokenUsage(t *testing.T) {
	now := time.Now()
	stats := newStatsWithPrices(testPriceSnapshot(t))
	metadata := turnMetadata{RequestKind: "compaction", ThreadID: "019fe5c2private", TurnID: "019fe730private", SubagentKind: "compact"}
	stats.activateThread("thread")
	stats.applyRouted(now, "thread", "203.0.113.42", "account", "gpt-5.6-sol", "xhigh", "", metadata)
	stats.threads["thread"].apiKey = apiKeyIdentity{suffix: "ret"}
	usage := responseUsage{InputTokens: 2_000, OutputTokens: 300, TotalTokens: 2_300}
	usage.InputDetails.CachedTokens = 1_500
	stats.applyUsageAt(now, "thread", "account", "gpt-5.6-sol", "xhigh", "default", usage)
	stats.applyAnswered(now, "thread", "account", 500*time.Millisecond)
	stats.applyCompleted(now, "thread", "account", metadata.RequestKind, 2*time.Second)
	catalog := newModelCatalog()
	model := testModelEntry("gpt-5.6-sol")
	model["context_window"] = 272_000
	model["effective_context_window_percent"] = 95
	catalog.replace([]string{"account"}, map[string][]modelEntry{"account": {model}}, "0.147.0")
	server := &server{
		pool:      &Pool{},
		stats:     stats,
		catalog:   catalog,
		countries: countryResolver{states: map[string]countryState{"203.0.113.42": {code: "US", ready: true}}},
	}

	view := server.currentDashboard(now)
	if len(view.Threads) != 1 {
		t.Fatalf("routing rows = %d, want one", len(view.Threads))
	}
	thread := view.Threads[0]
	if thread.Client.String() != "🇺🇸 ret" || thread.Model != "gpt-5.6-sol xhigh" || thread.UncachedInput != "500" || thread.CacheRate != "75" || thread.Output != "300" || thread.ContextUsed != "2.3K (1)" || thread.Latency != "2s" || thread.Requests != "1" || thread.Cost != "$0.012" {
		t.Fatalf("routing row = %+v", thread)
	}
	if thread.Info != "Request: compaction\nCodex thread: 2private\nTurn: 0private\nAgent: compact" || thread.ContextInfo != "Latest response tokens: 2.3K\nCompactions: 1" || thread.LatencyInfo != "First byte: 500ms\nTotal: 2s" {
		t.Fatalf("routing details = %+v", thread)
	}
	payload, err := renderDashboard("dashboard", view)
	if err != nil {
		t.Fatal(err)
	}
	body := string(payload)
	for _, expected := range []string{`class="has-tooltip client-location" data-tooltip="United States"`, `aria-label="United States"`, `>🇺🇸</span> ret</td>`, "<th>Model</th>", "<td>gpt-5.6-sol xhigh</td>", "<th>Cache %</th>", "<th>Context tokens<br>Compactions</th>", "<th>Cost</th>", "<td>$0.012</td>", "Codex thread: 2private", "Latest response tokens: 2.3K", "Compactions: 1"} {
		if !strings.Contains(body, expected) {
			t.Fatalf("dashboard missing %q", expected)
		}
	}
	for _, absent := range []string{"Context window:", "Auto compact at:", "Context used:", "<th>Country</th>", ">Route</th>", "<th>Cached</th>", "<th>Reasoning</th>", ">Compacts</th>", "<th>Uncached input</th>", "<th>Output</th>", "<th>Latency</th>", "<th>Requests</th>", "First byte: 500ms", ">1 turn<"} {
		if strings.Contains(body, absent) {
			t.Fatalf("dashboard contains %q", absent)
		}
	}
	for _, private := range []string{"019fe5c2private", "019fe730private", "203.0.113.42"} {
		if strings.Contains(body, private) {
			t.Fatalf("dashboard exposed %q", private)
		}
	}
	costColumn := strings.Index(body, "<th>Cost</th>")
	lastActiveColumn := strings.Index(body, "<th>Last active</th>")
	if costColumn < 0 || lastActiveColumn < costColumn {
		t.Fatalf("cost column is not before last active: %s", body)
	}
}

func TestDashboardRoutingShowsMixedModels(t *testing.T) {
	now := time.Now()
	stats := newStatsWithPrices(testPriceSnapshot(t))
	stats.activateThread("thread")
	stats.applyRouted(now, "thread", "203.0.113.42", "account", "gpt-5.6-sol", "xhigh", "", turnMetadata{})
	stats.applyRouted(now.Add(time.Second), "thread", "203.0.113.42", "account", "gpt-5.6-luna", "low", "", turnMetadata{})
	stats.applyUsageAt(now.Add(2*time.Second), "thread", "account", "gpt-5.6-sol", "xhigh", "default", responseUsage{InputTokens: 1_000})
	stats.applyUsageAt(now.Add(3*time.Second), "thread", "account", "gpt-5.6-luna", "low", "default", responseUsage{InputTokens: 1_000})
	server := &server{
		pool:    &Pool{},
		stats:   stats,
		catalog: newModelCatalog(),
	}

	view := server.currentDashboard(now.Add(3 * time.Second))
	if len(view.Threads) != 1 {
		t.Fatalf("routing rows = %d, want one", len(view.Threads))
	}
	thread := view.Threads[0]
	if thread.Model != "mixed" || thread.ModelInfo != "gpt-5.6-sol xhigh\ngpt-5.6-luna low" {
		t.Fatalf("mixed model = %q with info %q", thread.Model, thread.ModelInfo)
	}
	payload, err := renderDashboard("dashboard", view)
	if err != nil {
		t.Fatal(err)
	}
	body := string(payload)
	if !strings.Contains(body, "data-tooltip=\"gpt-5.6-sol xhigh\ngpt-5.6-luna low\"") || !strings.Contains(body, `>mixed</span>`) {
		t.Fatalf("mixed model tooltip missing from dashboard: %s", body)
	}
}

func TestDashboardMixedModelsShowPersistentEffort(t *testing.T) {
	thread := ThreadSnapshot{models: []threadModel{
		{name: "gpt-6.3-astra", efforts: []string{"high", "disabled", "persistent"}},
		{name: "gpt-5.6-sol", efforts: []string{"low"}},
	}}
	model, info := dashboardThreadModel(thread)
	if model != "mixed" || info != "gpt-6.3-astra high, persistent\ngpt-5.6-sol low" {
		t.Fatalf("mixed model = %q with info %q", model, info)
	}
	if got := thread.models[0].efforts[1]; got != "disabled" {
		t.Fatalf("dashboard changed the recorded effort to %q", got)
	}
}

func TestDashboardModel(t *testing.T) {
	for _, test := range []struct {
		model  string
		effort string
		want   string
	}{
		{"gpt-6.3-astra", "disabled", "gpt-6.3-astra persistent"},
		{"gpt-6.3-astra-2026-12-10", "disabled", "gpt-6.3-astra-2026-12-10 persistent"},
		{"gpt-6.3-astra", "max", "gpt-6.3-astra max"},
		{"gpt-5.6-sol", "disabled", "gpt-5.6-sol disabled"},
		{"gpt-5.6-sol", "xhigh", "gpt-5.6-sol xhigh"},
		{"gpt-5.6-terra", "medium", "gpt-5.6-terra medium"},
		{"gpt-5.6-luna", "low", "gpt-5.6-luna low"},
		{"gpt-5.6-luna-2026-08-01", "", "gpt-5.6-luna-2026-08-01"},
		{"gpt-5.4", "", "gpt-5.4"},
	} {
		if got := dashboardModel(test.model, test.effort); got != test.want {
			t.Errorf("dashboardModel(%q, %q) = %q, want %q", test.model, test.effort, got, test.want)
		}
	}
}

func TestDashboardClientViewUsesCountryAndAPIKeySuffix(t *testing.T) {
	resolver := &countryResolver{states: map[string]countryState{
		"1.1.1.1": {code: "AU", ready: true},
		"8.8.8.8": {code: "GB", ready: true},
	}}
	for _, test := range []struct {
		ip   string
		want dashboardClientView
	}{
		{"1.1.1.1", dashboardClientView{Icon: "🇦🇺", Info: "Australia", Suffix: "xyz"}},
		{"8.8.8.8", dashboardClientView{Icon: "🇬🇧", Info: "United Kingdom", Suffix: "xyz"}},
		{"10.0.0.1", dashboardClientView{Icon: "Unknown", Info: "Country unavailable", Suffix: "xyz"}},
		{"invalid", dashboardClientView{Icon: "Unknown", Info: "Country unavailable", Suffix: "xyz"}},
	} {
		if got := newDashboardClientView(ThreadSnapshot{ClientIP: test.ip, APIKeySuffix: "xyz"}, resolver); got != test.want {
			t.Errorf("client for %s = %+v, want %+v", test.ip, got, test.want)
		}
	}
	if got := newDashboardClientView(ThreadSnapshot{}, nil).String(); got != "Unknown" {
		t.Fatalf("unknown client name = %q", got)
	}
}

func TestDashboardClientViewShowsTunnelForLoopback(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "::1", "::ffff:127.0.0.1"} {
		client := newDashboardClientView(ThreadSnapshot{ClientIP: ip, APIKeySuffix: "jOY"}, nil)
		if client.String() != "🚇 jOY" || client.Info != "SSH tunnel" {
			t.Errorf("client for %s = %+v, want 🚇 jOY with SSH tunnel info", ip, client)
		}
	}
}

func TestDashboardContextShowsTokensAndCompactions(t *testing.T) {
	for _, test := range []struct {
		used        int64
		compactions int64
		want        string
	}{
		{0, 0, "--"},
		{0, 1, "-- (1)"},
		{12_000, 0, "12K"},
		{62_000, 7, "62K (7)"},
		{124_000, 0, "124K"},
		{500_000, 0, "500K"},
		{1_250_000, 0, "1.3M"},
	} {
		thread := ThreadSnapshot{
			Usage:       responseUsage{TotalTokens: 42_000_000},
			LatestUsage: responseUsage{TotalTokens: test.used},
			Compactions: test.compactions,
		}
		view := newDashboardThreadView(thread, "account", dashboardClientView{}, time.Now())
		if view.ContextUsed != test.want {
			t.Errorf("context for %d tokens and %d compactions = %q, want %q", test.used, test.compactions, view.ContextUsed, test.want)
		}
	}
	want := "Latest response tokens: 124K\nCompactions: 0"
	if info := dashboardContextInfo(124_000, 0); info != want {
		t.Fatalf("context info = %q, want %q", info, want)
	}
}

func TestDashboardSSERejectsWhenFull(t *testing.T) {
	server := &server{pool: &Pool{}, stats: newStatsWithPrices(testPriceSnapshot(t))}
	server.dashboardStreams.Store(dashboardMaxStreams)
	httpServer := httptest.NewServer(server.routes())
	defer httpServer.Close()

	response, err := http.Get(httpServer.URL + "/dashboard/events")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %s", response.Status)
	}
}
