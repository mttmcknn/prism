package plugins

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/himattm/prism/internal/cache"
	"github.com/himattm/prism/internal/plugin"
	"github.com/himattm/prism/internal/spend"
)

// spendRefreshInterval is how old the totals can get before the plugin starts an update.
const spendRefreshInterval = 20 * time.Second

// Claude Code shows a display name such as "Opus 4.6", not the model ID.
var claudeDisplayName = regexp.MustCompile(`(?i)claude|opus|sonnet|haiku|fable|mythos`)

// SpendPlugin shows Claude Code spend today, this month and all time. A detached
// `prism spend --update` computes the totals, so the status line never waits for the
// transcript scan.
type SpendPlugin struct {
	cache *cache.Cache

	// Tests replace these.
	store       func() (spend.Store, error)
	startUpdate func() error
	now         func() time.Time
}

func (p *SpendPlugin) Name() string {
	return "spend"
}

func (p *SpendPlugin) SetCache(c *cache.Cache) {
	p.cache = c
}

func (p *SpendPlugin) Execute(ctx context.Context, input plugin.Input) (string, error) {
	storeFn, startUpdate, now := spend.DefaultStore, startSpendUpdate, time.Now
	if p.store != nil {
		storeFn = p.store
	}
	if p.startUpdate != nil {
		startUpdate = p.startUpdate
	}
	if p.now != nil {
		now = p.now
	}
	store, err := storeFn()
	if err != nil {
		return "", nil
	}

	// Claude Code prices other providers' models at a Claude rate, so their session cost is not
	// real spend.
	model := input.Session.Model
	if model == "" || claudeDisplayName.MatchString(model) {
		_ = store.RecordSessionCost(input.Prism.SessionID, input.Session.CostUSD)
	}

	t := now()
	totals, written, ok := store.ReadTotals()
	if !ok || t.Sub(written) > spendRefreshInterval {
		startSpendUpdateOnce(store, startUpdate, t)
	}
	if !ok {
		return "", nil
	}
	return formatSpend(totals, t, input.Colors), nil
}

// startSpendUpdateOnce starts at most one update per refresh interval, for all sessions.
func startSpendUpdateOnce(store spend.Store, startUpdate func() error, now time.Time) {
	marker := filepath.Join(store.StateDir, "update.started")
	if info, err := os.Stat(marker); err == nil && now.Sub(info.ModTime()) < spendRefreshInterval {
		return
	}
	if err := os.MkdirAll(store.StateDir, 0o755); err != nil {
		return
	}
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		return
	}
	_ = os.Chtimes(marker, now, now)
	_ = startUpdate()
}

func startSpendUpdate() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "spend", "--update")
	// Detach, so that the update outlives this status line run.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// formatSpend hides the day and month totals of an earlier day or month until an update replaces them.
func formatSpend(t spend.Totals, now time.Time, colors map[string]string) string {
	today := now.Format("2006-01-02")
	label := func(s string) string { return colors["gray"] + s + colors["reset"] + " " }
	var parts []string
	if t.Date == today {
		parts = append(parts, label("today")+spend.Money(t.Today))
	}
	if strings.HasPrefix(t.Date, today[:8]) {
		parts = append(parts, label(t.MonthLabel)+spend.Money(t.Month))
	}
	parts = append(parts, label("all")+spend.Money(t.Lifetime))
	return strings.Join(parts, " ")
}
