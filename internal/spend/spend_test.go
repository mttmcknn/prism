package spend

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// testPrices has the shape and some of the rates of Claude Code's additionalModelCostsCache.
const testPrices = `{
	"claude-opus-4-6": {
		"inputTokens": 4, "outputTokens": 20, "promptCacheWriteTokens": 5, "promptCacheWrite1hTokens": 8,
		"promptCacheReadTokens": 0.2, "webSearchRequests": 0.01,
		"fast": {"inputTokens": 8, "outputTokens": 40, "promptCacheWriteTokens": 10,
		         "promptCacheWrite1hTokens": 16, "promptCacheReadTokens": 0.4}
	},
	"claude-haiku-4-6": {
		"inputTokens": 0.1, "outputTokens": 0.5, "promptCacheWriteTokens": 0.125, "promptCacheWrite1hTokens": 0.2,
		"promptCacheReadTokens": 0.01, "webSearchRequests": 0.01,
		"longPrompt": {"abovePromptTokens": 100000, "inputTokens": 0.5, "outputTokens": 2.5,
		               "promptCacheWriteTokens": 0.625, "promptCacheWrite1hTokens": 1, "promptCacheReadTokens": 0.05}
	},
	"claude-haiku-4-5-20251001": {
		"inputTokens": 1, "outputTokens": 5, "promptCacheWriteTokens": 1.25, "promptCacheWrite1hTokens": 2,
		"promptCacheReadTokens": 0.1
	}
}`

const opus = "claude-opus-4-6"

