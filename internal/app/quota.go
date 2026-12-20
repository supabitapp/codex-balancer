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
	for _, account := range accounts {
		out.Accounts = append(out.Accounts, account.routingCandidate().quotaAccount(now))
	}
	writeJSON(w, http.StatusOK, out)
}

func (c routingCandidate) quotaAccount(now time.Time) quotaAccount {
	digest := sha256.Sum256([]byte("codex-balancer/quota/" + c.id))
	id := hex.EncodeToString(digest[:16])
	account := quotaAccount{ID: id, Label: "Codex " + id[:10], Windows: []quotaWindow{}}
	add := func(id, kind, label string, used float64, reset time.Time) {
		reset = reset.UTC()
		if reset.Year() > 9999 || reset.Year() < 0 {
			reset = time.Time{}
		}
		if math.IsNaN(used) || math.IsInf(used, 0) || (!reset.IsZero() && !reset.After(now)) {
			return
		}
		account.Windows = append(account.Windows, quotaWindow{
			ID: id, Kind: kind, Label: label, UsedPercent: min(max(used, 0), 100), ResetsAt: reset,
		})
	}
	const weekMinutes = 7 * 24 * 60
	const monthMinutes = 30 * 24 * 60
	addRateWindow := func(id string, w window, defaultMinutes int) {
		if !w.known() {
			return
		}
		if w.minutes <= 0 {
			w.minutes = defaultMinutes
		}
		switch {
		case w.minutes >= monthMinutes:
			add(id, "monthly", "Monthly", w.usedPercent, w.resetsAt)
		case w.minutes >= weekMinutes:
			add(id, "weekly", "Weekly", w.usedPercent, w.resetsAt)
		default:
			add(id, "session", "Session", w.usedPercent, w.resetsAt)
		}
	}
	primaryMinutes := 5 * 60
	switch strings.ToLower(strings.TrimSpace(c.plan)) {
	case "free", "go":
		primaryMinutes = monthMinutes
	}
	addRateWindow("primary", c.primary, primaryMinutes)
	addRateWindow("secondary", c.secondary, weekMinutes)
	if c.spendControl != nil && c.spendControl.IndividualLimit != nil {
		limit := c.spendControl.IndividualLimit
		var reset time.Time
		if limit.ResetAt > 0 {
			reset = time.Unix(limit.ResetAt, 0)
		}
		if limit.UsedPercent != nil {
			add("individual", "monthly", "Monthly credit limit", *limit.UsedPercent, reset)
		} else if limit.RemainingPercent != nil {
			add("individual", "monthly", "Monthly credit limit", 100-*limit.RemainingPercent, reset)
		}
	}
	return account
}
