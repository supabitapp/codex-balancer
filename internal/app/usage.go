package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

var accountAPIBaseURL = "https://chatgpt.com/backend-api/wham"

const (
	urgentUsageRefreshInterval   = 2 * time.Minute
	accountDetailRefreshInterval = time.Hour
	resetRedemptionLead          = 5 * time.Minute
)

type usagePayload struct {
	PlanType  string `json:"plan_type"`
	RateLimit struct {
		LimitReached    *bool       `json:"limit_reached"`
		PrimaryWindow   usageWindow `json:"primary_window"`
		SecondaryWindow usageWindow `json:"secondary_window"`
	} `json:"rate_limit"`
	RateLimitResetCredits *struct {
		AvailableCount int64 `json:"available_count"`
	} `json:"rate_limit_reset_credits"`
	SpendControl *spendControlPayload `json:"spend_control"`
	Credits      *creditsPayload      `json:"credits"`
}

type creditsPayload struct {
	HasCredits          bool   `json:"has_credits"`
	Unlimited           bool   `json:"unlimited"`
	OverageLimitReached bool   `json:"overage_limit_reached"`
	Balance             string `json:"balance"`
}

func (c *creditsPayload) spendable() bool {
	if c == nil || c.OverageLimitReached {
		return false
	}
	if c.Unlimited {
		return true
	}
	if !c.HasCredits {
		return false
	}
	balance, err := strconv.ParseFloat(strings.TrimSpace(c.Balance), 64)
	return err == nil && balance > 0 && !math.IsInf(balance, 0)
}

func cloneCredits(value *creditsPayload) *creditsPayload {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

type spendControlPayload struct {
	Reached         bool               `json:"reached"`
	IndividualLimit *spendControlLimit `json:"individual_limit"`
}

type spendControlLimit struct {
	Source            string   `json:"source"`
	Limit             string   `json:"limit"`
	Used              string   `json:"used"`
	Remaining         string   `json:"remaining"`
	UsedPercent       *float64 `json:"used_percent"`
	RemainingPercent  *float64 `json:"remaining_percent"`
	ResetAfterSeconds int64    `json:"reset_after_seconds"`
	ResetAt           int64    `json:"reset_at"`
}

func spendLimitReached(control *spendControlPayload) bool {
	return control != nil && control.Reached
}

func cloneSpendControl(value *spendControlPayload) *spendControlPayload {
	if value == nil {
		return nil
	}
	cloned := *value
	if value.IndividualLimit != nil {
		limit := *value.IndividualLimit
		if value.IndividualLimit.UsedPercent != nil {
			used := *value.IndividualLimit.UsedPercent
			limit.UsedPercent = &used
		}
		if value.IndividualLimit.RemainingPercent != nil {
			remaining := *value.IndividualLimit.RemainingPercent
			limit.RemainingPercent = &remaining
		}
		cloned.IndividualLimit = &limit
	}
	return &cloned
}

func (p usagePayload) bankedResets() *int64 {
	if p.RateLimitResetCredits == nil {
		return nil
	}
	return &p.RateLimitResetCredits.AvailableCount
}

type usageWindow struct {
	UsedPercent        *float64 `json:"used_percent"`
	ResetAt            int64    `json:"reset_at"`
	LimitWindowSeconds int      `json:"limit_window_seconds"`
}

type resetCreditsPayload struct {
	Credits        []resetCredit `json:"credits"`
	AvailableCount int64         `json:"available_count"`
}

type resetCredit struct {
	ID          string     `json:"id"`
	ResetType   string     `json:"reset_type"`
	Status      string     `json:"status"`
	ExpiresAt   *time.Time `json:"expires_at"`
	Title       string     `json:"title"`
	Description string     `json:"description"`
}

func (c resetCredit) available() bool {
	return c.ResetType == "codex_rate_limits" && c.Status == "available"
}

type consumeResetCreditRequest struct {
	RedeemRequestID string `json:"redeem_request_id"`
	CreditID        string `json:"credit_id"`
}

type consumeResetCreditResponse struct {
	Code         string `json:"code"`
	WindowsReset int64  `json:"windows_reset"`
}

func (u usageWindow) window(fetchedAt time.Time) window {
	if u.UsedPercent == nil {
		return window{}
	}
	w := window{
		usedPercent: *u.UsedPercent,
		minutes:     u.LimitWindowSeconds / 60,
		seenAt:      fetchedAt,
	}
	if u.ResetAt > 0 {
		w.resetsAt = time.Unix(u.ResetAt, 0)
	}
	return w
}

func (s *server) pollUsage(ctx context.Context, account *Account) error {
	started := time.Now()
	resp, err := s.doAccountRequest(ctx, account, http.MethodGet, accountAPIBaseURL+"/usage", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("usage returned %s", resp.Status)
	}

	var payload usagePayload
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return err
	}
	if account.adoptUsage(started, payload) {
		s.log.Info("account stopped accepting new websockets", "account", account.id(), "source", "usage_poll")
	}
	var limitReached any
	if payload.RateLimit.LimitReached != nil {
		limitReached = *payload.RateLimit.LimitReached
	}
	attrs := []any{"reported_limit_reached", limitReached}
	attrs = append(attrs, routingLogAttrs(account.routingCandidate(), time.Now())...)
	s.log.Debug("usage polled", attrs...)
	return nil
}