type fixture struct {
	t     *testing.T
	store Store
	now   time.Time
	today string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	store := Store{
		ProjectsDir: filepath.Join(dir, ".claude", "projects"),
		ClaudeJSON:  filepath.Join(dir, ".claude.json"),
		StateDir:    filepath.Join(dir, ".claude", "prism-spend"),
	}
	if err := os.MkdirAll(filepath.Join(store.ProjectsDir, "-proj"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, store: store}
	f.writeClaudeJSON(`{"additionalModelCostsCache": ` + testPrices + `}`)
	y, m, d := time.Now().Date()
	f.now = time.Date(y, m, d, 12, 0, 0, 0, time.Local)
	f.today = f.now.Format("2006-01-02")
	return f
}

func (f *fixture) writeClaudeJSON(content string) {
	f.t.Helper()
	if err := os.WriteFile(f.store.ClaudeJSON, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// appendTo adds text to a transcript under the projects folder and returns its path.
func (f *fixture) appendTo(name, text string) string {
	f.t.Helper()
	path := filepath.Join(f.store.ProjectsDir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		f.t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString(text); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *fixture) update() *Index {
	f.t.Helper()
	index, err := f.store.Update(true, false, f.now)
	if err != nil {
		f.t.Fatalf("Update: %v", err)
	}
	return index
}

// todayVec returns today's usage of one model after an update.
func (f *fixture) todayVec(model string) Vec {
	f.t.Helper()
	return AllDays(f.update())[f.today][model]
}

func (f *fixture) recordLive(session string, cost float64) {
	f.t.Helper()
	live := filepath.Join(f.store.StateDir, "live")
	if err := os.MkdirAll(live, 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, session), []byte(fmt.Sprintf("%v\n", cost)), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

type line struct {
	id, request, model, timestamp string
	usage                         string
}

// assistant returns one transcript line of an API response.
func (f *fixture) assistant(l line) string {
	if l.request == "" {
		l.request = "req_" + l.id
	}
	if l.model == "" {
		l.model = opus
	}
	if l.timestamp == "" {
		l.timestamp = f.now.UTC().Format("2006-01-02T15:04:05.000Z")
	}
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"requestId":%q,"message":{"id":%q,"model":%q,"usage":%s}}`+"\n",
		l.timestamp, l.request, l.id, l.model, l.usage)
}

func assertNear(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}

// --- prices

func testPriceTable(t *testing.T) map[string]*Price {
	t.Helper()
	var prices map[string]*Price
	if err := json.Unmarshal([]byte(testPrices), &prices); err != nil {
		t.Fatal(err)
	}
	return prices
}

func TestCost(t *testing.T) {
	prices := testPriceTable(t)
	tests := []struct {
		name  string
		model string
		usage string
		want  float64
	}{
		{"cache writes split by TTL", opus,
			`{"cache_creation_input_tokens": 1000000, "cache_creation": {"ephemeral_1h_input_tokens": 400000, "ephemeral_5m_input_tokens": 600000}}`,
			0.6*5 + 0.4*8},
		{"cache write without TTL breakdown is 5m", opus, `{"cache_creation_input_tokens": 1000000}`, 5},
		{"cache read and output", opus, `{"cache_read_input_tokens": 1000000, "output_tokens": 1000000}`, 20.2},
		{"fast mode", opus, `{"output_tokens": 1000000, "speed": "fast"}`, 40},
		{"prompt at the long prompt limit", "claude-haiku-4-6", `{"input_tokens": 100000}`, 0.01},
		{"long prompt", "claude-haiku-4-6", `{"input_tokens": 150000}`, 0.075},
		{"web search", opus, `{"server_tool_use": {"web_search_requests": 3}}`, 0.03},
		{"unpriced model", "claude-sonnet-9", `{"input_tokens": 1000000}`, 0},
		{"non-Claude model", "deepseek/deepseek-v4", `{"input_tokens": 1000000}`, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var u Usage
			if err := json.Unmarshal([]byte(tt.usage), &u); err != nil {
				t.Fatal(err)
			}
			assertNear(t, "cost", UsageVector(u, FindPrice(tt.model, prices))[Cost], tt.want)
		})
	}
}

func TestFindPrice(t *testing.T) {
	prices := testPriceTable(t)
	tests := []struct {
		model string
		want  string // the price table key, or "" for no price
	}{
		{"claude-opus-4-6", "claude-opus-4-6"},
		{"anthropic/claude-opus-4.6", "claude-opus-4-6"},
		{"claude-haiku-4-5", "claude-haiku-4-5-20251001"},
		{"claude-opus-4-6-20260101", "claude-opus-4-6"},
		{"claude-haiku-4", ""},
		{"claude-opus-4-6-1", ""},
		{"claude-sonnet-9", ""},
		{"deepseek/deepseek-v4", ""},
	}
	for _, tt := range tests {
		got := FindPrice(tt.model, prices)
		if (tt.want == "" && got != nil) || (tt.want != "" && got != prices[tt.want]) {
			t.Errorf("FindPrice(%q) = %v, want the price of %q", tt.model, got, tt.want)
		}
	}
}

// --- one count per response

func TestUpdate_RepeatedLinesCountOnce(t *testing.T) {
	f := newFixture(t)
	f.appendTo("-proj/s1.jsonl", strings.Repeat(f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`}), 3))
	vec := f.todayVec(opus)
	if vec[Calls] != 1 {
		t.Errorf("calls = %v, want 1", vec[Calls])
	}
	assertNear(t, "cost", vec[Cost], 4)
}

