package protocol

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
)

const (
	maxObserveJSONBytes = 4 << 20
	maxObserveSSEEvent  = 1 << 20
)

// Observation is the extracted metadata from a Fast-Path response stream or JSON body.
type Observation struct {
	Usage        Usage
	Model        string
	FinishReason string
	TTFT         time.Duration
	HasContent   bool
	Completed    bool
}

// StreamObserver incrementally observes raw upstream response bytes (either SSE
// or non-streaming JSON) without buffering unbounded payloads, extracting Usage,
// Model, FinishReason, and TTFT across all four protocol families.
type StreamObserver struct {
	format     Format
	startedAt  time.Time
	streaming  bool
	disabled   bool
	buf        []byte
	eventData  []byte
	usage      Usage
	model      string
	finish     string
	hasContent bool
	completed  bool
	firstTokAt time.Time
}

func NewStreamObserver(format Format, startedAt time.Time, streaming bool) *StreamObserver {
	return &StreamObserver{
		format:    format,
		startedAt: startedAt,
		streaming: streaming,
	}
}

// Feed ingests an arbitrary network chunk and updates streaming observations.
func (o *StreamObserver) Feed(chunk []byte, now time.Time) {
	if o.disabled || len(chunk) == 0 {
		return
	}
	if !o.streaming {
		if len(o.buf)+len(chunk) > maxObserveJSONBytes {
			o.disabled = true
			o.buf = nil
			return
		}
		o.buf = append(o.buf, chunk...)
		return
	}
	o.buf = append(o.buf, chunk...)
	for {
		line, rest, ok := bytes.Cut(o.buf, []byte{'\n'})
		if !ok {
			break
		}
		o.buf = rest
		o.feedSSELine(bytes.TrimSuffix(line, []byte{'\r'}), now)
		if o.disabled {
			return
		}
	}
	if len(o.buf) > maxObserveSSEEvent {
		o.disabled = true
		o.buf, o.eventData = nil, nil
	}
}

func (o *StreamObserver) feedSSELine(line []byte, now time.Time) {
	if len(line) > maxObserveSSEEvent {
		o.disabled = true
		o.buf, o.eventData = nil, nil
		return
	}
	if len(line) == 0 {
		if len(o.eventData) > 0 {
			o.observePayload(bytes.TrimSpace(o.eventData), now)
			o.eventData = o.eventData[:0]
		}
		return
	}
	if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
		value = bytes.TrimPrefix(value, []byte{' '})
		if len(o.eventData)+len(value)+1 > maxObserveSSEEvent {
			o.disabled = true
			o.buf, o.eventData = nil, nil
			return
		}
		o.eventData = append(o.eventData, value...)
		o.eventData = append(o.eventData, '\n')
	}
}

// Finish flushes any buffered non-streaming JSON or trailing SSE event and returns the final observation.
func (o *StreamObserver) Finish() Observation {
	if !o.disabled {
		if !o.streaming && len(o.buf) > 0 {
			o.observePayload(bytes.TrimSpace(o.buf), time.Now())
		} else if o.streaming && len(o.eventData) > 0 {
			o.observePayload(bytes.TrimSpace(o.eventData), time.Now())
			o.eventData = nil
		}
	}
	var ttft time.Duration
	if !o.firstTokAt.IsZero() && !o.startedAt.IsZero() && !o.firstTokAt.Before(o.startedAt) {
		ttft = o.firstTokAt.Sub(o.startedAt)
	}
	return Observation{
		Usage:        o.usage,
		Model:        o.model,
		FinishReason: o.finish,
		TTFT:         ttft,
		HasContent:   o.hasContent,
		Completed:    o.completed,
	}
}

func (o *StreamObserver) markContent(now time.Time) {
	o.hasContent = true
	if o.firstTokAt.IsZero() && !now.IsZero() {
		o.firstTokAt = now
	}
}

func (o *StreamObserver) observePayload(data []byte, now time.Time) {
	if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
		if bytes.Equal(data, []byte("[DONE]")) {
			o.completed = true
		}
		return
	}

	switch o.format {
	case FormatGemini:
		o.observeGemini(data, now)
	case FormatAnthropicMessages:
		o.observeAnthropic(data, now)
	case FormatOpenAIResponses:
		o.observeResponses(data, now)
	default:
		// OpenAI Chat or passthrough fallback: check OpenAI Chat, Responses, Anthropic, and Gemini fields.
		o.observeOpenAIChat(data, now)
	}
}

