package state

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConcurrentResetClaimsOnUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MutateAccounts(func([]Account) ([]Account, error) {
		return []Account{
			{ID: "live", RoutingMode: "normal"},
			{ID: "paused", RoutingMode: "normal", Paused: true},
			{ID: "expired", RoutingMode: "normal", Reauth: "expired"},
		}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("ALTER TABLE accounts DROP COLUMN last_reset_attempt_ns; PRAGMA user_version = 10"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	var servers sync.WaitGroup
	var claims atomic.Int32
	start := make(chan struct{})
	for range 8 {
		servers.Go(func() {
			<-start
			store, err := Open(path)
			if err != nil {
				t.Error(err)
				return
			}
			defer store.Close()
			for _, id := range []string{"paused", "expired"} {
				if ok, err := store.ClaimAutomaticReset(t.Context(), id, now, 5*time.Minute); err != nil || ok {
					t.Errorf("claim for %s = %v, %v", id, ok, err)
				}
			}
			ok, err := store.ClaimAutomaticReset(t.Context(), "live", now, 5*time.Minute)
			if err != nil {
				t.Error(err)
			}
			if ok {
				claims.Add(1)
			}
		})
	}
	close(start)
	servers.Wait()
	if got := claims.Load(); got != 1 {
		t.Fatalf("successful reset claims = %d, want one", got)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, elapsed := range []time.Duration{5*time.Minute - time.Nanosecond, 5 * time.Minute} {
		ok, err := store.ClaimAutomaticReset(t.Context(), "live", now.Add(elapsed), 5*time.Minute)
		if err != nil || ok != (elapsed == 5*time.Minute) {
			t.Errorf("claim after %s = %v, %v", elapsed, ok, err)
		}
	}
}
