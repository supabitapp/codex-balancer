package app

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"net/http"
	"strings"
	"time"
)

type quotaResponse struct {
	Version  int            `json:"version"`
	Accounts []quotaAccount `json:"accounts"`
}

type quotaAccount struct {
	ID      string        `json:"id"`
	Label   string        `json:"label"`
	Windows []quotaWindow `json:"windows"`
}

type quotaWindow struct {
	minutes     int
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	Label       string    `json:"label"`
	UsedPercent float64   `json:"usedPercent"`
	ResetsAt    time.Time `json:"resetsAt,omitzero"`
}

func (s *server) quota(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if _, authorized := s.authorizeAPIKey(r); !authorized {
		writeError(w, http.StatusUnauthorized, "missing or invalid bearer key")
		return
	}
	now := time.Now()
	accounts := s.pool.all()
	out := quotaResponse{Version: 1, Accounts: make([]quotaAccount, 0, len(accounts))}
	labelCounts := make(map[string]int, len(accounts))
	for _, account := range accounts {
		entry := account.routingCandidate().quotaAccount(now)
		if label := maskEmail(account.email()); label != "" && label != "***" {
			entry.Label = label
			labelCounts[label]++
		}
		out.Accounts = append(out.Accounts, entry)
	}
	for i := range out.Accounts {
		entry := &out.Accounts[i]
		if labelCounts[entry.Label] > 1 {
			entry.Label += "·" + entry.ID[:6]
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (c routingCandidate) quotaAccount(now time.Time) quotaAccount {
	digest := sha256.Sum256([]byte("codex-balancer/quota/" + c.id))
	id := hex.EncodeToString(digest[:16])
	return quotaAccount{ID: id, Label: "Codex " + id[:10], Windows: c.quotaWindows(now)}
}

const (
	fiveHourMinutes = 5 * 60
	weekMinutes     = 7 * 24 * 60
	monthMinutes    = 30 * 24 * 60
)

func (c routingCandidate) quotaWindows(now time.Time) []quotaWindow {
	windows := make([]quotaWindow, 0, 2)
	add := func(id, kind, label string, minutes int, used float64, reset time.Time) {
		reset = reset.UTC()
		if reset.Unix() <= 0 || reset.Year() > 9999 {
			reset = time.Time{}
		}
		if math.IsNaN(used) || math.IsInf(used, 0) || (!reset.IsZero() && !reset.After(now)) {
			return
		}
		reading := quotaWindow{
			ID: id, Kind: kind, Label: label, minutes: minutes,
			UsedPercent: min(max(used, 0), 100), ResetsAt: reset,
		}
		for i, existing := range windows {
			if existing.ID != id {
				continue
			}
			if existing.ResetsAt.IsZero() && !reset.IsZero() {
				windows[i] = reading
			}
			return
		}
		windows = append(windows, reading)
	}
	primaryMinutes := fiveHourMinutes
	switch strings.ToLower(strings.TrimSpace(c.plan)) {
	case "free", "go":
		primaryMinutes = monthMinutes
	}
	for _, position := range []struct {
		id             string
		window         window
		defaultMinutes int
	}{
		{"primary", c.primary, primaryMinutes},
		{"secondary", c.secondary, weekMinutes},
	} {
		w := position.window
		if !w.known() {
			continue
		}
		minutes := w.minutes
		if minutes <= 0 {
			minutes = position.defaultMinutes
		}
		switch {
		case minutes >= monthMinutes:
			add(position.id, "monthly", "Monthly", minutes, w.usedPercent, w.resetsAt)
		case minutes == weekMinutes:
			add("seven_day", "weekly", "Weekly", minutes, w.usedPercent, w.resetsAt)
		case minutes > weekMinutes:
			add(position.id, "weekly", "Weekly", minutes, w.usedPercent, w.resetsAt)
		case minutes == fiveHourMinutes:
			add("five_hour", "session", "5h", minutes, w.usedPercent, w.resetsAt)
		default:
			add(position.id, "session", "Session", minutes, w.usedPercent, w.resetsAt)
		}
	}
	if c.spendControl != nil && c.spendControl.IndividualLimit != nil {
		limit := c.spendControl.IndividualLimit
		used := limit.UsedPercent
		if used == nil && limit.RemainingPercent != nil {
			used = new(100 - *limit.RemainingPercent)
		}
		if used != nil {
			add("individual", "monthly", "Monthly credit limit", monthMinutes, *used, time.Unix(limit.ResetAt, 0))
		}
	}
	return windows
}