func TestUpdate_LargestOutputCountWins(t *testing.T) {
	f := newFixture(t)
	f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"output_tokens": 8}`})+
		f.assistant(line{id: "m1", usage: `{"output_tokens": 280}`}))
	vec := f.todayVec(opus)
	if vec[Output] != 280 || vec[Calls] != 1 {
		t.Errorf("output, calls = %v, %v, want 280, 1", vec[Output], vec[Calls])
	}
	assertNear(t, "cost", vec[Cost], 280*20/1e6)
}

func TestUpdate_RepeatedLinesSplitAcrossUpdates(t *testing.T) {
	f := newFixture(t)
	f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"output_tokens": 8}`}))
	if got := f.todayVec(opus)[Output]; got != 8 {
		t.Fatalf("output after first update = %v, want 8", got)
	}
	f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"output_tokens": 280}`})+
		f.assistant(line{id: "m2", usage: `{"output_tokens": 1}`}))
	vec := f.todayVec(opus)
	if vec[Output] != 281 || vec[Calls] != 2 {
		t.Errorf("output, calls = %v, %v, want 281, 2", vec[Output], vec[Calls])
	}
}

func TestUpdate_SameMessageIDInNewRequestCountsAgain(t *testing.T) {
	f := newFixture(t)
	f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", request: "r1", usage: `{"output_tokens": 5}`})+
		f.assistant(line{id: "m1", request: "r2", usage: `{"output_tokens": 5}`}))
	if got := f.todayVec(opus)[Calls]; got != 2 {
		t.Errorf("calls = %v, want 2", got)
	}
}

func TestUpdate_ForkedSubagentCopyCountsOnce(t *testing.T) {
	f := newFixture(t)
	f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`}))
	f.appendTo("-proj/s1/subagents/agent-fork.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`})+
		f.assistant(line{id: "m2", usage: `{"input_tokens": 500000}`}))
	vec := f.todayVec(opus)
	if vec[Calls] != 2 {
		t.Errorf("calls = %v, want 2", vec[Calls])
	}
	assertNear(t, "cost", vec[Cost], 6)
}

func TestUpdate_ForkCopyIndexedBeforeParentCountsOnce(t *testing.T) {
	f := newFixture(t)
	f.appendTo("-proj/s1/subagents/agent-fork.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`}))
	f.update()
	f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`}))
	assertNear(t, "cost", f.todayVec(opus)[Cost], 4)
}

// Two forks can share a response where one fork kept only an early line of it. The order in
// which the files are read must not decide which output count is counted.
func TestUpdate_ForkCopiesOfOneResponseCountTheLargestOutput(t *testing.T) {
	tests := []struct {
		name          string
		first, second string // the output counts in agent-a, then in agent-b
	}{
		{"partial copy read first", "2", "2420"},
		{"full copy read first", "2420", "2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.appendTo("-proj/s1/subagents/agent-a.jsonl",
				f.assistant(line{id: "m1", usage: `{"cache_read_input_tokens": 100000, "output_tokens": ` + tt.first + `}`}))
			f.update()
			f.appendTo("-proj/s1/subagents/agent-b.jsonl",
				f.assistant(line{id: "m1", usage: `{"cache_read_input_tokens": 100000, "output_tokens": ` + tt.second + `}`}))
			vec := f.todayVec(opus)
			if vec[Output] != 2420 || vec[CacheRead] != 100000 || vec[Calls] != 1 {
				t.Errorf("output, cache read, calls = %v, %v, %v, want 2420, 100000, 1", vec[Output], vec[CacheRead], vec[Calls])
			}
			assertNear(t, "cost", vec[Cost], (100000*0.2+2420*20)/1e6)
		})
	}
}

func TestUpdate_SameResponseInTwoSessionsCountsInEach(t *testing.T) {
	f := newFixture(t)
	f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`}))
	f.appendTo("-proj/s2.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`}))
	assertNear(t, "cost", f.todayVec(opus)[Cost], 8)
}

func TestUpdate_OpenRouterClaudeNameIndexedAsClaude(t *testing.T) {
	f := newFixture(t)
	f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", model: "anthropic/claude-opus-4.6", usage: `{"input_tokens": 1000000}`}))
	assertNear(t, "cost", f.todayVec(opus)[Cost], 4)
}

func TestUpdate_NonClaudeModelsStayOutOfTotals(t *testing.T) {
	f := newFixture(t)
	f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", model: "deepseek/deepseek-v4", usage: `{"input_tokens": 1000000}`})+
		f.assistant(line{id: "m2", usage: `{"input_tokens": 1000000}`}))
	index := f.update()
	if got := AllDays(index)[f.today]["deepseek/deepseek-v4"][Input]; got != 1000000 {
		t.Errorf("deepseek input tokens = %v, want 1000000", got)
	}
	assertNear(t, "lifetime", Summarize(index, f.now).Lifetime, 4)
}

