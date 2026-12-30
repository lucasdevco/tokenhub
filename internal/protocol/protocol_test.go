package protocol

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestDetectFormatAndParseRequestValidation(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		wantFmt      Format
		wantModel    string
	}{
		{"POST", "/v1/chat/completions", FormatOpenAIChat, ""},
		{"POST", "/v1/responses", FormatOpenAIResponses, ""},
		{"POST", "/v1/messages", FormatAnthropicMessages, ""},
		{"POST", "/v1beta/models/gemini-2.5-pro:generateContent", FormatGemini, "gemini-2.5-pro"},
		{"POST", "/v1beta/models/gemini-2.5-flash:streamGenerateContent", FormatGemini, "gemini-2.5-flash"},
		{"GET", "/v1/models", FormatPassthrough, ""},
	} {
		gotFmt, gotModel := DetectFormat(tc.method, tc.path)
		if gotFmt != tc.wantFmt || gotModel != tc.wantModel {
			t.Fatalf("%s %s => (%q, %q), want (%q, %q)", tc.method, tc.path, gotFmt, gotModel, tc.wantFmt, tc.wantModel)
		}
	}

	// Valid request with multiplier bounds.
	req, err := ParseRequest(FormatOpenAIChat, "POST", "/v1/chat/completions", "", http.Header{}, []byte(`{"model":"gpt-4o","stream":true,"max_tokens":1024,"n":2,"messages":[{"role":"user","content":"hi"}]}`), MultiplierLimits{})
	if err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	if req.Model != "gpt-4o" || !req.Stream || req.MaxTokens != 1024 || req.N != 2 {
		t.Fatalf("unexpected parsed request: %+v", req)
	}

	// Gemini streaming via path suffix.
	gemReq, err := ParseRequest(FormatGemini, "POST", "/v1beta/models/gemini-2.5-pro:streamGenerateContent", "alt=sse", http.Header{}, []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`), MultiplierLimits{})
	if err != nil || gemReq.Model != "gemini-2.5-pro" || !gemReq.Stream {
		t.Fatalf("unexpected gemini parsed request: %+v err=%v", gemReq, err)
	}

	// Invalid multiplier bounds & invalid payloads.
	for _, body := range []string{
		`not json`,
		`{"messages":[]}`,
		`{"model":"gpt-4o","max_tokens":-1}`,
		`{"model":"gpt-4o","max_tokens":5000000}`,
		`{"model":"gpt-4o","max_output_tokens":99999999}`,
		`{"model":"gpt-4o","n":0}`,
		`{"model":"gpt-4o","n":999}`,
	} {
		_, err := ParseRequest(FormatOpenAIChat, "POST", "/v1/chat/completions", "", http.Header{}, []byte(body), MultiplierLimits{})
		if _, ok := IsValidationError(err); !ok {
			t.Fatalf("expected ValidationError for %s, got %v", body, err)
		}
	}

	if est := EstimateInputTokens([]byte("hello world")); est < 5 {
		t.Fatalf("unexpected conservative estimate: %d", est)
	}
}

func TestFormatErrorResponseAndFinishReasonMapping(t *testing.T) {
	for _, f := range []Format{FormatOpenAIChat, FormatAnthropicMessages, FormatGemini} {
		ct, body := FormatErrorResponse(f, http.StatusTooManyRequests, "", "slow down")
		if ct != "application/json" || !json.Valid(body) || !bytes.Contains(body, []byte("slow down")) {
			t.Fatalf("format %s error invalid: %q %s", f, ct, body)
		}
	}

	if got := MapFinishReason(FormatAnthropicMessages, FormatOpenAIChat, "tool_use"); got != "tool_calls" {
		t.Fatalf("expected tool_calls, got %q", got)
	}
	if got := MapFinishReason(FormatOpenAIChat, FormatAnthropicMessages, "length"); got != "max_tokens" {
		t.Fatalf("expected max_tokens, got %q", got)
	}
	if got := MapFinishReason(FormatGemini, FormatOpenAIChat, "SAFETY"); got != "content_filter" {
		t.Fatalf("expected content_filter, got %q", got)
	}
}

func TestStreamObserverAllFourProtocols(t *testing.T) {
	start := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	t.Run("openai_chat_sse", func(t *testing.T) {
		obs := NewStreamObserver(FormatOpenAIChat, start, true)
		obs.Feed([]byte("data: {\"model\":\"gpt-4o\",\"choices\":[{\"delta\":{\"content\":\"Hel"), start.Add(50*time.Millisecond))
		obs.Feed([]byte("lo\"}}]}\n\ndata: {\"model\":\"gpt-4o\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"prompt_tokens_details\":{\"cached_tokens\":4},\"completion_tokens_details\":{\"reasoning_tokens\":2}}}\n\ndata: [DONE]\n\n"), start.Add(150*time.Millisecond))
		got := obs.Finish()
		if got.Model != "gpt-4o" || got.FinishReason != "stop" || !got.Completed || !got.HasContent {
			t.Fatalf("unexpected obs: %+v", got)
		}
		if got.Usage.InputTokens != 10 || got.Usage.OutputTokens != 5 || got.Usage.CacheReadTokens != 4 || got.Usage.ReasoningTokens != 2 {
			t.Fatalf("unexpected usage: %+v", got.Usage)
		}
		if got.TTFT != 150*time.Millisecond {
			t.Fatalf("unexpected TTFT: %v", got.TTFT)
		}
	})

	t.Run("openai_responses_sse", func(t *testing.T) {
		obs := NewStreamObserver(FormatOpenAIResponses, start, true)
		obs.Feed([]byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Hi\"}\n\n"), start.Add(40*time.Millisecond))
		obs.Feed([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-5\",\"status\":\"completed\",\"usage\":{\"input_tokens\":12,\"output_tokens\":8,\"input_tokens_details\":{\"cached_tokens\":3}}}}\n\n"), start.Add(100*time.Millisecond))
		got := obs.Finish()
		if got.Model != "gpt-5" || got.FinishReason != "completed" || got.Usage.InputTokens != 12 || got.Usage.OutputTokens != 8 || got.Usage.CacheReadTokens != 3 || got.TTFT != 40*time.Millisecond {
			t.Fatalf("unexpected responses obs: %+v", got)
		}
	})

	t.Run("anthropic_messages_sse", func(t *testing.T) {
		obs := NewStreamObserver(FormatAnthropicMessages, start, true)
		obs.Feed([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4\",\"usage\":{\"input_tokens\":100,\"cache_read_input_tokens\":20,\"cache_creation_input_tokens\":10,\"cache_creation\":{\"ephemeral_5m_input_tokens\":10}}}}\n\n"), start.Add(20*time.Millisecond))
		obs.Feed([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n"), start.Add(60*time.Millisecond))
		obs.Feed([]byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":15}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"), start.Add(90*time.Millisecond))
		got := obs.Finish()
		if got.Model != "claude-sonnet-4" || got.FinishReason != "end_turn" || got.Usage.InputTokens != 130 || got.Usage.OutputTokens != 15 || got.Usage.CacheReadTokens != 20 || got.Usage.CacheWrite5mTokens != 10 || got.TTFT != 60*time.Millisecond {
			t.Fatalf("unexpected anthropic obs: %+v", got)
		}
	})

	t.Run("gemini_sse", func(t *testing.T) {
		obs := NewStreamObserver(FormatGemini, start, true)
		obs.Feed([]byte("data: {\"modelVersion\":\"gemini-2.5-pro\",\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hello\"}]}}]}\n\n"), start.Add(30*time.Millisecond))
		obs.Feed([]byte("data: {\"candidates\":[{\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":25,\"candidatesTokenCount\":7,\"thoughtsTokenCount\":3,\"cachedContentTokenCount\":5,\"totalTokenCount\":35}}\n\n"), start.Add(80*time.Millisecond))
		got := obs.Finish()
		if got.Model != "gemini-2.5-pro" || got.FinishReason != "STOP" || got.Usage.InputTokens != 25 || got.Usage.OutputTokens != 10 || got.Usage.ReasoningTokens != 3 || got.Usage.CacheReadTokens != 5 || got.TTFT != 30*time.Millisecond {
			t.Fatalf("unexpected gemini obs: %+v", got)
		}
	})
}

func TestCrossProtocol4x4RequestResponseAndStreamMatrix(t *testing.T) {
	sampleRequests := map[Format]ParsedRequest{
		FormatOpenAIChat: {
			Format: FormatOpenAIChat, Model: "demo-model", Stream: true, MaxTokens: 512,
			RawBody: []byte(`{"model":"demo-model","stream":true,"max_tokens":512,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"weather in Tokyo?"}],"tools":[{"type":"function","function":{"name":"get_weather","description":"get weather","parameters":{"type":"object"}}}]}`),
		},
		FormatOpenAIResponses: {
			Format: FormatOpenAIResponses, Model: "demo-model", Stream: true, MaxTokens: 512,
			RawBody: []byte(`{"model":"demo-model","stream":true,"max_output_tokens":512,"instructions":"be brief","input":[{"role":"user","content":"weather in Tokyo?"}],"tools":[{"type":"function","name":"get_weather","description":"get weather","parameters":{"type":"object"}}]}`),
		},
		FormatAnthropicMessages: {
			Format: FormatAnthropicMessages, Model: "demo-model", Stream: true, MaxTokens: 512,
			RawBody: []byte(`{"model":"demo-model","stream":true,"max_tokens":512,"system":"be brief","messages":[{"role":"user","content":"weather in Tokyo?"}],"tools":[{"name":"get_weather","description":"get weather","input_schema":{"type":"object"}}]}`),
		},
		FormatGemini: {
			Format: FormatGemini, Model: "demo-model", Stream: true, MaxTokens: 512,
			RawBody: []byte(`{"systemInstruction":{"parts":[{"text":"be brief"}]},"contents":[{"role":"user","parts":[{"text":"weather in Tokyo?"}]}],"tools":[{"functionDeclarations":[{"name":"get_weather","description":"get weather","parameters":{"type":"object"}}]}],"generationConfig":{"maxOutputTokens":512}}`),
		},
	}

	sampleResponses := map[Format][]byte{
		FormatOpenAIChat:        []byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"upstream-model","choices":[{"index":0,"message":{"role":"assistant","content":"Sunny 22C"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":4,"total_tokens":15}}`),
		FormatOpenAIResponses:   []byte(`{"id":"resp_1","object":"response","model":"upstream-model","status":"completed","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Sunny 22C"}]}],"usage":{"input_tokens":11,"output_tokens":4,"total_tokens":15}}`),
		FormatAnthropicMessages: []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"upstream-model","content":[{"type":"text","text":"Sunny 22C"}],"stop_reason":"end_turn","usage":{"input_tokens":11,"output_tokens":4}}`),
		FormatGemini:            []byte(`{"responseId":"gem_1","modelVersion":"upstream-model","candidates":[{"index":0,"finishReason":"STOP","content":{"role":"model","parts":[{"text":"Sunny 22C"}]}}],"usageMetadata":{"promptTokenCount":11,"candidatesTokenCount":4,"totalTokenCount":15}}`),
	}

	sampleStreams := map[Format][]byte{
		FormatOpenAIChat: []byte(
			"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Sunny \"}}]}\n\n" +
				"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"22C\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":4,\"total_tokens\":15}}\n\n" +
				"data: [DONE]\n\n",
		),
		FormatOpenAIResponses: []byte(
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Sunny \"}\n\n" +
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"22C\"}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":11,\"output_tokens\":4,\"total_tokens\":15}}}\n\n",
		),
		FormatAnthropicMessages: []byte(
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":11}}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Sunny \"}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"22C\"}}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		),
		FormatGemini: []byte(
			"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Sunny \"}]}}]}\n\n" +
				"data: {\"candidates\":[{\"finishReason\":\"STOP\",\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"22C\"}]}}],\"usageMetadata\":{\"promptTokenCount\":11,\"candidatesTokenCount\":4,\"totalTokenCount\":15}}\n\n",
		),
	}

	formats := []Format{FormatOpenAIChat, FormatOpenAIResponses, FormatAnthropicMessages, FormatGemini}
	for _, from := range formats {
		for _, to := range formats {
			t.Run(string(from)+"_to_"+string(to), func(t *testing.T) {
				convReq, err := ConvertRequest(from, to, sampleRequests[from], "mapped-model")
				if err != nil {
					t.Fatalf("ConvertRequest failed: %v", err)
				}
				if !json.Valid(convReq.Body) || !bytes.Contains(convReq.Body, []byte("weather in Tokyo?")) || !bytes.Contains(convReq.Body, []byte("get_weather")) {
					t.Fatalf("converted request lost fields: path=%s body=%s", convReq.Path, convReq.Body)
				}

				convResp, err := ConvertResponse(from, to, sampleResponses[from], "id_1", "client-model")
				if err != nil {
					t.Fatalf("ConvertResponse failed: %v", err)
				}
				if !json.Valid(convResp.Body) || !bytes.Contains(convResp.Body, []byte("Sunny 22C")) {
					t.Fatalf("converted response lost text: %s", convResp.Body)
				}
				if convResp.Usage.InputTokens != 11 || convResp.Usage.OutputTokens != 4 {
					t.Fatalf("converted response usage mismatch: %+v", convResp.Usage)
				}

				sc := NewStreamConverter(from, to, "id_1", "client-model")
				var combined bytes.Buffer
				raw := sampleStreams[from]
				// Feed in small chunks to verify arbitrary TCP boundary handling.
				for i := 0; i < len(raw); i += 17 {
					end := min(i+17, len(raw))
					frames, err := sc.FeedChunk(raw[i:end])
					if err != nil {
						t.Fatalf("FeedChunk failed: %v", err)
					}
					for _, frame := range frames {
						combined.Write(frame)
					}
				}
				finalFrames, usage, finish := sc.Finalize()
				for _, frame := range finalFrames {
					combined.Write(frame)
				}
				out := combined.String()
				if !strings.Contains(out, "Sunny ") || !strings.Contains(out, "22C") {
					t.Fatalf("stream conversion lost text: %s", out)
				}
				if usage.InputTokens != 11 || usage.OutputTokens != 4 {
					t.Fatalf("stream usage mismatch: %+v", usage)
				}
				if finish == "" {
					t.Fatal("expected non-empty finish reason")
				}
				if to == FormatOpenAIChat && !strings.Contains(out, "data: [DONE]\n\n") {
					t.Fatalf("missing [DONE] terminator in openai_chat stream: %s", out)
				}
				if to == FormatAnthropicMessages && !strings.Contains(out, "event: message_stop") {
					t.Fatalf("missing message_stop in anthropic stream: %s", out)
				}
				if to == FormatOpenAIResponses && !strings.Contains(out, "event: response.completed") {
					t.Fatalf("missing response.completed in responses stream: %s", out)
				}
			})
		}
	}
}