func (o *StreamObserver) observeOpenAIChat(data []byte, now time.Time) {
	var p struct {
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      *struct {
				Content   string            `json:"content"`
				ToolCalls []json.RawMessage `json:"tool_calls"`
			} `json:"message"`
			Delta *struct {
				Content   string            `json:"content"`
				Reasoning string            `json:"reasoning_content"`
				ToolCalls []json.RawMessage `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens        int64 `json:"prompt_tokens"`
			CompletionTokens    int64 `json:"completion_tokens"`
			TotalTokens         int64 `json:"total_tokens"`
			PromptTokensDetails *struct {
				CachedTokens int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
			CompletionTokensDetails *struct {
				ReasoningTokens int64 `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		} `json:"usage"`
	}
	if json.Unmarshal(data, &p) != nil {
		return
	}
	if p.Model != "" {
		o.model = p.Model
	}
	for _, c := range p.Choices {
		if c.FinishReason != "" {
			o.finish = c.FinishReason
			o.completed = true
		}
		if c.Delta != nil && (c.Delta.Content != "" || c.Delta.Reasoning != "" || len(c.Delta.ToolCalls) > 0) {
			o.markContent(now)
		}
		if c.Message != nil && (c.Message.Content != "" || len(c.Message.ToolCalls) > 0) {
			o.markContent(now)
		}
	}
	if p.Usage != nil {
		u := Usage{
			InputTokens:  p.Usage.PromptTokens,
			OutputTokens: p.Usage.CompletionTokens,
			TotalTokens:  p.Usage.TotalTokens,
		}
		if p.Usage.PromptTokensDetails != nil {
			u.CacheReadTokens = p.Usage.PromptTokensDetails.CachedTokens
		}
		if p.Usage.CompletionTokensDetails != nil {
			u.ReasoningTokens = p.Usage.CompletionTokensDetails.ReasoningTokens
		}
		o.usage = o.usage.MergeNonZero(u)
	}
}

func (o *StreamObserver) observeResponses(data []byte, now time.Time) {
	var p struct {
		Type              string          `json:"type"`
		Model             string          `json:"model"`
		Status            string          `json:"status"`
		Delta             json.RawMessage `json:"delta"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Usage *struct {
			InputTokens        int64 `json:"input_tokens"`
			OutputTokens       int64 `json:"output_tokens"`
			TotalTokens        int64 `json:"total_tokens"`
			InputTokensDetails *struct {
				CachedTokens int64 `json:"cached_tokens"`
			} `json:"input_tokens_details"`
			OutputTokensDetails *struct {
				ReasoningTokens int64 `json:"reasoning_tokens"`
			} `json:"output_tokens_details"`
		} `json:"usage"`
		Response *struct {
			Model             string `json:"model"`
			Status            string `json:"status"`
			IncompleteDetails *struct {
				Reason string `json:"reason"`
			} `json:"incomplete_details"`
			Usage *struct {
				InputTokens        int64 `json:"input_tokens"`
				OutputTokens       int64 `json:"output_tokens"`
				TotalTokens        int64 `json:"total_tokens"`
				InputTokensDetails *struct {
					CachedTokens int64 `json:"cached_tokens"`
				} `json:"input_tokens_details"`
				OutputTokensDetails *struct {
					ReasoningTokens int64 `json:"reasoning_tokens"`
				} `json:"output_tokens_details"`
			} `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &p) != nil {
		return
	}
	if p.Model != "" {
		o.model = p.Model
	}
	switch p.Type {
	case "response.output_text.delta", "response.reasoning_text.delta", "response.reasoning_summary_text.delta", "response.function_call_arguments.delta":
		var text string
		if json.Unmarshal(p.Delta, &text) == nil && text != "" {
			o.markContent(now)
		}
	case "response.completed", "response.incomplete", "response.failed":
		o.completed = true
	}
	if p.Status == "completed" || p.Status == "incomplete" || p.Status == "failed" {
		o.completed = true
		if p.IncompleteDetails != nil && p.IncompleteDetails.Reason != "" {
			o.finish = p.IncompleteDetails.Reason
		} else {
			o.finish = p.Status
		}
	}
	if p.Usage != nil {
		u := Usage{
			InputTokens:  p.Usage.InputTokens,
			OutputTokens: p.Usage.OutputTokens,
			TotalTokens:  p.Usage.TotalTokens,
		}
		if p.Usage.InputTokensDetails != nil {
			u.CacheReadTokens = p.Usage.InputTokensDetails.CachedTokens
		}
		if p.Usage.OutputTokensDetails != nil {
			u.ReasoningTokens = p.Usage.OutputTokensDetails.ReasoningTokens
		}
		o.usage = o.usage.MergeNonZero(u)
	}
	if p.Response != nil {
		if p.Response.Model != "" {
			o.model = p.Response.Model
		}
		if p.Response.Status != "" {
			if p.Response.IncompleteDetails != nil && p.Response.IncompleteDetails.Reason != "" {
				o.finish = p.Response.IncompleteDetails.Reason
			} else {
				o.finish = p.Response.Status
			}
		}
		if p.Response.Usage != nil {
			u := Usage{
				InputTokens:  p.Response.Usage.InputTokens,
				OutputTokens: p.Response.Usage.OutputTokens,
				TotalTokens:  p.Response.Usage.TotalTokens,
			}
			if p.Response.Usage.InputTokensDetails != nil {
				u.CacheReadTokens = p.Response.Usage.InputTokensDetails.CachedTokens
			}
			if p.Response.Usage.OutputTokensDetails != nil {
				u.ReasoningTokens = p.Response.Usage.OutputTokensDetails.ReasoningTokens
			}
			o.usage = o.usage.MergeNonZero(u)
		}
	}
}