func TestUpdate_SyntheticMessagesIgnored(t *testing.T) {
	f := newFixture(t)
	f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", model: "<synthetic>", usage: `{"input_tokens": 5}`}))
	if days := AllDays(f.update()); len(days) != 0 {
		t.Errorf("days = %v, want none", days)
	}
}

// --- the index

func TestUpdate_ReadsOnlyAppendedLines(t *testing.T) {
	f := newFixture(t)
	path := f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`}))
	index := f.update()
	info, _ := os.Stat(path)
	if got := index.Files[path].Offset; got != info.Size() {
		t.Errorf("offset = %d, want the file size %d", got, info.Size())
	}
	f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m2", usage: `{"input_tokens": 500000}`}))
	assertNear(t, "cost", f.todayVec(opus)[Cost], 6)
}

func TestUpdate_IncompleteLineWaitsForNewline(t *testing.T) {
	f := newFixture(t)
	l := f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`})
	f.appendTo("-proj/s1.jsonl", l[:40])
	if vec := f.todayVec(opus); vec != (Vec{}) {
		t.Fatalf("usage of an incomplete line = %v, want none", vec)
	}
	f.appendTo("-proj/s1.jsonl", l[40:])
	assertNear(t, "cost", f.todayVec(opus)[Cost], 4)
}

func TestUpdate_DeletedTranscriptKeepsItsCost(t *testing.T) {
	f := newFixture(t)
	path := f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`}))
	f.update()
	os.Remove(path)
	index := f.update()
	if len(index.Files) != 0 {
		t.Errorf("files = %v, want none", index.Files)
	}
	assertNear(t, "lifetime", Summarize(index, f.now).Lifetime, 4)
}

func TestUpdate_RewrittenFileNotCountedTwice(t *testing.T) {
	f := newFixture(t)
	path := f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`})+
		f.assistant(line{id: "m2", usage: `{"input_tokens": 1}`}))
	f.update()
	os.WriteFile(path, []byte(f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`})), 0o644)
	assertNear(t, "cost", f.todayVec(opus)[Cost], 4)
}

func TestUpdate_RewrittenFileInForkedSessionCountsOnce(t *testing.T) {
	f := newFixture(t)
	path := f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`})+
		f.assistant(line{id: "m2", usage: `{"input_tokens": 1}`}))
	f.appendTo("-proj/s1/subagents/agent-fork.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`}))
	f.update()
	os.WriteFile(path, []byte(f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`})), 0o644)
	vec := f.todayVec(opus)
	if vec[Calls] != 1 {
		t.Errorf("calls = %v, want 1", vec[Calls])
	}
	assertNear(t, "cost", vec[Cost], 4)
}

func TestUpdate_DropsKeysOfDeletedSessions(t *testing.T) {
	f := newFixture(t)
	path := f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`}))
	if keys := f.update().Keys; len(keys["s1"]) != 1 {
		t.Fatalf("keys = %v, want one key for s1", keys)
	}
	os.Remove(path)
	if keys := f.update().Keys; len(keys) != 0 {
		t.Errorf("keys = %v, want none", keys)
	}
}

func TestUpdate_RebuildKeepsCostOfDeletedTranscripts(t *testing.T) {
	f := newFixture(t)
	path := f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`}))
	f.appendTo("-proj/s2.jsonl", f.assistant(line{id: "m2", usage: `{"input_tokens": 1000000}`}))
	f.update()
	os.Remove(path)
	f.update()
	index, err := f.store.Update(true, true, f.now)
	if err != nil {
		t.Fatal(err)
	}
	assertNear(t, "lifetime", Summarize(index, f.now).Lifetime, 8)
}

func TestUpdate_FormatChangeKeepsHistoryAndReadsTranscriptsAgain(t *testing.T) {
	f := newFixture(t)
	path := f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`}))
	info, _ := os.Stat(path)
	os.MkdirAll(f.store.StateDir, 0o755)
	// An older format: keys as a list, and an offset that says the transcript was read.
	old := fmt.Sprintf(`{"version": 0, "files": {%q: {"offset": %d, "session": "s1", "days": {}}},
		"keys": {"s1": ["abc"]},
		"archived": {"2026-10-01": {"claude-opus-4-6": [4, 1000000, 0, 0, 0, 1]}},
		"recorded": {"s0": 5}}`, path, info.Size())
	os.WriteFile(f.store.indexPath(), []byte(old), 0o644)
	index := f.update()
	if got := index.Archived["2026-10-01"][opus]; got != (Vec{4, 1000000, 0, 0, 0, 1}) {
		t.Errorf("archived = %v, want the old archived usage", got)
	}
	if index.Recorded["s0"] != 5 {
		t.Errorf("recorded = %v, want s0: 5", index.Recorded)
	}
	assertNear(t, "cost of the transcript today", AllDays(index)[f.today][opus][Cost], 4)
}

