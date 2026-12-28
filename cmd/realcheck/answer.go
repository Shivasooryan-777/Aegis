package main

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
)

// outcome is what is kept of an answer. The text of an answer and the message
// of an error are never in it: some contain an account ID.
type outcome struct {
	Status        int                `json:"status"` // 0 if there was no answer
	NoAnswer      string             `json:"no_answer,omitempty"`
	ErrorInside   bool               `json:"error_inside_a_200,omitempty"`
	ErrorCode     string             `json:"error_code,omitempty"`
	ErrorType     string             `json:"error_type,omitempty"`
	NotJSON       bool               `json:"not_json,omitempty"`
	Model         string             `json:"model_in_answer,omitempty"`
	Host          string             `json:"host_in_answer,omitempty"`
	Finish        string             `json:"finish_reason,omitempty"`
	Input         *int               `json:"input_tokens,omitempty"`
	Answer        *int               `json:"answer_tokens,omitempty"`
	Total         *int               `json:"total_tokens,omitempty"`
	Thinking      *int               `json:"thinking_tokens,omitempty"`
	Cached        *int               `json:"cached_input_tokens,omitempty"`
	AnswerAll     int                `json:"answer_tokens_with_thinking"` // the larger of the answer and total minus input
	Cost          *float64           `json:"cost,omitempty"`
	HasChoice     bool               `json:"has_a_choice"`
	AnswerEmpty   bool               `json:"answer_text_is_empty"`
	AnswerLetters int                `json:"answer_letters"`
	ShowsThinking bool               `json:"shows_its_thinking"`
	ToolCalls     int                `json:"tool_calls"`
	Times         map[string]float64 `json:"times_reported_by_provider_s,omitempty"`
	Headers       map[string]string  `json:"headers,omitempty"`

	inside string    // the status that an error inside a 200 stands for, such as "429"
	tool   toolReply // kept in memory for the next call, never saved
}

// keptHeaders are the only ones that are saved.
var keptHeaders = []string{
	"Content-Type", "Date", "Retry-After", "X-Aegis-Added-Max-Tokens",
	"X-Ratelimit-Limit", "X-Ratelimit-Remaining", "X-Ratelimit-Reset",
	"X-Ratelimit-Limit-Requests", "X-Ratelimit-Limit-Tokens", "X-Ratelimit-Remaining-Requests",
	"X-Ratelimit-Remaining-Tokens", "X-Ratelimit-Reset-Requests", "X-Ratelimit-Reset-Tokens",
}

var (
	// An error code is a word such as model_not_found, or a status. IDs have
	// digits in them, so they never pass.
	wordCode    = regexp.MustCompile(`^([A-Za-z_. -]{1,48}|[1-5][0-9]{2})$`)
	plainName   = regexp.MustCompile(`^[A-Za-z0-9_./:@ -]{1,80}$`)
	plainHeader = regexp.MustCompile(`^[A-Za-z0-9 ,;:=/.+-]{1,80}$`)
)

const notShown = "not shown"

func only(allowed *regexp.Regexp, text string) string {
	if text == "" || allowed.MatchString(text) {
		return text
	}
	return notShown
}

// loose reads a value that may be text, a number or missing.
type loose string

func (l *loose) UnmarshalJSON(b []byte) error {
	var text string
	if json.Unmarshal(b, &text) == nil {
		*l = loose(text)
	} else if string(b) != "null" {
		*l = loose(bytes.TrimSpace(b))
	}
	return nil
}

type errorPart struct {
	Code   loose `json:"code"`
	Type   loose `json:"type"`
	Status loose `json:"status"` // Google's word for the code
}

