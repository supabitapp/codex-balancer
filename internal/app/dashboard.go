package app

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	dashboardInterval        = time.Second
	dashboardMaxStreams      = 32
	dashboardEventName       = "dashboard"
	dashboardSubscriberQueue = 2
	waterCSSURL              = "https://cdn.jsdelivr.net/npm/water.css@2/out/water.css"
)

//go:embed web/admin.html web/admin.css web/admin.js web/accounts.css web/accounts.html web/accounts.js web/dashboard.html web/dashboard.css web/dashboard.js web/favicon.svg web/htmx-2.0.10.min.js web/idiomorph-0.7.4.min.js web/sse-2.2.4.min.js
var dashboardFiles embed.FS

func webTemplate(name string) *template.Template {
	return template.New(name).Funcs(template.FuncMap{
		"dashboardAssetURL": dashboardAssetURL,
		"waterCSSURL":       func() string { return waterCSSURL },
	})
}

var dashboardTemplate = template.Must(webTemplate("dashboard").Funcs(template.FuncMap{
	"dashboardAssetURL": dashboardAssetURL,
	"dashboardStatus":   dashboardStatus,
	"dashboardPlan":     dashboardPlan,
}).ParseFS(dashboardFiles, "web/dashboard.html", "web/admin.html"))

var dashboardUpdateTemplates = []string{
	"overview-update",
	"summary-update",
	"accounts-update",
	"workspace-section-update",
	"routing-count-update",
	"threads-update",
	"events-update",
}

type dashboardView struct {
	Admin            *dashboardAdminView
	Summary          []dashboardCount
	WorkspaceSummary []dashboardCount
	Accounts         []dashboardAccountView
	Workspaces       []dashboardWorkspaceView
	Overview         []dashboardMetric
	Threads          []dashboardThreadView
	Events           []dashboardEventView
}

type dashboardCount struct {
	Count int
	Label string
}

type dashboardAccountView struct {
	DOMID           string
	ID              string
	Mode            routingMode
	AllowCredits    bool
	ResetCreditID   string
	Name            string
	Plan            string
	PlanInfo        string
	Status          accountStatus
	StatusInfo      string
	FiveHour        dashboardQuotaView
	Weekly          dashboardQuotaView
	Banked          string
	BankedInfo      string
	Credits         string
	CreditsInfo     string
	MonthlyBurn     string
	MonthlyBurnInfo string
	OpenWebSockets  string
	Traffic         string
	Activity        string
}

type dashboardQuotaView struct {
	Remaining string
	ResetIn   string
	Exhausted bool
}

func dashboardQuota(now time.Time, windows []quotaWindow, minutes int) dashboardQuotaView {
	for _, w := range windows {
		if w.minutes != minutes {
			continue
		}
		quota := dashboardQuotaView{Remaining: formatPercent(100 - w.UsedPercent), Exhausted: w.UsedPercent == 100}
		if !w.ResetsAt.IsZero() {
			quota.ResetIn = short(w.ResetsAt.Sub(now))
		}
		return quota
	}
	return dashboardQuotaView{Remaining: "--"}
}

type dashboardWorkspaceView struct {
	DOMID        string
	ID           string
	AllowCredits bool
	Mode         routingMode
	Name         string
	Plan         string
	PlanInfo     string
	Status       accountStatus
	StatusInfo   string
	Credits      string
	CreditsInfo  string
	Limit        string
	Used         string
	Remaining    string
	UsedPercent  string
	ResetIn      string
}

type dashboardStatusView struct {
	Mark  string
	Label string
}

type dashboardMetric struct {
	DOMID      string
	Name       string
	Value      string
	Info       string
	InfoStrong string
}

type dashboardThreadView struct {
	DOMID           string
	Key             string
	Info            string
	Client          dashboardClientView
	Account         string
	Model           string
	ModelInfo       string
	Via             string
	ServiceTier     string
	ServiceTierIcon string
	UncachedInput   string
	CacheRate       string
	Output          string
	ContextUsed     string
	ContextInfo     string
	Latency         string
	LatencyInfo     string
	Requests        string
	Cost            string
	Last            string
}