type anthropicUsagePayload struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheCreation            *struct {
		Ephemeral5mInputTokens int64 `json:"ephemeral_5m_input_tokens"`
		Ephemeral1hInputTokens int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

func (u *anthropicUsagePayload) toUsage() Usage {
	out := Usage{
		InputTokens:     u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens,
		OutputTokens:    u.OutputTokens,
		CacheReadTokens: u.CacheReadInputTokens,
	}
	if u.CacheCreation != nil {
		out.CacheWrite5mTokens = u.CacheCreation.Ephemeral5mInputTokens
		out.CacheWrite1hTokens = u.CacheCreation.Ephemeral1hInputTokens
	} else if u.CacheCreationInputTokens > 0 {
		out.CacheWrite5mTokens = u.CacheCreationInputTokens
	}
	return out
}

func (o *StreamObserver) observeAnthropic(data []byte, now time.Time) {
	var p struct {
		Type       string                 `json:"type"`
		Model      string                 `json:"model"`
		StopReason string                 `json:"stop_reason"`
		Usage      *anthropicUsagePayload `json:"usage"`
		Message    *struct {
			Model      string                 `json:"model"`
			StopReason string                 `json:"stop_reason"`
			Usage      *anthropicUsagePayload `json:"usage"`
		} `json:"message"`
		Delta *struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(data, &p) != nil {
		return
	}
	if p.Model != "" {
		o.model = p.Model
	}
	if p.StopReason != "" {
		o.finish = p.StopReason
		o.completed = true
	}
	if len(p.Content) > 0 {
		o.markContent(now)
	}
	if p.Message != nil {
		if p.Message.Model != "" {
			o.model = p.Message.Model
		}
		if p.Message.StopReason != "" {
			o.finish = p.Message.StopReason
		}
		if p.Message.Usage != nil {
			o.usage = o.usage.MergeNonZero(p.Message.Usage.toUsage())
		}
	}
	if p.Usage != nil {
		o.usage = o.usage.MergeNonZero(p.Usage.toUsage())
	}
	if p.Delta != nil {
		if p.Delta.Text != "" || p.Delta.Thinking != "" || p.Delta.PartialJSON != "" {
			o.markContent(now)
		}
		if p.Delta.StopReason != "" {
			o.finish = p.Delta.StopReason
		}
	}
	if p.Type == "message_stop" {
		o.completed = true
	}
}

func (o *StreamObserver) observeGemini(data []byte, now time.Time) {
	var p struct {
		ModelVersion string `json:"modelVersion"`
		Candidates   []struct {
			FinishReason string `json:"finishReason"`
			Content      *struct {
				Parts []struct {
					Text         string          `json:"text"`
					Thought      bool            `json:"thought"`
					FunctionCall json.RawMessage `json:"functionCall"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
		UsageMetadata *struct {
			PromptTokenCount        int64 `json:"promptTokenCount"`
			CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
			ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
			CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
			TotalTokenCount         int64 `json:"totalTokenCount"`
		} `json:"usageMetadata"`
	}
	if json.Unmarshal(data, &p) != nil {
		return
	}
	if p.ModelVersion != "" {
		o.model = p.ModelVersion
	}
	for _, c := range p.Candidates {
		if c.FinishReason != "" && !strings.EqualFold(c.FinishReason, "FINISH_REASON_UNSPECIFIED") {
			o.finish = c.FinishReason
			o.completed = true
		}
		if c.Content != nil {
			for _, part := range c.Content.Parts {
				if part.Text != "" || len(part.FunctionCall) > 0 {
					o.markContent(now)
				}
			}
		}
	}
	if p.UsageMetadata != nil {
		output := p.UsageMetadata.CandidatesTokenCount + p.UsageMetadata.ThoughtsTokenCount
		o.usage = o.usage.MergeNonZero(Usage{
			InputTokens:     p.UsageMetadata.PromptTokenCount,
			OutputTokens:    output,
			ReasoningTokens: p.UsageMetadata.ThoughtsTokenCount,
			CacheReadTokens: p.UsageMetadata.CachedContentTokenCount,
			TotalTokens:     p.UsageMetadata.TotalTokenCount,
		})
	}
}
