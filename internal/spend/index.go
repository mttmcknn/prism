// Package spend computes Claude Code spend from the session transcripts in ~/.claude/projects.
//
// Costs use the price table that Claude Code caches in ~/.claude.json. Transcripts do not log
// every call that Claude Code bills (compaction, for example), so where Claude Code reported a
// session's cost, that session's transcript cost is scaled up to the report. Once a transcript
// is indexed, its cost stays in the index after Claude Code deletes the file.
package spend

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/himattm/prism/internal/fsutil"
)

const (
	indexVersion = 1

	// The calls missing from transcripts measured 0-29% of a session. A larger ratio means the
	// record holds usage that is not Claude's (Claude Code prices other providers' models at a
	// Claude rate), so the transcript cost is kept.
	maxFactor = 1.5

	liveMaxAge = 7 * 24 * time.Hour
)

// Positions in a Vec.
const (
	Cost = iota
	Input
	Output
	CacheRead
	CacheWrite
	Calls
)

// Vec holds cost in USD, token counts and the number of calls.
type Vec [6]float64

// Days maps a local date (2006-01-02) to model to usage.
type Days map[string]map[string]Vec

// ErrLocked means that another process is updating the index.
var ErrLocked = errors.New("spend: another update is running")

var safeSessionID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Index is the saved state of the transcript scan.
type Index struct {
	Version int                   `json:"version"`
	Files   map[string]*FileEntry `json:"files"`
	// Keys holds, per session, the output count already counted for each response, from any
	// file of the session.
	Keys map[string]map[string]float64 `json:"keys"`
	// Archived holds the cost of transcripts that no longer exist.
	Archived Days `json:"archived"`
	// Recorded holds the session costs that Claude Code reported, in USD.
	Recorded map[string]float64 `json:"recorded"`
}

// FileEntry is the scan state and usage of one transcript file.
type FileEntry struct {
	Offset  int64  `json:"offset"`
	Project string `json:"project"`
	Session string `json:"session"`
	Title   string `json:"title,omitempty"`
	Days    Days   `json:"days"`
}

// Store locates the transcripts, Claude Code's settings file and the spend state.
type Store struct {
	ProjectsDir string
	ClaudeJSON  string
	StateDir    string
}

// DefaultStore uses ~/.claude/projects, ~/.claude.json and ~/.claude/prism-spend.
func DefaultStore() (Store, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Store{}, err
	}
	return Store{
		ProjectsDir: filepath.Join(home, ".claude", "projects"),
		ClaudeJSON:  filepath.Join(home, ".claude.json"),
		StateDir:    filepath.Join(home, ".claude", "prism-spend"),
	}, nil
}

func (s Store) indexPath() string  { return filepath.Join(s.StateDir, "index.json") }
func (s Store) totalsPath() string { return filepath.Join(s.StateDir, "totals.json") }
func (s Store) liveDir() string    { return filepath.Join(s.StateDir, "live") }

func emptyIndex() *Index {
	return &Index{
		Version:  indexVersion,
		Files:    map[string]*FileEntry{},
		Keys:     map[string]map[string]float64{},
		Archived: Days{},
		Recorded: map[string]float64{},
	}
}

// Update indexes new transcript lines, saves the index and writes totals.json.
// With wait false, it returns ErrLocked at once when another update holds the lock.
// With rebuild true, it reads every transcript again and keeps the costs of deleted
// transcripts and Claude Code's reports.
func (s Store) Update(wait, rebuild bool, now time.Time) (*Index, error) {
	if err := os.MkdirAll(s.StateDir, 0o755); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(s.StateDir, "index.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(lock.Fd()), how); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}

	index, err := s.loadIndex()
	if err != nil {
		return nil, err
	}
	if rebuild {
		index.Files = map[string]*FileEntry{}
		index.Keys = map[string]map[string]float64{}
	}
	settings := s.readClaudeJSON()
	for sid, cost := range s.reportedCosts(settings) {
		if cost > index.Recorded[sid] {
			index.Recorded[sid] = cost
		}
	}
	s.removeOldLiveFiles(now)

	sizes := map[string]int64{}
	_ = filepath.WalkDir(s.ProjectsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".jsonl") {
			return nil
		}
		if info, err := d.Info(); err == nil {
			sizes[path] = info.Size()
		}
		return nil
	})
	// A file that shrank was rewritten. Its responses are in the session's keys, so read every
	// file of that session again.
	rewritten := map[string]bool{}
	for path, size := range sizes {
		if entry, ok := index.Files[path]; ok && size < entry.Offset {
			rewritten[entry.Session] = true
		}
	}
	for sid := range rewritten {
		delete(index.Keys, sid)
	}
	for path, size := range sizes {
		entry := index.Files[path]
		if entry == nil || rewritten[entry.Session] {
			entry = s.newEntry(path)
			index.Files[path] = entry
		}
		if size <= entry.Offset {
			continue
		}
		if index.Keys[entry.Session] == nil {
			index.Keys[entry.Session] = map[string]float64{}
		}
		_ = scanFile(path, entry, settings.Prices, index.Keys[entry.Session])
	}

	factors := sessionFactors(index)
	for path, entry := range index.Files {
		if _, ok := sizes[path]; !ok {
			mergeDays(index.Archived, entry.Days, factorOf(factors, entry.Session))
			delete(index.Files, path)
		}
	}
	onDisk := map[string]bool{}
	for _, entry := range index.Files {
		onDisk[entry.Session] = true
	}
	for sid := range index.Keys {
		if !onDisk[sid] {
			delete(index.Keys, sid)
		}
	}

	data, err := json.Marshal(index)
	if err != nil {
		return nil, err
	}
	if err := fsutil.SecureWriteFile(s.indexPath(), data, 0o644); err != nil {
		return nil, err
	}
	if err := s.writeTotals(Summarize(index, now)); err != nil {
		return nil, err
	}
	return index, nil
}