type dashboardEventView struct {
	DOMID   string
	At      string
	Kind    string
	Account string
	Detail  string
}

type dashboardClientView struct {
	Icon   string
	Info   string
	Suffix string
}

func (c dashboardClientView) String() string {
	if c.Suffix == "" {
		return c.Icon
	}
	return c.Icon + " " + c.Suffix
}

type dashboardBroadcaster struct {
	mu          sync.Mutex
	subscribers map[chan []byte]struct{}
	latest      []byte
	running     bool
}

func (b *dashboardBroadcaster) subscribe() (chan []byte, bool) {
	updates := make(chan []byte, dashboardSubscriberQueue)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.subscribers == nil {
		b.subscribers = make(map[chan []byte]struct{})
	}
	b.subscribers[updates] = struct{}{}
	if len(b.latest) > 0 {
		updates <- b.latest
	}
	start := !b.running
	if start {
		b.running = true
	}
	return updates, start
}

func (b *dashboardBroadcaster) unsubscribe(updates chan []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.subscribers[updates]; !ok {
		return
	}
	delete(b.subscribers, updates)
	close(updates)
}

func (b *dashboardBroadcaster) publish(update, full []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.latest = full
	for updates := range b.subscribers {
		select {
		case updates <- update:
		default:
			delete(b.subscribers, updates)
			close(updates)
		}
	}
}

func (b *dashboardBroadcaster) stopIfIdle() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.subscribers) > 0 {
		return false
	}
	b.latest = nil
	b.running = false
	return true
}

func (b *dashboardBroadcaster) stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for updates := range b.subscribers {
		delete(b.subscribers, updates)
		close(updates)
	}
	b.latest = nil
	b.running = false
}

func dashboardAssetURL(name string) string {
	content, err := dashboardFiles.ReadFile("web/" + name)
	if err != nil {
		panic(err)
	}
	hash := sha256.Sum256(content)
	return fmt.Sprintf("/dashboard/assets/%s?v=%x", name, hash[:8])
}

func dashboardDOMID(prefix string, values ...string) string {
	hash := sha256.Sum256([]byte(strings.Join(values, "\x00")))
	return fmt.Sprintf("%s-%x", prefix, hash[:8])
}

func webAsset(path, contentType, cacheControl string) http.HandlerFunc {
	content, err := dashboardFiles.ReadFile(path)
	if err != nil {
		panic(err)
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", cacheControl)
		w.Header().Set("Content-Type", contentType)
		w.Write(content)
	}
}