func (s *server) pollResetCredits(ctx context.Context, account *Account) ([]resetCredit, error) {
	started := time.Now()
	resp, err := s.doAccountRequest(ctx, account, http.MethodGet, accountAPIBaseURL+"/rate-limit-reset-credits", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("reset credits returned %s", resp.Status)
	}
	var payload resetCreditsPayload
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	account.adoptResetCredits(started, payload.AvailableCount, payload.Credits)
	return payload.Credits, nil
}

func (s *server) doAccountRequest(ctx context.Context, account *Account, method, endpoint string, body []byte) (*http.Response, error) {
	canReauth := true
	if account.refreshDue(time.Now()) {
		if err := s.reauthorize(account); err != nil {
			return nil, err
		}
		canReauth = false
	}
	for ; ; canReauth = false {
		req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		account.mu.Lock()
		token := account.AccessToken
		account.mu.Unlock()
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("chatgpt-account-id", account.id())
		if len(body) > 0 {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := s.client.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusUnauthorized || !canReauth {
			return resp, nil
		}
		resp.Body.Close()
		if err := s.reauthorize(account); err != nil {
			return nil, err
		}
	}
}

// A zero lead allows any unexpired credit, with undated credits ordered last.
func nextResetCredit(credits []resetCredit, now time.Time, lead time.Duration) (resetCredit, bool) {
	deadline := now.Add(lead)
	var next resetCredit
	found := false
	for _, credit := range credits {
		if credit.ID == "" || !credit.available() {
			continue
		}
		if credit.ExpiresAt != nil && !credit.ExpiresAt.After(now) {
			continue
		}
		if lead > 0 && (credit.ExpiresAt == nil || credit.ExpiresAt.After(deadline)) {
			continue
		}
		if !found || resetCreditExpiresBefore(credit, next) {
			next = credit
			found = true
		}
	}
	return next, found
}

func resetCreditExpiresBefore(credit, other resetCredit) bool {
	return credit.ExpiresAt != nil && (other.ExpiresAt == nil || credit.ExpiresAt.Before(*other.ExpiresAt))
}

func expiringResetCredit(credits []resetCredit, now time.Time) (resetCredit, bool) {
	return nextResetCredit(credits, now, resetPriorityLead)
}

func (s *server) consumeResetCredit(ctx context.Context, account *Account, requestedID string) (consumeResetCreditResponse, string, error) {
	credits, err := s.pollResetCredits(ctx, account)
	if err != nil {
		return consumeResetCreditResponse{}, "", err
	}
	now := time.Now()
	var interval time.Duration
	if requestedID == "" {
		interval = resetRedemptionLead
	} else {
		credits = slices.DeleteFunc(credits, func(c resetCredit) bool { return c.ID != requestedID })
	}
	credit, ok := nextResetCredit(credits, now, interval)
	if !ok {
		return consumeResetCreditResponse{}, "", nil
	}
	claimed, err := s.pool.store.raw.ClaimReset(ctx, account.id(), now, interval)
	if err != nil || !claimed {
		return consumeResetCreditResponse{}, "", err
	}

	body, err := json.Marshal(consumeResetCreditRequest{
		RedeemRequestID: credit.ID,
		CreditID:        credit.ID,
	})
	if err != nil {
		return consumeResetCreditResponse{}, credit.ID, err
	}
	resp, err := s.doAccountRequest(ctx, account, http.MethodPost, accountAPIBaseURL+"/rate-limit-reset-credits/consume", body)
	if err != nil {
		return consumeResetCreditResponse{}, credit.ID, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return consumeResetCreditResponse{}, credit.ID, fmt.Errorf("reset credit consume returned %s", resp.Status)
	}

	var result consumeResetCreditResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return consumeResetCreditResponse{}, credit.ID, err
	}
	switch result.Code {
	case "reset", "nothing_to_reset", "no_credit", "already_redeemed":
		return result, credit.ID, nil
	default:
		return consumeResetCreditResponse{}, credit.ID, fmt.Errorf("reset credit consume returned code %q", result.Code)
	}
}