type answerPart struct {
	Error    *errorPart `json:"error"`
	Model    loose      `json:"model"`
	Provider loose      `json:"provider"`
	Choices  []struct {
		Error   *errorPart `json:"error"`
		Finish  loose      `json:"finish_reason"`
		Message struct {
			Content   loose           `json:"content"`
			Reasoning loose           `json:"reasoning"`
			Thoughts  loose           `json:"reasoning_content"`
			ToolCalls json.RawMessage `json:"tool_calls"`
			Extra     json.RawMessage `json:"extra_content"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		Prompt     *float64 `json:"prompt_tokens"`
		Completion *float64 `json:"completion_tokens"`
		Total      *float64 `json:"total_tokens"`
		Cost       *float64 `json:"cost"`
		Details    struct {
			Reasoning *float64 `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
		InputDetails struct {
			Cached *float64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		QueueTime      *float64 `json:"queue_time"`
		PromptTime     *float64 `json:"prompt_time"`
		CompletionTime *float64 `json:"completion_time"`
		TotalTime      *float64 `json:"total_time"`
	} `json:"usage"`
}

func whole(f *float64) *int {
	if f == nil || *f < 0 || *f > 1e9 || *f != math.Trunc(*f) {
		return nil
	}
	n := int(*f)
	return &n
}

// readAnswer picks the harmless parts out of an answer.
func readAnswer(status int, h http.Header, body []byte) outcome {
	o := outcome{Status: status, AnswerEmpty: true, Headers: map[string]string{}}
	for _, name := range keptHeaders {
		if v := h.Get(name); v != "" {
			o.Headers[strings.ToLower(name)] = only(plainHeader, v)
		}
	}
	var in answerPart
	if json.Unmarshal(body, &in) != nil {
		var list []answerPart // one report says that Gemini wraps errors in a list
		if json.Unmarshal(body, &list) != nil || len(list) == 0 {
			o.NotJSON = true
			return o
		}
		in = list[0]
	}
	problem := in.Error
	o.Model, o.Host = only(plainName, string(in.Model)), only(plainName, string(in.Provider))
	if len(in.Choices) > 0 {
		c := in.Choices[0]
		o.HasChoice, o.Finish = true, only(wordCode, string(c.Finish))
		o.AnswerLetters = len([]rune(string(c.Message.Content)))
		o.AnswerEmpty = strings.TrimSpace(string(c.Message.Content)) == ""
		o.ShowsThinking = c.Message.Reasoning != "" || c.Message.Thoughts != ""
		o.ToolCalls, o.tool = readTools(c.Message.ToolCalls, c.Message.Extra)
		if problem == nil {
			problem = c.Error
		}
	}
	if problem != nil {
		code := string(problem.Code)
		if problem.Status != "" { // Google's code is the number, its status the word
			code = string(problem.Status)
		}
		o.ErrorCode, o.ErrorType = only(wordCode, code), only(wordCode, string(problem.Type))
		if status >= 200 && status <= 299 {
			o.ErrorInside = true
			o.inside = statusOf(string(problem.Code), string(problem.Status), string(problem.Type))
		}
	}
	u := in.Usage
	o.Input, o.Answer, o.Total = whole(u.Prompt), whole(u.Completion), whole(u.Total)
	o.Thinking, o.Cached, o.Cost = whole(u.Details.Reasoning), whole(u.InputDetails.Cached), u.Cost
	if o.Answer != nil {
		o.AnswerAll = *o.Answer
	}
	if o.Total != nil && o.Input != nil {
		o.AnswerAll = max(o.AnswerAll, *o.Total-*o.Input) // thinking may only be in the total
	}
	for name, v := range map[string]*float64{"queue": u.QueueTime, "prompt": u.PromptTime, "completion": u.CompletionTime, "total": u.TotalTime} {
		if v != nil {
			if o.Times == nil {
				o.Times = map[string]float64{}
			}
			o.Times[name] = *v
		}
	}
	return o
}

// readTools counts the tool calls. The reply is only filled in if the call is
// complete, so that its result can be sent back.
func readTools(calls, extra json.RawMessage) (int, toolReply) {
	var list []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if json.Unmarshal(calls, &list) != nil || len(list) == 0 {
		return 0, toolReply{}
	}
	one := list[0]
	if len(list) > 1 || one.ID == "" || one.Function.Name == "" || !json.Valid([]byte(one.Function.Arguments)) {
		return len(list), toolReply{}
	}
	if string(extra) == "null" {
		extra = nil
	}
	return 1, toolReply{Calls: calls, Extra: extra, ID: one.ID}
}

// statusOf finds out what an error inside a 200 stands for.
func statusOf(words ...string) string {
	meaning := map[string][]string{
		"429": {"429", "rate_limit_exceeded", "resource_exhausted", "quota_exceeded", "too_many_requests", "insufficient_quota"},
		"401": {"401", "unauthenticated", "authentication", "invalid_api_key"},
		"402": {"402", "payment_required", "insufficient_credits"},
		"403": {"403", "permission_denied", "forbidden"},
	}
	for status, list := range meaning {
		for _, w := range words {
			if slices.Contains(list, strings.ToLower(w)) {
				return status
			}
		}
	}
	return ""
}