func (s *server) dashboardPage(w http.ResponseWriter, _ *http.Request) {
	payload, err := renderDashboard("page", s.currentDashboard(time.Now()))
	if err != nil {
		http.Error(w, "render dashboard", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self' 'unsafe-inline' "+waterCSSURL+"; script-src 'self'; connect-src 'self'; img-src 'self'; base-uri 'none'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Write(payload)
}

func (s *server) dashboardEvents(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache")
	s.streamDashboard(w, func(send func([]byte) error) {
		updates, start := s.dashboardUpdates.subscribe()
		defer s.dashboardUpdates.unsubscribe(updates)
		if start {
			go s.broadcastDashboard()
		}
		for {
			select {
			case <-r.Context().Done():
				return
			case payload, ok := <-updates:
				if !ok || send(payload) != nil {
					return
				}
			}
		}
	})
}

func (s *server) streamDashboard(w http.ResponseWriter, stream func(send func([]byte) error)) {
	if s.dashboardStreams.Add(1) > dashboardMaxStreams {
		s.dashboardStreams.Add(-1)
		http.Error(w, "dashboard is busy", http.StatusServiceUnavailable)
		return
	}
	defer s.dashboardStreams.Add(-1)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	stream(func(payload []byte) error {
		if err := writeSSEEvent(w, dashboardEventName, payload); err != nil {
			return err
		}
		return controller.Flush()
	})
}

func (s *server) done() <-chan struct{} {
	if s.ctx == nil {
		return nil
	}
	return s.ctx.Done()
}

func (s *server) broadcastDashboard() {
	ticker := time.NewTicker(dashboardInterval)
	defer ticker.Stop()
	previous := make(map[string][]byte, len(dashboardUpdateTemplates))
	done := s.done()
	for {
		if s.dashboardUpdates.stopIfIdle() {
			return
		}
		payload, err := renderDashboardChanges(s.currentDashboard(time.Now()), previous)
		if err != nil {
			s.dashboardUpdates.stop()
			return
		}
		if len(payload) > 0 {
			s.dashboardUpdates.publish(payload, fullDashboardUpdate(previous))
		}
		select {
		case <-done:
			s.dashboardUpdates.stop()
			return
		case <-ticker.C:
		}
	}
}

func writeSSEEvent(w io.Writer, event string, data []byte) error {
	if _, err := fmt.Fprintf(w, "event: %s\n", event); err != nil {
		return err
	}
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		if _, err := io.WriteString(w, "data: "); err != nil {
			return err
		}
		if _, err := w.Write(line); err != nil {
			return err
		}
		if _, err := io.WriteString(w, "\n"); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "\n")
	return err
}

func renderDashboard(name string, view dashboardView) ([]byte, error) {
	var output bytes.Buffer
	if err := dashboardTemplate.ExecuteTemplate(&output, name, view); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func renderDashboardChanges(view dashboardView, previous map[string][]byte) ([]byte, error) {
	return renderDashboardUpdates(dashboardUpdateTemplates, view, previous)
}

func renderDashboardUpdates(names []string, view dashboardView, previous map[string][]byte) ([]byte, error) {
	var output bytes.Buffer
	for _, name := range names {
		fragment, err := renderDashboard(name, view)
		if err != nil {
			return nil, err
		}
		if bytes.Equal(fragment, previous[name]) {
			continue
		}
		output.Write(fragment)
		previous[name] = fragment
	}
	return output.Bytes(), nil
}

func fullDashboardUpdate(fragments map[string][]byte) []byte {
	var output bytes.Buffer
	for _, name := range dashboardUpdateTemplates {
		output.Write(fragments[name])
	}
	return output.Bytes()
}

func (s *server) currentDashboard(now time.Time) dashboardView {
	return s.dashboardAt(now, false)
}

func (s *server) dashboardAt(now time.Time, private bool) dashboardView {
	snapshot := s.stats.snapshot()
	s.countries.refresh(snapshot.Threads)
	stats := s.statsResponseAt(now, snapshot)
	monthInfo := calendarMonthStart(now).Format("From Jan 2")
	priceInfo := monthInfo
	if !snapshot.PriceFetchedAt.IsZero() {
		priceInfo += ". Prices from models.dev, updated " + snapshot.PriceFetchedAt.In(now.Location()).Format("2 January 2006, 15:04 MST")
	}
	counts := map[accountStatus]int{}
	names := make(map[string]string, len(stats.Accounts))
	accounts := make([]dashboardAccountView, 0, len(stats.Accounts))
	workspaces := make([]dashboardWorkspaceView, 0)
	workspaceCounts := map[accountStatus]int{}
	for i, account := range stats.Accounts {
		name := account.Email
		if private && account.privateEmail != "" {
			name = account.privateEmail
		}
		if name == "" {
			name = "account " + strconv.Itoa(i+1)
		}
		names[account.ID] = name
		if !routablePlan(account.Plan) {
			workspace := newDashboardWorkspaceView(now, name, account)
			if private {
				workspace.ID = account.ID
				workspace.AllowCredits = account.AllowCredits
				workspace.Mode = account.RoutingMode
			}
			workspaces = append(workspaces, workspace)
			workspaceCounts[account.Status]++
			continue
		}
		counts[account.Status]++
		banked := "--"
		if account.BankedResets != nil {
			banked = dashboardNumber(*account.BankedResets)
		}
		bankedInfo := dashboardResetInfo(now, account.ResetCredits)
		usage := snapshot.Accounts[account.ID]
		monthlyBurnInfo := priceInfo
		if usage.UnpricedResponses > 0 {
			monthlyBurnInfo = "Some responses have no available price. " + monthlyBurnInfo
		}
		view := dashboardAccountView{
			DOMID:           dashboardDOMID("account", account.ID),
			Name:            name,
			Plan:            account.Plan,
			PlanInfo:        dashboardPlanInfo(now, account.Subscription),
			Status:          account.Status,
			StatusInfo:      dashboardAccountStatusInfo(now, account),
			FiveHour:        dashboardQuota(now, account.quotaWindows, fiveHourMinutes),
			Weekly:          dashboardQuota(now, account.quotaWindows, weekMinutes),
			Banked:          banked,
			BankedInfo:      bankedInfo,
			Credits:         dashboardCreditBalance(account.Credits),
			CreditsInfo:     dashboardCreditInfo(account.Credits),
			MonthlyBurn:     formatAPIPrice(usage.APICostNanoDollars, usage.UnpricedResponses),
			MonthlyBurnInfo: monthlyBurnInfo,
			OpenWebSockets:  dashboardNumber(account.OpenWebSockets),
			Traffic:         dashboardNumber(account.Traffic24hPercent),
			Activity:        sparkline(account.Activity),
		}
		if view.Status == accountCooling && view.StatusInfo == "" {
			switch {
			case view.FiveHour.Exhausted && view.Weekly.Exhausted:
				view.StatusInfo = "5-hour and weekly limits reached."
			case view.FiveHour.Exhausted:
				view.StatusInfo = "5-hour limit reached."
			case view.Weekly.Exhausted:
				view.StatusInfo = "Weekly limit reached."
			}
		}
		if private {
			view.ID = account.ID
			view.Mode = account.RoutingMode
			view.AllowCredits = account.AllowCredits
			view.ResetCreditID = dashboardResetCreditID(now, account.ResetCredits)
		}
		accounts = append(accounts, view)
	}

	summary := dashboardSummary(counts)
	workspaceSummary := dashboardSummary(workspaceCounts)

	threadViews := make([]dashboardThreadView, 0, len(snapshot.Threads))
	for _, thread := range snapshot.Threads {
		client := newDashboardClientView(thread, &s.countries)
		view := newDashboardThreadView(thread, names[thread.Account], client, now)
		if private {
			view.Client = privateDashboardClientView(thread, client)
			view.Info = privateDashboardThreadInfo(thread)
		}
		threadViews = append(threadViews, view)
	}

	events := make([]dashboardEventView, 0, len(snapshot.Events))
	for i := len(snapshot.Events) - 1; i >= 0; i-- {
		event := snapshot.Events[i]
		if private {
			event.Detail = event.private
		} else if strings.HasPrefix(event.Kind, "admin key ") {
			event.Detail = ""
		}
		events = append(events, dashboardEventView{
			DOMID:   dashboardDOMID("event", event.At.Format(time.RFC3339Nano), event.Kind, event.Account, event.Detail),
			At:      event.At.UTC().Format("15:04:05") + " UTC",
			Kind:    displayEventKind(event.Kind),
			Account: eventAccountName(names, event.Account),
			Detail:  event.Detail,
		})
	}

	if modelCosts := formatModelCosts(snapshot.ModelCosts); modelCosts != "" {
		priceInfo = modelCosts + "\n" + priceInfo
	}
	if lastMonth := snapshot.LastMonth; len(lastMonth.ModelCosts) > 0 {
		priceInfo += "\n\n" + lastMonth.Month.String() + ": " + formatAPIPrice(lastMonth.APICostNanoDollars, lastMonth.UnpricedResponses) + "\n" + formatModelCosts(lastMonth.ModelCosts)
	}
	mode, _ := s.fastMode.snapshot()
	overview := []dashboardMetric{{Name: "fast mode", Value: mode.label(), Info: mode.description()}, {Name: "active WS", Value: strconv.FormatInt(snapshot.WSOpen, 10)}}
	overview = append(overview, dashboardResourceMetrics(s.resources.usage(now))...)
	overview = append(overview,
		dashboardMetric{Name: "uptime", Value: short(snapshot.Uptime)},
		dashboardMetric{Name: "input tokens", Value: formatTokenCount(snapshot.MonthlyUsage.InputTokens), Info: monthInfo},
		dashboardMetric{Name: "cached input", Value: formatTokenCount(snapshot.MonthlyUsage.InputDetails.CachedTokens), Info: monthInfo},
		dashboardMetric{Name: "output tokens", Value: formatTokenCount(snapshot.MonthlyUsage.OutputTokens), Info: monthInfo},
		dashboardMetric{
			Name:  "USD burnt this month",
			Value: formatAPIPrice(snapshot.APICostNanoDollars, snapshot.UnpricedResponses),
			Info:  priceInfo,
		},
	)
	for i := range overview {
		overview[i].DOMID = dashboardDOMID("metric", overview[i].Name)
	}
	return dashboardView{
		Summary:          summary,
		WorkspaceSummary: workspaceSummary,
		Accounts:         accounts,
		Workspaces:       workspaces,
		Overview:         overview,
		Threads:          threadViews,
		Events:           events,
	}
}

func dashboardSummary(counts map[accountStatus]int) []dashboardCount {
	summary := make([]dashboardCount, 0, len(counts))
	for _, item := range []struct {
		status accountStatus
		label  string
	}{
		{accountLive, "live"},
		{accountPriority, "priority"},
		{accountCredits, "credits"},
		{accountChecking, "checking"},
		{accountCooling, "cooling"},
		{accountPaused, "paused"},
		{accountNeedsReauth, "need reauth"},
		{accountNotRouted, "not routed"},
	} {
		if count := counts[item.status]; count > 0 {
			summary = append(summary, dashboardCount{Count: count, Label: item.label})
		}
	}
	return summary
}

func newDashboardWorkspaceView(now time.Time, name string, account accountStatsResponse) dashboardWorkspaceView {
	view := dashboardWorkspaceView{
		DOMID:       dashboardDOMID("workspace", account.ID),
		Name:        name,
		Plan:        account.Plan,
		PlanInfo:    dashboardPlanInfo(now, account.Subscription),
		Status:      account.Status,
		StatusInfo:  dashboardAccountStatusInfo(now, account),
		Credits:     dashboardCreditBalance(account.Credits),
		CreditsInfo: dashboardCreditInfo(account.Credits),
		Limit:       "--",
		Used:        "--",
		Remaining:   "--",
		UsedPercent: "--",
		ResetIn:     "--",
	}
	if spend := account.SpendControl; spend != nil {
		view.Limit = dashboardSpendAmount(spend.Limit)
		view.Used = dashboardSpendAmount(spend.Used)
		view.Remaining = dashboardSpendAmount(spend.Remaining)
		if spend.UsedPercent != nil {
			view.UsedPercent = formatDecimal(*spend.UsedPercent)
		}
		if spend.ResetAt != nil {
			view.ResetIn = short(spend.ResetAt.Sub(now))
		}
	}
	return view
}

func dashboardPlanInfo(now time.Time, subscription *subscriptionStatsResponse) string {
	if subscription == nil {
		return ""
	}
	label := "Subscription period ends: "
	if !subscription.ActiveUntil.After(now) {
		label = "Last reported subscription period ended: "
	}
	return label + subscription.ActiveUntil.In(now.Location()).Format("2 January 2006, 15:04 MST")
}

func dashboardSpendAmount(value string) string {
	if value == "" {
		return "--"
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return value
	}
	return formatDecimal(parsed)
}

func dashboardCreditBalance(credits *creditsPayload) string {
	if credits == nil {
		return "--"
	}
	if credits.Unlimited {
		return "Unlimited"
	}
	return dashboardSpendAmount(credits.Balance)
}

func dashboardCreditInfo(credits *creditsPayload) string {
	if credits == nil {
		return ""
	}
	info := "Account credit balance"
	if credits.Unlimited {
		info = "Unlimited account credits"
	} else if credits.Balance != "" {
		info += ": " + credits.Balance
	}
	if credits.OverageLimitReached {
		info += "\nCredit spending limit reached"
	}
	return info
}

func trafficPercentages(accounts []accountStatsResponse) []int64 {
	percentages := make([]int64, len(accounts))
	remainders := make([]int64, len(accounts))
	var total int64
	for i, account := range accounts {
		percentages[i] = activityTotal(account.Activity)
		total += percentages[i]
	}
	if total == 0 {
		return percentages
	}
	var assigned int64
	for i, turns := range percentages {
		numerator := turns * 100
		percentages[i] = numerator / total
		remainders[i] = numerator % total
		assigned += percentages[i]
	}
	for assigned < 100 {
		largest := 0
		for i := 1; i < len(remainders); i++ {
			if remainders[i] > remainders[largest] {
				largest = i
			}
		}
		percentages[largest]++
		remainders[largest] = -1
		assigned++
	}
	return percentages
}

func newDashboardClientView(thread ThreadSnapshot, countries *countryResolver) dashboardClientView {
	client := dashboardClientView{Icon: "Unknown", Info: "Country unavailable", Suffix: thread.APIKeySuffix}
	if ip, err := netip.ParseAddr(thread.ClientIP); err == nil && ip.Unmap().IsLoopback() {
		client.Icon = "🚇"
		client.Info = "SSH tunnel"
		return client
	}
	if countries != nil {
		code := countries.code(thread.ClientIP)
		if name := countryName(code); name != "" {
			client.Icon = countryLabel(code)
			client.Info = name
		}
	}
	return client
}

func newDashboardThreadView(thread ThreadSnapshot, account string, client dashboardClientView, now time.Time) dashboardThreadView {
	used := thread.LatestUsage.contextTokens()
	cost := "--"
	if !thread.Usage.empty() {
		cost = formatAPIPrice(thread.apiCostNanoDollars, thread.unpricedResponses)
	}
	model, modelInfo := dashboardThreadModel(thread)
	return dashboardThreadView{
		DOMID:           dashboardDOMID("thread", thread.Key),
		Key:             shortKeySuffix(thread.Key),
		Info:            dashboardThreadInfo(thread.Metadata),
		Client:          client,
		Account:         account,
		Model:           model,
		ModelInfo:       modelInfo,
		Via:             strings.ToUpper(string(thread.Via)),
		ServiceTier:     displayServiceTier(thread.ServiceTier),
		ServiceTierIcon: displayServiceTierIcon(thread.ServiceTier),
		UncachedInput:   formatTokenCount(thread.Usage.nonCachedInput()),
		CacheRate:       dashboardCacheRate(thread.Usage),
		Output:          formatTokenCount(thread.Usage.OutputTokens),
		ContextUsed:     dashboardContextUsed(used, thread.Compactions),
		ContextInfo:     dashboardContextInfo(used, thread.Compactions),
		Latency:         formatLatency(thread.Latency),
		LatencyInfo:     dashboardLatencyInfo(thread.TTFB, thread.Latency),
		Requests:        dashboardNumber(thread.Turns),
		Cost:            cost,
		Last:            agoAt(now, thread.Last),
	}
}

func displayServiceTier(serviceTier string) string {
	serviceTier = canonicalServiceTier(serviceTier)
	if serviceTier == "" {
		return "default"
	}
	if len(serviceTier) > 32 || strings.ContainsFunc(serviceTier, unicode.IsControl) {
		return "unknown"
	}
	return serviceTier
}

func displayServiceTierIcon(serviceTier string) string {
	switch displayServiceTier(serviceTier) {
	case serviceTierPriority:
		return "⚡"
	case priceModeUltrafast:
		return "🚀"
	default:
		return ""
	}
}

func privateDashboardClientView(thread ThreadSnapshot, client dashboardClientView) dashboardClientView {
	if thread.apiKeyName != "" {
		client.Suffix = thread.apiKeyName
	}
	if thread.ClientIP != "" {
		client.Info += "\n" + thread.ClientIP
	}
	return client
}

func privateDashboardThreadInfo(thread ThreadSnapshot) string {
	lines := []string{"Thread: " + thread.Key}
	if info := dashboardMetadataInfo(thread.Metadata, func(value string) string { return value }); info != "" {
		lines = append(lines, info)
	}
	return strings.Join(lines, "\n")
}

func dashboardResetCreditID(now time.Time, credits []resetCreditStatsResponse) string {
	for _, credit := range credits {
		if credit.id != "" && (credit.ExpiresAt == nil || credit.ExpiresAt.After(now)) {
			return credit.id
		}
	}
	return ""
}

func dashboardThreadModel(thread ThreadSnapshot) (string, string) {
	if len(thread.models) < 2 {
		return dashboardModel(thread.Model, thread.Effort), ""
	}
	models := make([]string, len(thread.models))
	for index, model := range thread.models {
		models[index] = dashboardModel(model.name, model.efforts...)
	}
	return "mixed", strings.Join(models, "\n")
}

func dashboardModel(model string, efforts ...string) string {
	var labels []string
	for _, effort := range efforts {
		// Codex sends "disabled" for Persistent in both requests and configuration updates.
		if effort == "disabled" && (model == "gpt-6.3-astra" || strings.HasPrefix(model, "gpt-6.3-astra-")) {
			effort = "persistent"
		}
		if effort != "" && !slices.Contains(labels, effort) {
			labels = append(labels, effort)
		}
	}
	if len(labels) == 0 {
		return model
	}
	return model + " " + strings.Join(labels, ", ")
}

func dashboardThreadInfo(metadata turnMetadata) string {
	return dashboardMetadataInfo(metadata, shortKeySuffix)
}

func dashboardMetadataInfo(metadata turnMetadata, identifier func(string) string) string {
	lines := make([]string, 0, 8)
	for _, item := range []struct {
		label string
		value string
	}{
		{"Request", metadata.RequestKind},
		{"Codex thread", identifier(metadata.ThreadID)},
		{"Turn", identifier(metadata.TurnID)},
		{"Window", identifier(metadata.WindowID)},
		{"Agent", metadata.SubagentKind},
		{"Parent thread", identifier(metadata.ParentThreadID)},
		{"Parent turn", identifier(metadata.ParentTurnID)},
		{"Forked from", identifier(metadata.ForkedFromThreadID)},
	} {
		if item.value != "" {
			lines = append(lines, item.label+": "+item.value)
		}
	}
	return strings.Join(lines, "\n")
}

func shortKeySuffix(value string) string {
	if len(value) > 8 {
		return value[len(value)-8:]
	}
	return value
}

func dashboardCacheRate(usage responseUsage) string {
	if usage.InputTokens == 0 {
		return "--"
	}
	return formatDecimal(float64(usage.InputDetails.CachedTokens) * 100 / float64(usage.InputTokens))
}

func dashboardContextUsed(used, compactions int64) string {
	context := "--"
	if used > 0 {
		context = formatTokenCount(used)
	}
	if compactions > 0 {
		context += " (" + strconv.FormatInt(compactions, 10) + ")"
	}
	return context
}

func dashboardContextInfo(used, compactions int64) string {
	lines := make([]string, 0, 2)
	if used > 0 {
		lines = append(lines, "Latest response tokens: "+formatTokenCount(used))
	}
	lines = append(lines, "Compactions: "+strconv.FormatInt(compactions, 10))
	return strings.Join(lines, "\n")
}

func formatLatency(value time.Duration) string {
	if value <= 0 {
		return "--"
	}
	return value.Round(time.Millisecond).String()
}

func dashboardLatencyInfo(ttfb, total time.Duration) string {
	if ttfb <= 0 && total <= 0 {
		return ""
	}
	return "First byte: " + formatLatency(ttfb) + "\nTotal: " + formatLatency(total)
}

func dashboardResetInfo(now time.Time, credits []resetCreditStatsResponse) string {
	lines := make([]string, 0, len(credits))
	for _, credit := range credits {
		if credit.ExpiresAt == nil {
			lines = append(lines, "Does not expire")
		} else if credit.ExpiresAt.After(now) {
			lines = append(lines, "Expires in "+short(credit.ExpiresAt.Sub(now))+" at "+credit.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC"))
		} else {
			lines = append(lines, "Expired at "+credit.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC"))
		}
	}
	return strings.Join(lines, "\n")
}

func dashboardPlan(plan string) string {
	if plan == "self_serve_business_prolite" {
		return "business_prolite"
	}
	return plan
}

func dashboardStatus(status accountStatus) dashboardStatusView {
	switch status {
	case accountPaused:
		return dashboardStatusView{Mark: "⏸", Label: "paused"}
	case accountNeedsReauth:
		return dashboardStatusView{Mark: "✕", Label: "reauth"}
	case accountNotRouted:
		return dashboardStatusView{Mark: "○", Label: "not routed"}
	case accountCooling:
		return dashboardStatusView{Mark: "◐", Label: "cooling"}
	case accountChecking:
		return dashboardStatusView{Mark: "◌", Label: "checking"}
	case accountLive:
		return dashboardStatusView{Mark: "●", Label: "live"}
	case accountPriority:
		return dashboardStatusView{Mark: "◆", Label: "priority"}
	case accountCredits:
		return dashboardStatusView{Mark: "$", Label: "credits"}
	default:
		return dashboardStatusView{Label: string(status)}
	}
}

func dashboardAccountStatusInfo(now time.Time, account accountStatsResponse) string {
	switch account.Status {
	case accountCredits:
		return "Weekly quota exhausted; this account can use credits when no account with included quota is available."
	case accountNotRouted:
		return "This workspace plan is displayed here but excluded from routing."
	case accountCooling:
		if account.SpendControl != nil && account.SpendControl.Reached {
			return "Spend limit reached; routing resumes after usage polling reports available capacity."
		}
		return ""
	case accountPriority:
		if account.RoutingMode == routingModePriority {
			return "Manual priority for new connections."
		}
		return dashboardRoutingPriorityInfo(now, account.RoutingPriority)
	default:
		return ""
	}
}

func dashboardRoutingPriorityInfo(now time.Time, priority *routingPriorityStatsResponse) string {
	if priority == nil {
		return ""
	}
	return fmt.Sprintf(
		"Prioritized for new connections: a banked reset expires in %s; %s weekly capacity remains.",
		short(priority.ExpiresAt.Sub(now)),
		formatPercent(priority.RemainingPercent),
	)
}

func displayEventKind(kind string) string {
	if kind == eventFailover {
		return "connection retry"
	}
	return kind
}

func dashboardNumber(value int64) string {
	if value == 0 {
		return ""
	}
	return strconv.FormatInt(value, 10)
}

func formatModelCosts(costs []ModelCostSnapshot) string {
	lines := make([]string, 0, len(costs))
	for _, cost := range costs {
		model := cost.Model
		if model == "" {
			model = "unknown model"
		}
		price := formatAPIPrice(cost.APICostNanoDollars, cost.UnpricedResponses)
		if cost.UnpricedResponses > 0 {
			response := "responses"
			if cost.UnpricedResponses == 1 {
				response = "response"
			}
			price += fmt.Sprintf(" (%d unpriced %s)", cost.UnpricedResponses, response)
		}
		lines = append(lines, model+": "+price)
	}
	return strings.Join(lines, "\n")
}
