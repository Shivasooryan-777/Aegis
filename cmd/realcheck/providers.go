package main

import "strings"

// limits are what the provider allows the account.
type limits struct {
	RequestsPerMinute int `json:"requests_per_minute"`
	TokensPerMinute   int `json:"tokens_per_minute"`
	RequestsPerDay    int `json:"requests_per_day"`
}

// provider holds what is different from one provider to the next. The facts
// were read in each provider's docs on 2026-12-28.
type provider struct {
	Name     string
	KeyName  string // the environment variable that holds the key
	URL      string // has to be the provider_url of the settings file
	Settings string // file in scenarios/

	Model       string
	Thinker     string // for the call with thinking
	NoSuchModel string
	Field       string // the answer limit that is used everywhere
	Other       string // the one that is tried once
	ToolChoice  string

	Off       map[string]any // switches thinking off, or as low as it goes
	On        map[string]any // switches it on
	WithTools map[string]any // needed beside tools

	Usual       limits // from the docs, or a guess
	LimitsFrom  string
	AskLimits   bool     // the docs do not give them, so a real run needs them from the user
	OnlyFree    bool     // refuse a model whose name does not end in ":free"
	LimitHeader string   // where it reports the tokens a minute on every answer
	NotTheirs   []string // how keys of the other providers start
}

const (
	fieldOld = "max_tokens"
	fieldNew = "max_completion_tokens"
)

func providers() []provider {
	return []provider{
		{
			Name: "groq", KeyName: "GROQ_API_KEY", URL: "https://api.groq.com/openai/v1", Settings: "aegis-real-groq.json",
			Model: "qwen/qwen3.8-27b", Thinker: "openai/gpt-oss-20b", NoSuchModel: "this-model-does-not-exist",
			Field: fieldNew, Other: fieldOld, ToolChoice: "required",
			Off: map[string]any{"reasoning_effort": "none"}, On: map[string]any{"reasoning_effort": "low"},
			WithTools:   map[string]any{"reasoning_format": "parsed"}, // its default is refused together with tools
			Usual:       limits{10, 8000, 100},
			LimitsFrom:  "Groq's docs; its answers report two of them, which are checked",
			LimitHeader: "x-ratelimit-limit-tokens", NotTheirs: []string{"sk-or-", "AIza"},
		},
		{
			Name: "openrouter", KeyName: "OPENROUTER_API_KEY", URL: "https://openrouter.ai/api/v1", Settings: "aegis-real-openrouter.json",
			Model: "nvidia/nemotron-3.5-super-vl:free", Thinker: "nvidia/nemotron-3.5-super-vl:free", NoSuchModel: "nvidia/this-model-does-not-exist:free",
			Field: fieldOld, Other: fieldNew, ToolChoice: "required",
			Off:        map[string]any{"reasoning": map[string]any{"enabled": false}, "provider": onlyNvidia()},
			On:         map[string]any{"reasoning": map[string]any{"enabled": true}, "provider": onlyNvidia()},
			Usual:      limits{20, 15000, 50},
			LimitsFrom: "OpenRouter's docs for the requests; the tokens a minute are a GUESS, because the docs give none",
			OnlyFree:   true, NotTheirs: []string{"gsk_", "AIza"},
		},
		{
			Name: "gemini", KeyName: "GEMINI_API_KEY", URL: "https://generativelanguage.googleapis.com/v1beta/openai/", Settings: "aegis-real-gemini.json",
			Model: "gemini-3.5-flash-lite", Thinker: "gemini-3.5-flash-lite", NoSuchModel: "this-model-does-not-exist",
			Field: fieldOld, Other: fieldNew, ToolChoice: "auto",
			Off:        map[string]any{"reasoning_effort": "minimal"}, // it cannot be switched off
			On:         map[string]any{"reasoning_effort": "medium"},
			Usual:      limits{5, 15000, 20},
			LimitsFrom: "a GUESS until they are given on the command line, from the account's page in AI Studio",
			AskLimits:  true, NotTheirs: []string{"gsk_", "sk-or-"},
		},
	}
}

// onlyNvidia keeps OpenRouter from handing the request to another host.
func onlyNvidia() map[string]any {
	return map[string]any{"only": []string{"nvidia"}, "allow_fallbacks": false}
}

func findProvider(name string) (provider, bool) {
	for _, p := range providers() {
		if p.Name == strings.ToLower(name) {
			return p, true
		}
	}
	return provider{}, false
}
