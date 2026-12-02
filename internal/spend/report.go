package spend

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/himattm/prism/internal/fsutil"
)

// Totals is the spend that the status line shows. Date is the local day they were computed on.
type Totals struct {
	Date       string  `json:"date"`
	Today      float64 `json:"today"`
	Month      float64 `json:"month"`
	MonthLabel string  `json:"month_label"`
	Lifetime   float64 `json:"lifetime"`
	Since      string  `json:"since,omitempty"`
}

// AllDays returns the usage per day and model, with each session scaled to Claude Code's report.
func AllDays(index *Index) Days {
	days := Days{}
	mergeDays(days, index.Archived, 1)
	factors := sessionFactors(index)
	for _, entry := range index.Files {
		mergeDays(days, entry.Days, factorOf(factors, entry.Session))
	}
	return days
}

// Summarize returns the Claude spend today, this month and in all indexed history.
func Summarize(index *Index, now time.Time) Totals {
	today := now.Format("2006-01-02")
	t := Totals{Date: today, MonthLabel: now.Format("Jan")}
	for day, models := range AllDays(index) {
		cost := claudeCost(models)
		t.Lifetime += cost
		if day == today {
			t.Today = cost
		}
		if strings.HasPrefix(day, today[:8]) {
			t.Month += cost
		}
		if hasClaude(models) && (t.Since == "" || day < t.Since) {
			t.Since = day
		}
	}
	return t
}

func hasClaude(models map[string]Vec) bool {
	for model := range models {
		if IsClaude(model) {
			return true
		}
	}
	return false
}

func (s Store) writeTotals(t Totals) error {
	data, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return fsutil.SecureWriteFile(s.totalsPath(), data, 0o644)
}

