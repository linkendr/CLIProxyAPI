package auth

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// adoptingAuthStore stands in for a store that finds newer credentials on disk: once
// armed, a save of login id replaces its tokens. onSave sees the auth as it is saved.
type adoptingAuthStore struct {
	id     string
	armed  bool
	saves  int
	onSave func(saved *Auth)
}

func (s *adoptingAuthStore) List(context.Context) ([]*Auth, error) { return nil, nil }

func (s *adoptingAuthStore) Delete(context.Context, string) error { return nil }

func (s *adoptingAuthStore) Save(_ context.Context, auth *Auth) (string, error) {
	if !s.armed || auth.ID != s.id {
		return "", nil
	}
	s.saves++
	if s.onSave != nil {
		s.onSave(auth.Clone())
	}
	metadata := CloneMetadata(auth.Metadata)
	metadata["access_token"], metadata["refresh_token"] = "at-disk", "rt-disk"
	auth.Metadata = metadata
	return "", nil
}

// hookCooldownStore calls onSave at each save of the cooldown states.
type hookCooldownStore struct{ onSave func() }

func (s *hookCooldownStore) Load(context.Context) ([]CooldownStateRecord, error) { return nil, nil }

func (s *hookCooldownStore) Save(context.Context, []CooldownStateRecord) error {
	if s.onSave != nil {
		s.onSave()
	}
	return nil
}

// adopting gives login id file tokens and a store that adopts newer ones once armed.
func (r *reserveRig) adopting(t *testing.T, id string) *adoptingAuthStore {
	t.Helper()
	store := &adoptingAuthStore{id: id}
	r.manager.SetStore(store)
	r.manager.mu.Lock()
	defer r.manager.mu.Unlock()
	r.manager.auths[id].Metadata = map[string]any{"access_token": "at-memory", "refresh_token": "rt-memory"}
	return store
}

func (r *reserveRig) requireAdopted(t *testing.T, id string, store *adoptingAuthStore) {
	t.Helper()
	r.manager.mu.RLock()
	defer r.manager.mu.RUnlock()
	if got := authAccessToken(r.manager.auths[id]); store.saves != 1 || got != "at-disk" {
		t.Fatalf("setup: saves = %d, access token = %q; want one save that adopts at-disk", store.saves, got)
	}
}

// A quota reset saves the credential with m.mu released, and the save can take over newer
// credentials from disk. The old reserve reading must be off the credential before that
// save, so neither the saved copy, the credential in memory nor the returned snapshot
// (which the scheduler takes) has it. The reading in the hold book is dropped once, after
// the locks: a newer reading that arrives next stays.
func TestResetQuotaWithAdoptedCredentialsDropsReserveReading(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "reserve.state")
	t.Setenv(quotaStateEnv, filepath.Join(t.TempDir(), "quota-state.json"))
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(func(gate *internalconfig.ReserveGateConfig) { gate.StateFile = stateFile }))
	store := rig.adopting(t, rig.a)
	cooldowns := &hookCooldownStore{}
	rig.manager.SetCooldownStateStore(cooldowns)
	rig.limitAt(t, rig.a, time.Now().Add(48*time.Hour).Truncate(time.Second))

	book := &rig.manager.reserveHolds
	inStateFile := func() bool {
		data, err := os.ReadFile(stateFile)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(string(data), rig.a)
	}
	if _, ok := book.reading(rig.a, "7d"); !ok || !inStateFile() {
		t.Fatal("setup: the 429 left no reserve reading in the book and its state file")
	}

	store.armed = true
	store.onSave = func(saved *Auth) {
		if reading, ok := latestReserveReading(saved, "7d"); ok {
			t.Errorf("the saved credential has the old reading %+v", reading)
		}
		rig.manager.mu.RLock()
		_, live := latestReserveReading(rig.manager.auths[rig.a], "7d")
		rig.manager.mu.RUnlock()
		if live {
			t.Error("during the save other requests can read the old reading from the credential")
		}
		if _, ok := book.reading(rig.a, "7d"); !ok {
			t.Error("the book dropped the reading before the save ended")
		}
	}
	newer := reserveReading{utilization: 0.12, resetAt: time.Now().Add(7 * 24 * time.Hour).Truncate(time.Second), observedAt: time.Now().Add(time.Second)}
	var arrive sync.Once
	arrived := false
	cooldowns.onSave = func() {
		arrive.Do(func() {
			arrived = true
			if reading, ok := book.reading(rig.a, "7d"); ok || inStateFile() {
				t.Errorf("after the locks the book or its state file still has the old reading (%+v)", reading)
			}
			book.merge(rig.a, "7d", newer)
		})
	}

	snapshot, _, err := rig.manager.ResetQuota(context.Background(), rig.a)
	if err != nil || snapshot == nil {
		t.Fatalf("ResetQuota = %v, %v", snapshot, err)
	}
	rig.requireAdopted(t, rig.a, store)
	if reading, ok := latestReserveReading(snapshot, "7d"); ok {
		t.Errorf("the returned snapshot has the old reading %+v", reading)
	}
	rig.manager.mu.RLock()
	_, live := latestReserveReading(rig.manager.auths[rig.a], "7d")
	rig.manager.mu.RUnlock()
	if live {
		t.Error("the credential in memory has the old reading")
	}
	if reading, ok := book.reading(rig.a, "7d"); !arrived || !ok || reading.utilization != newer.utilization {
		t.Errorf("reading after the reset = %+v, %v (newer one arrived: %v); want the newer one: the drop runs once", reading, ok, arrived)
	}
}

// markResult uses the same save. What the fork records with a result (the reserve reading
// of a Max login, the cooldown of a full Codex window) survives an adoption in that save.
func TestMarkResultWithAdoptedCredentialsKeepsQuotaRecords(t *testing.T) {
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	store := rig.adopting(t, rig.a)
	store.armed = true
	rig.limitAt(t, rig.a, time.Now().Add(48*time.Hour).Truncate(time.Second))
	rig.requireAdopted(t, rig.a, store)
	if reading, ok := rig.manager.reserveHolds.reading(rig.a, "7d"); !ok || reading.utilization != 1 || !rig.cooled(rig.a) {
		t.Errorf("Max login after the adoption: reading = %+v, %v, cooled = %v; want 1.0 and cooled", reading, ok, rig.cooled(rig.a))
	}

	store = rig.adopting(t, rig.codex)
	store.armed = true
	rig.serveCodex(codexWindowHeaders(100, 2*time.Hour, 40, 72*time.Hour))
	rig.requireAdopted(t, rig.codex, store)
	requireNear(t, "Codex cooldown after the adoption", rig.codexCooldownEnd(), time.Now().Add(2*time.Hour))
}