func TestUpdate_UnreadableIndexIsMovedAside(t *testing.T) {
	f := newFixture(t)
	os.MkdirAll(f.store.StateDir, 0o755)
	os.WriteFile(f.store.indexPath(), []byte("{not json"), 0o644)
	f.update()
	kept, _ := filepath.Glob(f.store.indexPath() + ".unreadable-*")
	if len(kept) != 1 {
		t.Errorf("moved-aside indexes = %v, want 1", kept)
	}
}

func TestUpdate_ReturnsErrLockedWhenNotWaiting(t *testing.T) {
	f := newFixture(t)
	os.MkdirAll(f.store.StateDir, 0o755)
	lock, err := os.OpenFile(filepath.Join(f.store.StateDir, "index.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Update(false, false, f.now); !errors.Is(err, ErrLocked) {
		t.Errorf("Update without waiting = %v, want ErrLocked", err)
	}
}

func TestUpdate_ParallelUpdatesCountEachResponseOnce(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 200; i++ {
		f.appendTo(fmt.Sprintf("-proj/s%d.jsonl", i%20), f.assistant(line{id: fmt.Sprintf("m%d", i), usage: `{"input_tokens": 10000}`}))
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(wait bool) {
			defer wg.Done()
			if _, err := f.store.Update(wait, false, f.now); err != nil && !errors.Is(err, ErrLocked) {
				t.Errorf("Update: %v", err)
			}
		}(i%2 == 0)
	}
	wg.Wait()
	assertNear(t, "lifetime", Summarize(f.update(), f.now).Lifetime, 200*0.04)
}

func TestSessionsOn_SubagentFilesJoinTheirSession(t *testing.T) {
	f := newFixture(t)
	f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`}))
	f.appendTo("-proj/s1/subagents/agent-a.jsonl", f.assistant(line{id: "m2", usage: `{"input_tokens": 1000000}`}))
	f.appendTo("-proj/s1.jsonl", `{"type":"ai-title","aiTitle":"Fix the thing"}`+"\n")
	sessions := f.store.SessionsOn(f.update(), f.today)
	if len(sessions) != 1 || sessions[0].Session != "s1" || sessions[0].Title != "Fix the thing" {
		t.Fatalf("sessions = %+v, want one session s1 titled \"Fix the thing\"", sessions)
	}
	assertNear(t, "session cost", sessions[0].Cost, 8)
}

func TestSummarize_TodayMonthLifetime(t *testing.T) {
	f := newFixture(t)
	f.now = time.Date(2026, 3, 15, 12, 0, 0, 0, time.Local)
	f.today = "2026-03-15"
	at := func(y int, m time.Month, d int) string {
		return time.Date(y, m, d, 12, 0, 0, 0, time.Local).UTC().Format(time.RFC3339)
	}
	f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`})+
		f.assistant(line{id: "m2", usage: `{"input_tokens": 1000000}`, timestamp: at(2026, 3, 1)})+
		f.assistant(line{id: "m3", usage: `{"input_tokens": 1000000}`, timestamp: at(2026, 2, 10)})+
		f.assistant(line{id: "m4", usage: `{"input_tokens": 1000000}`, timestamp: at(2025, 3, 15)}))
	s := Summarize(f.update(), f.now)
	assertNear(t, "today", s.Today, 4)
	assertNear(t, "month", s.Month, 8)
	assertNear(t, "lifetime", s.Lifetime, 16)
	if s.Since != "2025-03-15" || s.Date != "2026-03-15" || s.MonthLabel != "Mar" {
		t.Errorf("since, date, month label = %q, %q, %q, want 2025-03-15, 2026-03-15, Mar", s.Since, s.Date, s.MonthLabel)
	}
}

