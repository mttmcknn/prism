package plugins

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/himattm/prism/internal/plugin"
	"github.com/himattm/prism/internal/spend"
)

type spendFixture struct {
	t       *testing.T
	store   spend.Store
	now     time.Time
	updates int
	plugin  *SpendPlugin
}

func newSpendFixture(t *testing.T) *spendFixture {
	t.Helper()
	dir := t.TempDir()
	f := &spendFixture{
		t: t,
		store: spend.Store{
			ProjectsDir: filepath.Join(dir, "projects"),
			ClaudeJSON:  filepath.Join(dir, ".claude.json"),
			StateDir:    filepath.Join(dir, "prism-spend"),
		},
		now: time.Date(2026, 3, 15, 12, 0, 0, 0, time.Local),
	}
	f.plugin = &SpendPlugin{
		store:       func() (spend.Store, error) { return f.store, nil },
		startUpdate: func() error { f.updates++; return nil },
		now:         func() time.Time { return f.now },
	}
	return f
}

// writeTotals saves totals as an update would have written them at writtenAt.
func (f *spendFixture) writeTotals(t spend.Totals, writtenAt time.Time) {
	f.t.Helper()
	os.MkdirAll(f.store.StateDir, 0o755)
	path := filepath.Join(f.store.StateDir, "totals.json")
	data, _ := json.Marshal(t)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		f.t.Fatal(err)
	}
	os.Chtimes(path, writtenAt, writtenAt)
}

func (f *spendFixture) execute(sessionID, model string, cost float64) string {
	f.t.Helper()
	out, err := f.plugin.Execute(context.Background(), plugin.Input{
		Prism:   plugin.PrismContext{SessionID: sessionID},
		Session: plugin.SessionContext{Model: model, CostUSD: cost},
	})
	if err != nil {
		f.t.Fatalf("Execute: %v", err)
	}
	return out
}

func march15Totals() spend.Totals {
	return spend.Totals{Date: "2026-03-15", Today: 4, Month: 1869.4, MonthLabel: "Mar", Lifetime: 12345}
}

func TestSpendPlugin_ShowsFreshTotalsWithoutAnUpdate(t *testing.T) {
	f := newSpendFixture(t)
	f.writeTotals(march15Totals(), f.now.Add(-5*time.Second))
	if got, want := f.execute("s1", "Opus 4.6", 1), "today $4.00 Mar $1,869 all $12.3k"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
	if f.updates != 0 {
		t.Errorf("updates started = %d, want 0", f.updates)
	}
}

func TestSpendPlugin_StartsOneUpdatePerIntervalWhenTotalsAreStale(t *testing.T) {
	f := newSpendFixture(t)
	f.writeTotals(march15Totals(), f.now.Add(-time.Minute))
	if got := f.execute("s1", "Opus 4.6", 1); got != "today $4.00 Mar $1,869 all $12.3k" {
		t.Errorf("output with stale totals = %q, want the stale totals", got)
	}
	f.now = f.now.Add(5 * time.Second)
	f.execute("s2", "Opus 4.6", 1)
	if f.updates != 1 {
		t.Errorf("updates started within one interval = %d, want 1", f.updates)
	}
	f.now = f.now.Add(spendRefreshInterval)
	f.execute("s1", "Opus 4.6", 1)
	if f.updates != 2 {
		t.Errorf("updates started after the interval = %d, want 2", f.updates)
	}
}

func TestSpendPlugin_StartsAnUpdateAndShowsNothingBeforeTheFirstTotals(t *testing.T) {
	f := newSpendFixture(t)
	if got := f.execute("s1", "Opus 4.6", 1); got != "" {
		t.Errorf("output = %q, want none", got)
	}
	if f.updates != 1 {
		t.Errorf("updates started = %d, want 1", f.updates)
	}
}

func TestSpendPlugin_HidesStaleDayAndMonth(t *testing.T) {
	tests := []struct {
		name string
		date string
		want string
	}{
		{"totals from yesterday", "2026-03-14", "Mar $1,869 all $12.3k"},
		{"totals from last month", "2026-02-28", "all $12.3k"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSpendFixture(t)
			totals := march15Totals()
			totals.Date = tt.date
			f.writeTotals(totals, f.now.Add(-time.Second))
			if got := f.execute("s1", "Opus 4.6", 1); got != tt.want {
				t.Errorf("output = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSpendPlugin_RecordsClaudeSessionCost(t *testing.T) {
	f := newSpendFixture(t)
	f.execute("abc-123", "Opus 4.6", 3.214)
	data, err := os.ReadFile(filepath.Join(f.store.StateDir, "live", "abc-123"))
	if err != nil || string(data) != "3.214\n" {
		t.Errorf("live file = %q (%v), want \"3.214\\n\"", data, err)
	}
}

func TestSpendPlugin_DoesNotRecordOtherProvidersModels(t *testing.T) {
	f := newSpendFixture(t)
	f.writeTotals(march15Totals(), f.now)
	if got := f.execute("abc-123", "deepseek/deepseek-v4", 111.7); got != "today $4.00 Mar $1,869 all $12.3k" {
		t.Errorf("output = %q, want the totals", got)
	}
	if _, err := os.Stat(filepath.Join(f.store.StateDir, "live")); !os.IsNotExist(err) {
		t.Errorf("live folder exists (stat error %v), want none", err)
	}
}

func TestSpendPlugin_DoesNotRecordAnUnsafeSessionID(t *testing.T) {
	f := newSpendFixture(t)
	f.execute("../x", "Opus 4.6", 1)
	if _, err := os.Stat(filepath.Join(f.store.StateDir, "live")); !os.IsNotExist(err) {
		t.Errorf("live folder exists (stat error %v), want none", err)
	}
}

func TestSpendPlugin_IsRegistered(t *testing.T) {
	if NewRegistry().Get("spend") == nil {
		t.Error(`NewRegistry().Get("spend") = nil, want the spend plugin`)
	}
}