func (s Store) loadIndex() (*Index, error) {
	path := s.indexPath()
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return emptyIndex(), nil
	}
	if err != nil {
		return nil, err
	}
	// Other versions can store files and keys differently, but they keep the costs of deleted
	// transcripts and Claude Code's reports in this form.
	var history struct {
		Version  int                `json:"version"`
		Archived Days               `json:"archived"`
		Recorded map[string]float64 `json:"recorded"`
	}
	var index Index
	if err := json.Unmarshal(data, &history); err != nil ||
		(history.Version == indexVersion && json.Unmarshal(data, &index) != nil) {
		// Move it aside so that the next save does not destroy the history it holds.
		if err := os.Rename(path, fmt.Sprintf("%s.unreadable-%d", path, time.Now().Unix())); err != nil {
			return nil, err
		}
		return emptyIndex(), nil
	}
	fresh := emptyIndex()
	if history.Archived != nil {
		fresh.Archived = history.Archived
	}
	if history.Recorded != nil {
		fresh.Recorded = history.Recorded
	}
	if index.Files != nil {
		fresh.Files = index.Files
	}
	if index.Keys != nil {
		fresh.Keys = index.Keys
	}
	return fresh, nil
}

func (s Store) newEntry(path string) *FileEntry {
	rel, err := filepath.Rel(s.ProjectsDir, path)
	if err != nil {
		rel = path
	}
	parts := strings.Split(rel, string(filepath.Separator))
	session := parts[0]
	if len(parts) > 1 {
		session = strings.TrimSuffix(parts[1], ".jsonl")
	}
	return &FileEntry{Project: parts[0], Session: session, Days: Days{}}
}

// transcriptLine holds the fields of a transcript line that the scan reads.
type transcriptLine struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	RequestID string `json:"requestId"`
	AITitle   string `json:"aiTitle"`
	Message   *struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Usage *Usage `json:"usage"`
	} `json:"message"`
}

var (
	usageMarker   = []byte(`"usage"`)
	aiTitleMarker = []byte(`"ai-title"`)
)

// scanFile adds the complete lines after entry.Offset to entry.Days. counted holds the output
// count already counted for each response of the session, from any of its files.
func scanFile(path string, entry *FileEntry, prices map[string]*Price, counted map[string]float64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(entry.Offset, io.SeekStart); err != nil {
		return err
	}
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			// At io.EOF, line is a line that Claude Code is still writing.
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		entry.Offset += int64(len(line))
		switch {
		case bytes.Contains(line, usageMarker):
			recordUsage(line, entry, prices, counted)
		case bytes.Contains(line, aiTitleMarker):
			var l transcriptLine
			if json.Unmarshal(line, &l) == nil && l.AITitle != "" {
				entry.Title = l.AITitle
			}
		}
	}
}

// recordUsage counts each response once per session, at its largest output count.
//
// Claude Code writes one line per content block of a response, with the usage repeated, and only
// the last line has the final output count. A forked subagent's transcript repeats responses of
// the transcript it forked from, sometimes only an early line. All copies of a response have the
// same usage except the output count, so a larger copy adds only the extra output.
func recordUsage(line []byte, entry *FileEntry, prices map[string]*Price, counted map[string]float64) {
	var l transcriptLine
	if json.Unmarshal(line, &l) != nil || l.Type != "assistant" || l.Message == nil || l.Message.Usage == nil {
		return
	}
	model := l.Message.Model
	if model == "" {
		model = "unknown"
	}
	if model == "<synthetic>" {
		return
	}
	h := fnv.New64a()
	h.Write([]byte(l.Message.ID + ":" + l.RequestID))
	key := strconv.FormatUint(h.Sum64(), 16)
	usage := *l.Message.Usage
	price := FindPrice(model, prices)
	vec := UsageVector(usage, price)
	if before, ok := counted[key]; ok {
		if usage.OutputTokens <= before {
			return
		}
		earlier := usage
		earlier.OutputTokens = before
		earlierVec := UsageVector(earlier, price)
		for i := range vec {
			vec[i] -= earlierVec[i]
		}
	}
	counted[key] = usage.OutputTokens
	addVec(entry.Days, localDay(l.Timestamp), NormalizeModel(model), vec, 1)
}