func TestLocalDay_UsesLocalTimeZone(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("no time zone data")
	}
	saved := time.Local
	time.Local = ny
	defer func() { time.Local = saved }()
	if got := localDay("2026-11-25T03:00:00.000Z"); got != "2026-11-24" {
		t.Errorf("localDay(03:00Z) = %s, want 2026-11-24", got)
	}
	if got := localDay("2026-11-25T05:00:00.000Z"); got != "2026-11-25" {
		t.Errorf("localDay(05:00Z) = %s, want 2026-11-25", got)
	}
}

// --- Claude Code's cost reports

func (f *fixture) writeTwoDays() {
	yesterday := f.now.AddDate(0, 0, -1).UTC().Format("2006-01-02T15:04:05.000Z")
	f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`, timestamp: yesterday})+
		f.assistant(line{id: "m2", usage: `{"input_tokens": 1000000}`}))
}

func TestRecordedCost_ScalesTheSession(t *testing.T) {
	f := newFixture(t)
	f.writeTwoDays()
	f.recordLive("s1", 10)
	index := f.update()
	yesterday := f.now.AddDate(0, 0, -1).Format("2006-01-02")
	assertNear(t, "yesterday", AllDays(index)[yesterday][opus][Cost], 5)
	s := Summarize(index, f.now)
	assertNear(t, "today", s.Today, 5)
	assertNear(t, "lifetime", s.Lifetime, 10)
	assertNear(t, "session today", f.store.SessionsOn(index, f.today)[0].Cost, 5)
}

func TestRecordedCost_IgnoredOutsideThePlausibleRange(t *testing.T) {
	tests := []struct {
		name     string
		recorded float64
	}{
		{"below the transcript cost", 2},
		{"over 1.5 times the transcript cost", 100},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.writeTwoDays()
			f.recordLive("s1", tt.recorded)
			assertNear(t, "lifetime", Summarize(f.update(), f.now).Lifetime, 8)
		})
	}
}

func TestRecordedCost_ClaudeJSONCountsClaudeModelsOnly(t *testing.T) {
	f := newFixture(t)
	f.writeTwoDays()
	f.writeClaudeJSON(`{"additionalModelCostsCache": ` + testPrices + `, "projects": {"/p": {
		"lastSessionId": "s1", "lastCost": 112, "lastModelUsage": {
			"claude-opus-4-6": {"costUSD": 11}, "claude-haiku-4-6": {"costUSD": 1}, "deepseek/deepseek-v4": {"costUSD": 100}}}}}`)
	assertNear(t, "lifetime", Summarize(f.update(), f.now).Lifetime, 12)
}

func TestRecordedCost_UsesTheLargerOfTheLiveAndClaudeJSONReports(t *testing.T) {
	tests := []struct {
		name             string
		live, claudeJSON float64
	}{
		{"live report larger", 11, 9},
		{"~/.claude.json report larger", 9, 11},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.writeTwoDays()
			f.recordLive("s1", tt.live)
			f.writeClaudeJSON(fmt.Sprintf(`{"additionalModelCostsCache": %s, "projects": {"/p": {
				"lastSessionId": "s1", "lastModelUsage": {"claude-opus-4-6": {"costUSD": %v}}}}}`, testPrices, tt.claudeJSON))
			assertNear(t, "lifetime", Summarize(f.update(), f.now).Lifetime, 11)
		})
	}
}

func TestRecordedCost_SurvivesLiveFileRemovalAndArchiving(t *testing.T) {
	f := newFixture(t)
	path := f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`}))
	f.recordLive("s1", 6)
	f.update()
	os.Remove(filepath.Join(f.store.StateDir, "live", "s1"))
	assertNear(t, "lifetime after the live file is gone", Summarize(f.update(), f.now).Lifetime, 6)
	os.Remove(path)
	assertNear(t, "lifetime after the transcript is gone", Summarize(f.update(), f.now).Lifetime, 6)
}