// ReadTotals returns the last totals that an update wrote, and when it wrote them.
func (s Store) ReadTotals() (Totals, time.Time, bool) {
	var t Totals
	path := s.totalsPath()
	info, err := os.Stat(path)
	if err != nil {
		return t, time.Time{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &t) != nil || t.Date == "" {
		return t, time.Time{}, false
	}
	return t, info.ModTime(), true
}

// Money formats USD compactly: $4.81, $1,869, $12.3k.
func Money(x float64) string {
	switch {
	case x < 100:
		return "$" + strconv.FormatFloat(x, 'f', 2, 64)
	case x < 10000:
		return "$" + groupThousands(strconv.FormatFloat(x, 'f', 0, 64))
	default:
		whole, frac, _ := strings.Cut(strconv.FormatFloat(x/1000, 'f', 1, 64), ".")
		return "$" + groupThousands(whole) + "." + frac + "k"
	}
}

func groupThousands(digits string) string {
	var b strings.Builder
	for i, c := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// SessionCost is one session's Claude spend on one day.
type SessionCost struct {
	Session string  `json:"session"`
	Cost    float64 `json:"cost"`
	Title   string  `json:"title"`
	Project string  `json:"project"`
}

// SessionsOn returns the sessions with Claude spend on a day, most expensive first.
func (s Store) SessionsOn(index *Index, day string) []SessionCost {
	factors := sessionFactors(index)
	bySession := map[string]*SessionCost{}
	for _, entry := range index.Files {
		sc := bySession[entry.Session]
		if sc == nil {
			sc = &SessionCost{Session: entry.Session, Project: s.projectName(entry.Project)}
			bySession[entry.Session] = sc
		}
		if sc.Title == "" {
			sc.Title = entry.Title
		}
		if models, ok := entry.Days[day]; ok {
			sc.Cost += claudeCost(models) * factorOf(factors, entry.Session)
		}
	}
	var sessions []SessionCost
	for _, sc := range bySession {
		if sc.Cost > 0 {
			if sc.Title == "" {
				sc.Title = "(untitled)"
			}
			sessions = append(sessions, *sc)
		}
	}
	sort.Slice(sessions, func(i, j int) bool { return sessions[i].Cost > sessions[j].Cost })
	return sessions
}

// projectName shortens Claude Code's project folder name, such as "-Users-me-code-app", to
// the path under the home folder ("code-app").
func (s Store) projectName(project string) string {
	home := filepath.Dir(filepath.Dir(s.ProjectsDir))
	prefix := strings.NewReplacer("/", "-", ".", "-").Replace(home)
	name := strings.Trim(strings.TrimPrefix(project, prefix), "-")
	if name == "" {
		return "~"
	}
	return name
}

type modelCost struct {
	Model  string  `json:"model"`
	Cost   float64 `json:"cost"`
	Calls  int     `json:"calls"`
	Priced bool    `json:"priced"`
	Tokens float64 `json:"tokens"`
}

type dayCost struct {
	Date string  `json:"date"`
	Cost float64 `json:"cost"`
}

// Report writes the totals, the last nDays days, today's cost by model and today's top
// sessions, as text or JSON.
func (s Store) Report(w io.Writer, index *Index, nDays int, asJSON bool, now time.Time) error {
	totals := Summarize(index, now)
	days := AllDays(index)
	var daily []dayCost
	for i := nDays - 1; i >= 0; i-- {
		d := now.AddDate(0, 0, -i).Format("2006-01-02")
		daily = append(daily, dayCost{Date: d, Cost: claudeCost(days[d])})
	}
	prices := s.LoadPrices()
	var byModel []modelCost
	for model, v := range days[totals.Date] {
		byModel = append(byModel, modelCost{
			Model: model, Cost: v[Cost], Calls: int(v[Calls]), Priced: FindPrice(model, prices) != nil,
			Tokens: v[Input] + v[Output] + v[CacheRead] + v[CacheWrite],
		})
	}
	sort.Slice(byModel, func(i, j int) bool {
		if byModel[i].Cost != byModel[j].Cost {
			return byModel[i].Cost > byModel[j].Cost
		}
		return byModel[i].Tokens > byModel[j].Tokens
	})
	sessions := s.SessionsOn(index, totals.Date)

	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", " ")
		return enc.Encode(struct {
			Totals
			Daily         []dayCost     `json:"daily"`
			ModelsToday   []modelCost   `json:"models_today"`
			SessionsToday []SessionCost `json:"sessions_today"`
		}{totals, daily, byModel, sessions})
	}

	since := "-"
	if t, err := time.Parse("2006-01-02", totals.Since); err == nil {
		since = t.Format("Jan 2, 2006")
	}
	fmt.Fprintln(w, "Claude Code spend at API list prices, from ~/.claude/projects")
	fmt.Fprintln(w, "Transcripts miss some calls that Claude Code bills, such as compaction. A session")
	fmt.Fprintln(w, "without a cost report from the status line can show less than Claude Code's figure.")
	fmt.Fprintln(w)
	fmt.Fprintf(w, "  Today       %-15s %10s\n", now.Format("Mon Jan 2"), Money(totals.Today))
	fmt.Fprintf(w, "  This month  %-15s %10s\n", now.Format("January"), Money(totals.Month))
	fmt.Fprintf(w, "  All time    since %-9s %10s\n", since, Money(totals.Lifetime))

	top := 0.0
	for _, d := range daily {
		top = max(top, d.Cost)
	}
	if top == 0 {
		top = 1
	}
	fmt.Fprintf(w, "\nLast %d days\n", nDays)
	for _, d := range daily {
		t, _ := time.Parse("2006-01-02", d.Date)
		bar := strings.Repeat("█", int(d.Cost/top*30+0.5))
		fmt.Fprintf(w, "  %s  %10s  %s\n", t.Format("Mon Jan 02"), Money(d.Cost), bar)
	}

	var others []modelCost
	header := false
	for _, m := range byModel {
		if !IsClaude(m.Model) {
			others = append(others, m)
			continue
		}
		if !header {
			fmt.Fprintln(w, "\nToday by model")
			header = true
		}
		note := ""
		if !m.Priced {
			note = "  (no price in ~/.claude.json, counted as $0)"
		}
		fmt.Fprintf(w, "  %-28s %10s  %6s calls%s\n", m.Model, Money(m.Cost), groupThousands(strconv.Itoa(m.Calls)), note)
	}
	if len(sessions) > 0 {
		fmt.Fprintln(w, "\nTop sessions today")
		for i, sc := range sessions {
			if i == 8 {
				break
			}
			fmt.Fprintf(w, "  %10s  %-48s  %-30s  %s\n", Money(sc.Cost), truncate(sc.Title, 48), truncate(sc.Project, 30), truncate(sc.Session, 8))
		}
	}
	if len(others) > 0 {
		fmt.Fprintln(w, "\nNot in the totals (models from other providers, billed by them)")
		for _, m := range others {
			fmt.Fprintf(w, "  %-34s %8.1fM tokens  %6s calls\n", m.Model, m.Tokens/1e6, groupThousands(strconv.Itoa(m.Calls)))
		}
	}
	return nil
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}