func (s *server) refreshAfterReset(ctx context.Context, account *Account, code string) error {
	if code == "reset" {
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	usageErr := s.pollUsage(ctx, account)
	_, creditsErr := s.pollResetCredits(ctx, account)
	return errors.Join(usageErr, creditsErr)
}

func (s *server) redeemExpiringReset(ctx context.Context, account *Account) {
	if !account.resetMu.TryLock() {
		return
	}
	defer account.resetMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	id := account.id()
	result, selected, err := s.consumeResetCredit(ctx, account, "")
	if err != nil {
		s.log.Warn("automatic reset failed", "account", id, "error", err)
		s.stats.note("automatic reset failed", id, err.Error())
		return
	}
	if selected == "" {
		return
	}
	s.log.Info("automatic reset", "account", id, "outcome", result.Code, "windows_reset", result.WindowsReset)
	s.stats.note("automatic reset", id, result.Code)
	if err := s.refreshAfterReset(ctx, account, result.Code); err != nil {
		s.log.Warn("refresh after automatic reset failed", "account", id, "error", err)
		s.stats.note("refresh after automatic reset failed", id, err.Error())
	}
}

func (s *server) reauthorize(account *Account) error {
	if !s.refreshed(account, account.id()) {
		return fmt.Errorf("account %s needs reauth", account.id())
	}
	return nil
}

func (a *Account) adoptUsage(started time.Time, payload usagePayload) (becameSpent bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if started.Before(a.usageFetchedAt) {
		return false
	}
	a.usageFetchedAt = started
	a.spendControl = cloneSpendControl(payload.SpendControl)
	a.credits = cloneCredits(payload.Credits)
	a.creditsRejected = false
	if payload.PlanType != "" {
		a.planType = payload.PlanType
	}
	primary := payload.RateLimit.PrimaryWindow.window(started)
	secondary := payload.RateLimit.SecondaryWindow.window(started)
	if primary.known() {
		a.primary = primary
	}
	if secondary.known() {
		a.secondary = secondary
	}
	if banked := payload.bankedResets(); banked != nil && !started.Before(a.resetCredits.fetchedAt) && (!a.resetCredits.known || a.resetCredits.count != *banked) {
		a.resetCredits = resetCreditState{known: true, count: *banked}
	}
	if payload.RateLimit.LimitReached != nil && *payload.RateLimit.LimitReached {
		becameSpent = !a.spent
		a.spent = true
		return becameSpent
	}
	if (a.primary.known() || a.secondary.known()) && a.pressure() < 100 && !spendLimitReached(a.spendControl) {
		a.spent = false
	}
	return false
}

func (a *Account) adoptResetCredits(fetchedAt time.Time, count int64, credits []resetCredit) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if fetchedAt.Before(a.resetCredits.fetchedAt) {
		return
	}
	a.resetCredits = resetCreditState{
		fetchedAt: fetchedAt,
		known:     true,
		count:     count,
		details:   append([]resetCredit(nil), credits...),
	}
}

