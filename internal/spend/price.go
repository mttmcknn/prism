package spend

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Price holds one model's rates from Claude Code's price table, in USD per million tokens
// (webSearchRequests is USD per request). Fast and LongPrompt replace some of the rates.
type Price struct {
	Rates      map[string]float64
	Fast       map[string]float64
	LongPrompt map[string]float64
}

func (p *Price) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	p.Rates = map[string]float64{}
	for name, raw := range fields {
		switch name {
		case "fast":
			_ = json.Unmarshal(raw, &p.Fast)
		case "longPrompt":
			_ = json.Unmarshal(raw, &p.LongPrompt)
		default:
			var v float64
			if json.Unmarshal(raw, &v) == nil {
				p.Rates[name] = v
			}
		}
	}
	return nil
}

// Usage is the usage block of one API response in a transcript.
type Usage struct {
	InputTokens   float64 `json:"input_tokens"`
	OutputTokens  float64 `json:"output_tokens"`
	CacheRead     float64 `json:"cache_read_input_tokens"`
	CacheWrite    float64 `json:"cache_creation_input_tokens"`
	CacheCreation *struct {
		Ephemeral1h float64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	Speed         string `json:"speed"`
	ServerToolUse *struct {
		WebSearchRequests float64 `json:"web_search_requests"`
	} `json:"server_tool_use"`
}

// IsClaude reports whether a model ID names an Anthropic model.
func IsClaude(model string) bool {
	return strings.Contains(strings.ToLower(model), "claude")
}

// NormalizeModel turns an OpenRouter name such as "anthropic/claude-opus-4.6" into Claude Code's ID.
func NormalizeModel(model string) string {
	if !IsClaude(model) {
		return model
	}
	if i := strings.LastIndexByte(model, '/'); i >= 0 {
		model = model[i+1:]
	}
	return strings.ReplaceAll(model, ".", "-")
}

// FindPrice returns the price of a model, or nil when it is not a Claude model or has no price.
func FindPrice(model string, prices map[string]*Price) *Price {
	if !IsClaude(model) {
		return nil
	}
	name := NormalizeModel(model)
	if p, ok := prices[name]; ok {
		return p
	}
	// Transcripts and the price table can disagree on the date suffix:
	// "claude-haiku-4-5" and "claude-haiku-4-5-20251001" are the same model.
	best := ""
	for key := range prices {
		if (isDated(key, name) || isDated(name, key)) && key > best {
			best = key
		}
	}
	if best == "" {
		return nil
	}
	return prices[best]
}

var dateSuffix = regexp.MustCompile(`^-[0-9]{8}$`)

// isDated reports whether dated is model followed by a date, such as "-20251001".
func isDated(dated, model string) bool {
	return strings.HasPrefix(dated, model) && dateSuffix.MatchString(dated[len(model):])
}

// UsageVector returns the cost and token counts of one response.
func UsageVector(u Usage, p *Price) Vec {
	var write1h, webSearches float64
	if u.CacheCreation != nil {
		write1h = u.CacheCreation.Ephemeral1h
	}
	if u.ServerToolUse != nil {
		webSearches = u.ServerToolUse.WebSearchRequests
	}
	vec := Vec{0, u.InputTokens, u.OutputTokens, u.CacheRead, u.CacheWrite, 1}
	if p == nil {
		return vec
	}
	rates := p.Rates
	if u.Speed == "fast" && p.Fast != nil {
		rates = withRates(rates, p.Fast)
	}
	if above, ok := p.LongPrompt["abovePromptTokens"]; ok && u.InputTokens+u.CacheRead+u.CacheWrite > above {
		rates = withRates(rates, p.LongPrompt)
	}
	write5mRate := rates["promptCacheWriteTokens"]
	write1hRate, ok := rates["promptCacheWrite1hTokens"]
	if !ok {
		write1hRate = write5mRate
	}
	vec[Cost] = (u.InputTokens*rates["inputTokens"]+
		u.OutputTokens*rates["outputTokens"]+
		(u.CacheWrite-write1h)*write5mRate+
		write1h*write1hRate+
		u.CacheRead*rates["promptCacheReadTokens"])/1e6 +
		webSearches*rates["webSearchRequests"]
	return vec
}

func withRates(base, overrides map[string]float64) map[string]float64 {
	merged := make(map[string]float64, len(base)+len(overrides))
	for k, v := range base {
		merged[k] = v
	}
	for k, v := range overrides {
		merged[k] = v
	}
	return merged
}