// localDay converts a transcript timestamp in UTC to a local date.
func localDay(timestamp string) string {
	if len(timestamp) >= 19 {
		if t, err := time.ParseInLocation("2006-01-02T15:04:05", timestamp[:19], time.UTC); err == nil {
			return t.Local().Format("2006-01-02")
		}
	}
	return time.Unix(0, 0).Local().Format("2006-01-02")
}

func addVec(days Days, day, model string, vec Vec, sign float64) {
	models := days[day]
	if models == nil {
		models = map[string]Vec{}
		days[day] = models
	}
	cur := models[model]
	for i, v := range vec {
		cur[i] += sign * v
	}
	models[model] = cur
}

func mergeDays(into, days Days, costFactor float64) {
	for day, models := range days {
		for model, vec := range models {
			vec[Cost] *= costFactor
			addVec(into, day, model, vec, 1)
		}
	}
}

func claudeCost(models map[string]Vec) float64 {
	total := 0.0
	for model, vec := range models {
		if IsClaude(model) {
			total += vec[Cost]
		}
	}
	return total
}

// sessionFactors returns, per session, Claude Code's reported cost divided by the transcript
// cost. A ratio of 1 or below means the report covers only the last run of a resumed session,
// so the transcript cost is kept.
func sessionFactors(index *Index) map[string]float64 {
	transcript := map[string]float64{}
	for _, entry := range index.Files {
		for _, models := range entry.Days {
			transcript[entry.Session] += claudeCost(models)
		}
	}
	factors := map[string]float64{}
	for sid, cost := range transcript {
		if cost <= 0 {
			continue
		}
		if f := index.Recorded[sid] / cost; f > 1 && f <= maxFactor {
			factors[sid] = f
		}
	}
	return factors
}

func factorOf(factors map[string]float64, session string) float64 {
	if f, ok := factors[session]; ok {
		return f
	}
	return 1
}

// claudeSettings holds the parts of ~/.claude.json that the index reads.
type claudeSettings struct {
	Prices   map[string]*Price `json:"additionalModelCostsCache"`
	Projects map[string]struct {
		LastSessionID  string `json:"lastSessionId"`
		LastModelUsage map[string]struct {
			CostUSD float64 `json:"costUSD"`
		} `json:"lastModelUsage"`
	} `json:"projects"`
}

func (s Store) readClaudeJSON() claudeSettings {
	var settings claudeSettings
	if data, err := os.ReadFile(s.ClaudeJSON); err == nil {
		_ = json.Unmarshal(data, &settings)
	}
	return settings
}

// LoadPrices returns Claude Code's cached price table.
func (s Store) LoadPrices() map[string]*Price {
	return s.readClaudeJSON().Prices
}

// reportedCosts returns the session costs that Claude Code reported: each project's last
// session in ~/.claude.json, and the live costs that the status line records.
func (s Store) reportedCosts(settings claudeSettings) map[string]float64 {
	costs := map[string]float64{}
	for _, project := range settings.Projects {
		if project.LastSessionID == "" || len(project.LastModelUsage) == 0 {
			continue
		}
		// Claude Code prices other providers' models at a Claude rate, so count Claude models only.
		total := 0.0
		for model, usage := range project.LastModelUsage {
			if IsClaude(model) {
				total += usage.CostUSD
			}
		}
		costs[project.LastSessionID] = total
	}
	entries, _ := os.ReadDir(s.liveDir())
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(s.liveDir(), e.Name()))
		if err != nil {
			continue
		}
		cost, err := strconv.ParseFloat(strings.TrimSpace(string(data)), 64)
		if err == nil && cost > costs[e.Name()] {
			costs[e.Name()] = cost
		}
	}
	return costs
}

// removeOldLiveFiles deletes the live costs of sessions idle for a week. Index.Recorded keeps them.
func (s Store) removeOldLiveFiles(now time.Time) {
	entries, _ := os.ReadDir(s.liveDir())
	for _, e := range entries {
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > liveMaxAge {
			os.Remove(filepath.Join(s.liveDir(), e.Name()))
		}
	}
}

// RecordSessionCost saves the cost that Claude Code reports for a running session, so that the
// next update can scale the session's transcript cost to it. It writes only when the value changed.
func (s Store) RecordSessionCost(sessionID string, costUSD float64) error {
	if costUSD <= 0 || !safeSessionID.MatchString(sessionID) {
		return nil
	}
	value := strconv.FormatFloat(costUSD, 'f', -1, 64)
	path := filepath.Join(s.liveDir(), sessionID)
	if old, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(old)) == value {
		return nil
	}
	if err := os.MkdirAll(s.liveDir(), 0o755); err != nil {
		return err
	}
	// A plain write keeps the status line fast. A reader that sees a partly written number gets
	// a smaller cost, and the index keeps the largest cost it has read.
	return os.WriteFile(path, []byte(value+"\n"), 0o644)
}