func (a *Account) pollsDue(now time.Time, every time.Duration) (usage, resetCredits bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	usageEvery := every
	if a.spent || spendLimitReached(a.spendControl) || now.Before(a.cooldown) || a.pressure() >= 95 {
		usageEvery = min(usageEvery, urgentUsageRefreshInterval)
	}
	usage = a.usageFetchedAt.IsZero() || now.Sub(a.usageFetchedAt) >= usageEvery
	resetCredits = a.resetCredits.fetchedAt.IsZero() || now.Sub(a.resetCredits.fetchedAt) >= accountDetailRefreshInterval
	return usage, resetCredits
}

func (s *server) pollAccountData(ctx context.Context, every time.Duration, polled chan<- struct{}) {
	force := every == 0
	for _, account := range s.pool.all() {
		if account.needsReauth() {
			continue
		}
		poll := func(due bool, kind string, run func() error) bool {
			if due {
				if err := run(); err != nil && ctx.Err() == nil {
					message := kind + " poll failed"
					s.log.Warn(message, "account", account.id(), "error", err)
					s.stats.note(message, account.id(), err.Error())
				}
			}
			return ctx.Err() == nil
		}
		usageDue, resetCreditsDue := true, true
		if !force {
			usageDue, resetCreditsDue = account.pollsDue(time.Now(), every)
		}
		if !poll(usageDue, "usage", func() error { return s.pollUsage(ctx, account) }) {
			return
		}
		if account.needsReauth() {
			continue
		}
		if !force {
			_, resetCreditsDue = account.pollsDue(time.Now(), every)
		}
		if !poll(resetCreditsDue, "reset credits", func() error {
			credits, err := s.pollResetCredits(ctx, account)
			if len(credits) > 0 {
				select {
				case polled <- struct{}{}:
				default:
				}
			}
			return err
		}) {
			return
		}
	}
}

func (s *server) startUsagePolling(ctx context.Context, every time.Duration) {
	if every <= 0 {
		s.pollAccountData(ctx, 0, nil)
		return
	}
	polled := make(chan struct{}, 1)
	go s.watchExpiringResets(ctx, polled)
	s.pollAccountData(ctx, 0, polled)
	go func() {
		ticker := time.NewTicker(min(every, urgentUsageRefreshInterval))
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.pollAccountData(ctx, every, polled)
				select {
				case polled <- struct{}{}:
				default:
				}
			}
		}
	}()
}

func (s *server) watchExpiringResets(ctx context.Context, polled <-chan struct{}) {
	for ctx.Err() == nil {
		var next time.Time
		for _, account := range s.pool.all() {
			if account.paused() || account.needsReauth() {
				continue
			}
			_, credits, _ := account.bankedResets()
			now := time.Now()
			credit, ok := nextResetCredit(credits, now, 0)
			if !ok || credit.ExpiresAt == nil {
				continue
			}
			due := credit.ExpiresAt.Add(-resetRedemptionLead)
			if !due.After(now) {
				last, err := s.pool.store.raw.LastResetAttempt(ctx, account.id())
				if err != nil {
					s.log.Warn("could not check last reset", "account", account.id(), "error", err)
					continue
				}
				due = last.Add(resetRedemptionLead)
				if !due.After(now) {
					go s.redeemExpiringReset(ctx, account)
					continue
				}
			}
			if next.IsZero() || due.Before(next) {
				next = due
			}
		}
		var resetDue <-chan time.Time
		if !next.IsZero() {
			resetDue = time.After(time.Until(next))
		}
		select {
		case <-ctx.Done():
			return
		case <-resetDue:
		case <-polled:
		}
	}
}