func TestRecordedCost_OtherSessionsNotScaled(t *testing.T) {
	f := newFixture(t)
	f.writeTwoDays()
	f.appendTo("-proj/s2.jsonl", f.assistant(line{id: "m3", usage: `{"input_tokens": 1000000}`}))
	f.recordLive("s1", 10)
	assertNear(t, "lifetime", Summarize(f.update(), f.now).Lifetime, 14)
}

func TestUpdate_RemovesLiveFilesIdleForAWeekAndKeepsTheirCost(t *testing.T) {
	f := newFixture(t)
	f.writeTwoDays()
	f.recordLive("s1", 10)
	old := f.now.Add(-8 * 24 * time.Hour)
	os.Chtimes(filepath.Join(f.store.StateDir, "live", "s1"), old, old)
	index := f.update()
	if _, err := os.Stat(filepath.Join(f.store.StateDir, "live", "s1")); !os.IsNotExist(err) {
		t.Errorf("live file of an idle session still exists (stat error %v)", err)
	}
	assertNear(t, "lifetime", Summarize(index, f.now).Lifetime, 10)
}

func TestRecordSessionCost(t *testing.T) {
	f := newFixture(t)
	if err := f.store.RecordSessionCost("abc-123", 3.214); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(f.store.StateDir, "live", "abc-123"))
	if err != nil || string(data) != "3.214\n" {
		t.Errorf("live file = %q (%v), want \"3.214\\n\"", data, err)
	}
	for _, id := range []string{"../x", "a/b", ""} {
		f.store.RecordSessionCost(id, 1)
	}
	entries, _ := os.ReadDir(filepath.Join(f.store.StateDir, "live"))
	if len(entries) != 1 {
		t.Errorf("live files = %d, want only abc-123", len(entries))
	}
}

// --- output

func TestMoney(t *testing.T) {
	tests := []struct {
		usd  float64
		want string
	}{
		{0, "$0.00"},
		{4.814, "$4.81"},
		{99.99, "$99.99"},
		{1869.4, "$1,869"},
		{9999.4, "$9,999"},
		{12345, "$12.3k"},
		{1234567, "$1,234.6k"},
	}
	for _, tt := range tests {
		if got := Money(tt.usd); got != tt.want {
			t.Errorf("Money(%v) = %q, want %q", tt.usd, got, tt.want)
		}
	}
}

func TestUpdate_WritesTotals(t *testing.T) {
	f := newFixture(t)
	f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`}))
	f.update()
	totals, _, ok := f.store.ReadTotals()
	if !ok || totals.Date != f.today {
		t.Fatalf("totals = %+v, %v, want totals for %s", totals, ok, f.today)
	}
	assertNear(t, "today", totals.Today, 4)
}

func TestReport_ShowsTotalsModelsAndTopSessions(t *testing.T) {
	f := newFixture(t)
	f.appendTo("-proj/s1.jsonl", f.assistant(line{id: "m1", usage: `{"input_tokens": 1000000}`})+
		f.assistant(line{id: "m2", model: "deepseek/deepseek-v4", usage: `{"input_tokens": 2000000}`})+
		`{"type":"ai-title","aiTitle":"Fix the thing"}`+"\n")
	var out bytes.Buffer
	if err := f.store.Report(&out, f.update(), 3, false, f.now); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Today       " + f.now.Format("Mon Jan 2"),
		"Last 3 days",
		"claude-opus-4-6                   $4.00       1 calls",
		"$4.00  Fix the thing",
		"deepseek/deepseek-v4                    2.0M tokens       1 calls",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report has no %q:\n%s", want, out.String())
		}
	}
}
