package auth

import (
	"fmt"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// The reserve is one share of the week of all Max logins together: 1 - the limit for the
// time left to the next known reset of any login, placed on the logins that reset last. A
// login is held when all its headroom is reserve, and released at the first limit step
// that frees it, or at that next reset. With two equal logins 5% is 10 points of one.
func TestReserveGatePoolHolds(t *testing.T) {
	gate := compileReserveGate(reserveGateOn(nil))
	now := time.Date(2026, 11, 12, 14, 14, 0, 0, time.UTC)
	work := now.Add(8*time.Hour + 46*time.Minute)
	general := now.Add(26*time.Hour + 46*time.Minute)
	type want struct {
		held  bool
		until time.Time
	}
	for name, tt := range map[string]struct {
		now     time.Time
		entries []reservePoolEntry
		want    []want
	}{
		"earlier login spent while the later one holds the reserve": {
			now:     now,
			entries: []reservePoolEntry{{id: "work", weight: 1, headroom: 1 - 0.97, resetAt: work}, {id: "general", weight: 1, headroom: 1 - 0.92, resetAt: general}},
			want:    []want{{false, time.Time{}}, {true, work.Add(-6 * time.Hour)}},
		},
		"pool at the reserve holds every login until the 99% step": {
			now:     now,
			entries: []reservePoolEntry{{id: "work", weight: 1, headroom: 1 - 0.98, resetAt: work}, {id: "general", weight: 1, headroom: 1 - 0.92, resetAt: general}},
			want:    []want{{true, work.Add(-6 * time.Hour)}, {true, work.Add(-6 * time.Hour)}},
		},
		// An empty login stays held until its own reset whatever the reserve is.
		"near the next reset the reserve shrinks to 1%": {
			now:     work.Add(-5 * time.Hour),
			entries: []reservePoolEntry{{id: "work", weight: 1, headroom: 0, resetAt: work}, {id: "general", weight: 1, headroom: 1 - 0.96, resetAt: general}},
			want:    []want{{true, work}, {false, time.Time{}}},
		},
		"pool at the 1% reserve is held until the final hour": {
			now:     work.Add(-5 * time.Hour),
			entries: []reservePoolEntry{{id: "work", weight: 1, headroom: 0, resetAt: work}, {id: "general", weight: 1, headroom: 1 - 0.99, resetAt: general}},
			want:    []want{{true, work}, {true, work.Add(-time.Hour)}},
		},
		"empty pool is held until the next reset": {
			now:     work.Add(-30 * time.Minute),
			entries: []reservePoolEntry{{id: "work", weight: 1, headroom: 0, resetAt: work}, {id: "general", weight: 1, headroom: 0, resetAt: general}},
			want:    []want{{true, work}, {true, work}},
		},
		"final hour: nothing is reserve": {
			now:     work.Add(-30 * time.Minute),
			entries: []reservePoolEntry{{id: "work", weight: 1, headroom: 0, resetAt: work}, {id: "general", weight: 1, headroom: 1 - 0.99, resetAt: general}},
			want:    []want{{true, work}, {false, time.Time{}}},
		},
		"after the earlier reset the fresh login holds the reserve": {
			now:     work.Add(time.Minute),
			entries: []reservePoolEntry{{id: "work", weight: 1, headroom: 1, resetAt: work.Add(7 * 24 * time.Hour)}, {id: "general", weight: 1, headroom: 1 - 0.96, resetAt: general}},
			want:    []want{{false, time.Time{}}, {false, time.Time{}}},
		},
		"one login keeps the per-login rule": {
			now:     now,
			entries: []reservePoolEntry{{id: "work", weight: 1, headroom: 1 - 0.95, resetAt: work}},
			want:    []want{{true, work.Add(-6 * time.Hour)}},
		},
		"no known reset keeps the 5% with no known release": {
			now:     now,
			entries: []reservePoolEntry{{id: "a", weight: 1, headroom: 1 - 0.95}, {id: "b", weight: 1, headroom: 1 - 0.95}},
			want:    []want{{true, time.Time{}}, {true, time.Time{}}},
		},
		"an unknown reset holds the reserve before a known one": {
			now:     now,
			entries: []reservePoolEntry{{id: "known", weight: 1, headroom: 1 - 0.97, resetAt: general}, {id: "unknown", weight: 1, headroom: 1 - 0.90}},
			want:    []want{{false, time.Time{}}, {true, general.Add(-6 * time.Hour)}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := gate.poolHolds(tt.entries, tt.now)
			for i, w := range tt.want {
				if got[i].held != w.held || !got[i].until.Equal(w.until) {
					t.Fatalf("%s: hold %+v, want held %v until %v", tt.entries[i].id, got[i], w.held, w.until)
				}
			}
		})
	}
}

// Logins of different size: big's week is four times small's, so together they have 5
// weeks of small and the 5% reserve is 0.25 of small's week, 0.0625 of big's. The unit of
// the weights does not matter.
func TestReserveGatePoolHoldsWeighsLogins(t *testing.T) {
	gate := compileReserveGate(reserveGateOn(nil))
	now := time.Date(2026, 11, 12, 14, 0, 0, 0, time.UTC)
	day, week := now.Add(24*time.Hour), now.Add(6*24*time.Hour)
	near := now.Add(5 * time.Hour)
	for name, tt := range map[string]struct {
		bigUsed, smallUsed   float64
		bigReset, smallReset time.Time
		bigHeld, smallHeld   bool
	}{
		"big resets last and carries part of the reserve":    {0.95, 0.94, week, day, true, false},
		"big resets last, pool at the reserve":               {0.95, 0.95, week, day, true, true},
		"small resets last and carries what it has":          {0.98, 0.80, day, week, false, true},
		"small resets last, pool at the reserve":             {0.9875, 0.80, day, week, true, true},
		"small resets last and is big enough for all of it":  {0.99, 0.70, day, week, false, false},
		"near a reset 1% is 0.05 of small, 0.0125 of big":    {0.98, 1, week, near, false, true},
		"near a reset, pool at the 1% reserve":               {0.99, 1, week, near, true, true},
		"big empty still counts in the total":                {1, 0.75, week, day, true, true},
		"big empty, small has more than the reserve":         {1, 0.74, week, day, true, false},
		"small empty still counts in the total":              {0.9375, 1, week, day, true, true},
		"small empty, big has more than the reserve":         {0.93, 1, week, day, false, true},
		"an equal weight would leave room, the real one not": {0.99, 0.80, day, week, true, true},
	} {
		for _, unit := range []float64{1, 0.001, 3e9} {
			t.Run(fmt.Sprintf("%s/unit %g", name, unit), func(t *testing.T) {
				holds := gate.poolHolds([]reservePoolEntry{
					{id: "big", weight: 4 * unit, headroom: 1 - tt.bigUsed, resetAt: tt.bigReset},
					{id: "small", weight: unit, headroom: 1 - tt.smallUsed, resetAt: tt.smallReset},
				}, now)
				if holds[0].held != tt.bigHeld || holds[1].held != tt.smallHeld {
					t.Fatalf("held big %v, small %v; want %v, %v", holds[0].held, holds[1].held, tt.bigHeld, tt.smallHeld)
				}
			})
		}
	}
}

// One login is held at its own limit whatever its weight.
func TestReserveGateOneLoginIgnoresItsWeight(t *testing.T) {
	gate := compileReserveGate(reserveGateOn(nil))
	now := time.Date(2026, 11, 12, 14, 0, 0, 0, time.UTC)
	for _, weight := range []float64{1, 0.3, 7, 3e9} {
		for _, tt := range []struct {
			left time.Duration
			used float64
			held bool
		}{
			{24 * time.Hour, 0.94, false}, {24 * time.Hour, 0.95, true},
			{5 * time.Hour, 0.98, false}, {5 * time.Hour, 0.99, true},
			{30 * time.Minute, 0.99, false}, {30 * time.Minute, 1, true},
		} {
			entry := reservePoolEntry{id: "only", weight: weight, headroom: 1 - tt.used, resetAt: now.Add(tt.left)}
			if got := gate.poolHolds([]reservePoolEntry{entry}, now)[0].held; got != tt.held {
				t.Errorf("weight %v, %.0f%% used, reset in %v: held %v, want %v", weight, tt.used*100, tt.left, got, tt.held)
			}
		}
	}
}

// Through the manager: login-weights names a login by its auth index, a reload applies it,
// the state file reports the share, a login at a real limit keeps its weight in the total,
// and a disabled login leaves the pool with its weight.
func TestReserveGateLoginWeights(t *testing.T) {
	path := quotaStateTestFile(t)
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	served := func() bool {
		t.Helper()
		_, err := rig.pick(reserveTestUserKey, "", reserveTestClaudeModel)
		if err != nil {
			requireReserveHold(t, err)
		}
		return err == nil
	}
	aReset, bReset := time.Now().Add(26*time.Hour), time.Now().Add(72*time.Hour)
	rig.observe(t, rig.a, "7d", 0.99, aReset)
	rig.observe(t, rig.b, "7d", 0.80, bReset)
	if !served() {
		t.Fatal("equal logins with 21 points left must serve: the reserve is 10 points")
	}
	rig.manager.SetConfig(withReserveGate(&internalconfig.Config{}, reserveGateOn(func(gate *internalconfig.ReserveGateConfig) {
		gate.LoginWeights = map[string]float64{rig.index(rig.a): 4, "00000000deadbeef": 9}
	})))
	if served() {
		t.Fatal("a weighs 4: 0.24 of b's week is left and the reserve is 0.25 of it")
	}
	rig.manager.syncQuotaState(time.Now())
	doc, _ := readQuotaStateFile(t, path)
	if !doc.Reserve.Active || doc.Reserve.Size != 0.05 || len(doc.Reserve.On) != 2 {
		t.Fatalf("reserve = %+v, want 0.05 of the pool on both logins", doc.Reserve)
	}
	rig.observe(t, rig.b, "7d", 0.78, bReset)
	if !served() {
		t.Fatal("0.26 of b's week is left, above the reserve")
	}

	rig.limitAt(t, rig.a, aReset)
	if served() {
		t.Fatal("a is at a real limit: b's 0.22 is below the reserve of both logins")
	}
	rig.disable(t, rig.a)
	rig.observe(t, rig.b, "7d", 0.94, bReset)
	if !served() {
		t.Fatal("with a disabled the reserve is 5% of b")
	}
	rig.observe(t, rig.b, "7d", 0.95, bReset)
	if served() {
		t.Fatal("with a disabled b is held at 95%")
	}
}

// Through the manager: two logins above their own 90% still serve ordinary callers while
// together they have more than the 5% reserve, 10 points of one login. Once the pool is down to the reserve, every
// login is held and exempt callers keep it.
func TestReserveGatePoolServesUntilReserveLeft(t *testing.T) {
	forEachReserveRig(t, reserveGateOn(nil), func(t *testing.T, rig *reserveRig) {
		aReset := time.Now().Add(9 * time.Hour)
		rig.observe(t, rig.a, "7d", 0.97, aReset)
		rig.observe(t, rig.b, "7d", 0.92, time.Now().Add(26*time.Hour))
		if seen := rig.picked(t, reserveTestUserKey, 4); seen[rig.a]+seen[rig.b] != 4 {
			t.Fatalf("ordinary picks = %v, want Max logins: 11 points left are above the 10 of the reserve", seen)
		}

		rig.observe(t, rig.a, "7d", 0.98, aReset)
		_, err := rig.pick(reserveTestUserKey, "", reserveTestClaudeModel)
		requireReserveHold(t, err)
		// The reserve drops to 1% six hours before the earlier reset.
		requireRetryAfterNear(t, err, aReset.Add(-6*time.Hour))
		if seen := rig.picked(t, reserveTestExemptKey, 3); seen[rig.a]+seen[rig.b] != 3 {
			t.Fatalf("exempt picks = %v, want Max logins", seen)
		}
	})
}

// The book merges the readings of every login and stores the pool's hold of each.
func TestReserveGateBookEvaluatesThePool(t *testing.T) {
	gate := compileReserveGate(reserveGateOn(nil))
	var book reserveHoldBook
	now := time.Now()
	login := func(id string, utilization float64, reset time.Time) reserveLogin {
		l := reserveLogin{id: id}
		l.readings[0] = reserveReading{utilization: utilization, resetAt: reset, observedAt: now}
		l.ok[0] = true
		return l
	}
	accounts := book.evaluate(gate, now, []reserveLogin{
		login("work", 0.97, now.Add(9*time.Hour)),
		login("general", 0.92, now.Add(26*time.Hour)),
		{id: "fresh"},
	})
	if accounts["work"].held || !accounts["general"].held || accounts["fresh"].held {
		t.Fatalf("accounts = %+v, want only general held", accounts)
	}
	// The book keeps the readings: a later evaluation without live readings decides the same.
	again := book.evaluate(gate, now, []reserveLogin{{id: "work"}, {id: "general"}})
	if again["work"].held || !again["general"].held {
		t.Fatalf("accounts from the book = %+v, want only general held", again)
	}
	// A login at a real limit has no headroom whatever its reading says.
	limited := login("work", 0.50, now.Add(9*time.Hour))
	limited.atLimit = true
	if accounts := book.evaluate(gate, now, []reserveLogin{limited, {id: "general"}}); !accounts["work"].held || !accounts["general"].held {
		t.Fatalf("accounts = %+v, want both held: 8 points left are below the reserve", accounts)
	}
}
