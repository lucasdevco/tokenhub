package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ConvertedRequest is the rewritten upstream HTTP request produced by Translate Path.
type ConvertedRequest struct {
	Method      string
	Path        string
	RawQuery    string
	ContentType string
	Body        []byte
}

// ConvertedResponse is the rewritten downstream JSON response for non-streaming Translate Path.
type ConvertedResponse struct {
	ContentType  string
	Body         []byte
	Usage        Usage
	Model        string
	FinishReason string
}

// Canonical intermediate representation for 4x4 cross-protocol conversion.
type canonicalRequest struct {
	Model       string
	Stream      bool
	System      string
	Messages    []canonicalMessage
	Tools       []canonicalTool
	MaxTokens   int64
	Temperature *float64
	TopP        *float64
	Stop        []string
}

type canonicalMessage struct {
	Role  string // "user", "assistant", "tool"
	Parts []canonicalPart
}

type canonicalPart struct {
	Kind      string // "text", "thinking", "tool_use", "tool_result"
	Text      string
	ToolID    string
	ToolName  string
	ToolInput string // JSON string for tool_use arguments or tool_result content
}

type canonicalTool struct {
	Name        string
	Description string
	Parameters  json.RawMessage
}

type canonicalResponse struct {
	ID           string
	Model        string
	Parts        []canonicalPart
	FinishReason string // canonical OpenAI-style ("stop", "length", "tool_calls", "content_filter")
	Usage        Usage
}

type canonicalStreamDelta struct {
	Kind         string // "text", "thinking", "tool_start", "tool_args", "finish", "usage"
	Text         string
	ToolIndex    int
	ToolID       string
	ToolName     string
	ToolArgs     string
	FinishReason string
	Usage        *Usage
}

// ConvertRequest translates an ingress ParsedRequest from format `from` to target format `to`.
func ConvertRequest(from, to Format, req ParsedRequest, targetModel string) (ConvertedRequest, error) {
	if !from.Valid() || !to.Valid() {
		return ConvertedRequest{}, fmt.Errorf("protocol: unsupported conversion %q -> %q", from, to)
	}
	canonical, err := decodeCanonicalRequest(from, req)
	if err != nil {
		return ConvertedRequest{}, err
	}
	if strings.TrimSpace(targetModel) != "" {
		canonical.Model = strings.TrimSpace(targetModel)
	}
	return encodeCanonicalRequest(to, canonical)
}

// ConvertResponse translates a non-streaming upstream JSON response from `from` to `to`.
func ConvertResponse(from, to Format, body []byte, responseID, clientModel string) (ConvertedResponse, error) {
	if !from.Valid() || !to.Valid() {
		return ConvertedResponse{}, fmt.Errorf("protocol: unsupported response conversion %q -> %q", from, to)
	}
	canonical, err := decodeCanonicalResponse(from, body)
	if err != nil {
		return ConvertedResponse{}, err
	}
	if canonical.ID == "" {
		canonical.ID = responseID
	}
	if canonical.ID == "" {
		canonical.ID = "resp_tokenhub"
	}
	if clientModel != "" {
		canonical.Model = clientModel
	}
	encoded, err := encodeCanonicalResponse(to, canonical)
	if err != nil {
		return ConvertedResponse{}, err
	}
	return ConvertedResponse{
		ContentType:  "application/json",
		Body:         encoded,
		Usage:        canonical.Usage,
		Model:        canonical.Model,
		FinishReason: MapFinishReason(FormatOpenAIChat, to, canonical.FinishReason),
	}, nil
}

// --- Request decoding ---

func decodeCanonicalRequest(from Format, req ParsedRequest) (canonicalRequest, error) {
	c := canonicalRequest{
		Model:     req.Model,
		Stream:    req.Stream,
		MaxTokens: req.MaxTokens,
	}
	switch from {
	case FormatOpenAIChat:
		var in struct {
			Model       string   `json:"model"`
			Stream      bool     `json:"stream"`
			MaxTokens   int64    `json:"max_tokens"`
			MaxComp     int64    `json:"max_completion_tokens"`
			Temperature *float64 `json:"temperature"`
			TopP        *float64 `json:"top_p"`
			Stop        any      `json:"stop"`
			Messages    []struct {
				Role       string          `json:"role"`
				Content    json.RawMessage `json:"content"`
				ToolCallID string          `json:"tool_call_id"`
				Name       string          `json:"name"`
				ToolCalls  []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"messages"`
			Tools []struct {
				Function struct {
					Name        string          `json:"name"`
					Description string          `json:"description"`
					Parameters  json.RawMessage `json:"parameters"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(req.RawBody, &in); err != nil {
			return c, err
		}
		if in.Model != "" {
			c.Model = in.Model
		}
		c.Stream = in.Stream
		if in.MaxComp > 0 {
			c.MaxTokens = in.MaxComp
		} else if in.MaxTokens > 0 {
			c.MaxTokens = in.MaxTokens
		}
		c.Temperature = in.Temperature
		c.TopP = in.TopP
		c.Stop = parseStopSequences(in.Stop)
		var sysParts []string
		for _, m := range in.Messages {
			text := extractOpenAIContentText(m.Content)
			switch m.Role {
			case "system", "developer":
				if text != "" {
					sysParts = append(sysParts, text)
				}
			case "tool":
				c.Messages = append(c.Messages, canonicalMessage{
					Role: "tool",
					Parts: []canonicalPart{{
						Kind:      "tool_result",
						ToolID:    m.ToolCallID,
						ToolName:  m.Name,
						ToolInput: text,
					}},
				})
			default:
				msg := canonicalMessage{Role: m.Role}
				if text != "" {
					msg.Parts = append(msg.Parts, canonicalPart{Kind: "text", Text: text})
				}
				for _, tc := range m.ToolCalls {
					msg.Parts = append(msg.Parts, canonicalPart{
						Kind:      "tool_use",
						ToolID:    tc.ID,
						ToolName:  tc.Function.Name,
						ToolInput: tc.Function.Arguments,
					})
				}
				if len(msg.Parts) > 0 {
					c.Messages = append(c.Messages, msg)
				}
			}
		}
		c.System = strings.Join(sysParts, "\n")
		for _, t := range in.Tools {
			if t.Function.Name != "" {
				c.Tools = append(c.Tools, canonicalTool{
					Name:        t.Function.Name,
					Description: t.Function.Description,
					Parameters:  t.Function.Parameters,
				})
			}
		}

	case FormatOpenAIResponses:
		var in struct {
			Model           string          `json:"model"`
			Stream          bool            `json:"stream"`
			Instructions    string          `json:"instructions"`
			Input           json.RawMessage `json:"input"`
			MaxOutputTokens int64           `json:"max_output_tokens"`
			Temperature     *float64        `json:"temperature"`
			TopP            *float64        `json:"top_p"`
			Tools           []struct {
				Type        string          `json:"type"`
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(req.RawBody, &in); err != nil {
			return c, err
		}
		if in.Model != "" {
			c.Model = in.Model
		}
		c.Stream = in.Stream
		c.System = in.Instructions
		if in.MaxOutputTokens > 0 {
			c.MaxTokens = in.MaxOutputTokens
		}
		c.Temperature = in.Temperature
		c.TopP = in.TopP
		// Input can be a plain string or an array of input items.
		var simpleInput string
		if json.Unmarshal(in.Input, &simpleInput) == nil && simpleInput != "" {
			c.Messages = append(c.Messages, canonicalMessage{
				Role:  "user",
				Parts: []canonicalPart{{Kind: "text", Text: simpleInput}},
			})
		} else {
			var items []struct {
				Type      string          `json:"type"`
				Role      string          `json:"role"`
				Content   json.RawMessage `json:"content"`
				CallID    string          `json:"call_id"`
				Name      string          `json:"name"`
				Arguments string          `json:"arguments"`
				Output    string          `json:"output"`
			}
			if json.Unmarshal(in.Input, &items) == nil {
				for _, item := range items {
					switch item.Type {
					case "function_call":
						c.Messages = append(c.Messages, canonicalMessage{
							Role: "assistant",
							Parts: []canonicalPart{{
								Kind:      "tool_use",
								ToolID:    item.CallID,
								ToolName:  item.Name,
								ToolInput: item.Arguments,
							}},
						})
					case "function_call_output":
						c.Messages = append(c.Messages, canonicalMessage{
							Role: "tool",
							Parts: []canonicalPart{{
								Kind:      "tool_result",
								ToolID:    item.CallID,
								ToolName:  item.Name,
								ToolInput: item.Output,
							}},
						})
					default:
						role := item.Role
						if role == "" {
							role = "user"
						}
						text := extractOpenAIContentText(item.Content)
						if role == "system" || role == "developer" {
							if c.System != "" && text != "" {
								c.System += "\n" + text
							} else if text != "" {
								c.System = text
							}
						} else if text != "" {
							c.Messages = append(c.Messages, canonicalMessage{
								Role:  role,
								Parts: []canonicalPart{{Kind: "text", Text: text}},
							})
						}
					}
				}
			}
		}
		for _, t := range in.Tools {
			if t.Name != "" {
				c.Tools = append(c.Tools, canonicalTool{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  t.Parameters,
				})
			}
		}

	case FormatAnthropicMessages:
		var in struct {
			Model         string          `json:"model"`
			Stream        bool            `json:"stream"`
			MaxTokens     int64           `json:"max_tokens"`
			Temperature   *float64        `json:"temperature"`
			TopP          *float64        `json:"top_p"`
			StopSequences []string        `json:"stop_sequences"`
			System        json.RawMessage `json:"system"`
			Messages      []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				InputSchema json.RawMessage `json:"input_schema"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(req.RawBody, &in); err != nil {
			return c, err
		}
		if in.Model != "" {
			c.Model = in.Model
		}
		c.Stream = in.Stream
		if in.MaxTokens > 0 {
			c.MaxTokens = in.MaxTokens
		}
		c.Temperature = in.Temperature
		c.TopP = in.TopP
		c.Stop = in.StopSequences
		c.System = extractOpenAIContentText(in.System)
		for _, m := range in.Messages {
			var str string
			if json.Unmarshal(m.Content, &str) == nil {
				c.Messages = append(c.Messages, canonicalMessage{
					Role:  m.Role,
					Parts: []canonicalPart{{Kind: "text", Text: str}},
				})
				continue
			}
			var blocks []struct {
				Type      string          `json:"type"`
				Text      string          `json:"text"`
				Thinking  string          `json:"thinking"`
				ID        string          `json:"id"`
				Name      string          `json:"name"`
				Input     json.RawMessage `json:"input"`
				ToolUseID string          `json:"tool_use_id"`
				Content   json.RawMessage `json:"content"`
			}
			if json.Unmarshal(m.Content, &blocks) == nil {
				msg := canonicalMessage{Role: m.Role}
				for _, b := range blocks {
					switch b.Type {
					case "text":
						msg.Parts = append(msg.Parts, canonicalPart{Kind: "text", Text: b.Text})
					case "thinking":
						msg.Parts = append(msg.Parts, canonicalPart{Kind: "thinking", Text: b.Thinking})
					case "tool_use":
						msg.Parts = append(msg.Parts, canonicalPart{
							Kind:      "tool_use",
							ToolID:    b.ID,
							ToolName:  b.Name,
							ToolInput: string(b.Input),
						})
					case "tool_result":
						c.Messages = append(c.Messages, canonicalMessage{
							Role: "tool",
							Parts: []canonicalPart{{
								Kind:      "tool_result",
								ToolID:    b.ToolUseID,
								ToolInput: extractOpenAIContentText(b.Content),
							}},
						})
					}
				}
				if len(msg.Parts) > 0 {
					c.Messages = append(c.Messages, msg)
				}
			}
		}
		for _, t := range in.Tools {
			if t.Name != "" {
				c.Tools = append(c.Tools, canonicalTool{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  t.InputSchema,
				})
			}
		}

	case FormatGemini:
		var in struct {
			SystemInstruction *struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"systemInstruction"`
			Contents []struct {
				Role  string `json:"role"`
				Parts []struct {
					Text         string `json:"text"`
					Thought      bool   `json:"thought"`
					FunctionCall *struct {
						Name string          `json:"name"`
						Args json.RawMessage `json:"args"`
					} `json:"functionCall"`
					FunctionResponse *struct {
						Name     string          `json:"name"`
						Response json.RawMessage `json:"response"`
					} `json:"functionResponse"`
				} `json:"parts"`
			} `json:"contents"`
			Tools []struct {
				FunctionDeclarations []struct {
					Name        string          `json:"name"`
					Description string          `json:"description"`
					Parameters  json.RawMessage `json:"parameters"`
				} `json:"functionDeclarations"`
			} `json:"tools"`
			GenerationConfig *struct {
				MaxOutputTokens int64    `json:"maxOutputTokens"`
				Temperature     *float64 `json:"temperature"`
				TopP            *float64 `json:"topP"`
				StopSequences   []string `json:"stopSequences"`
			} `json:"generationConfig"`
		}
		if err := json.Unmarshal(req.RawBody, &in); err != nil {
			return c, err
		}
		if in.SystemInstruction != nil {
			var parts []string
			for _, p := range in.SystemInstruction.Parts {
				if p.Text != "" {
					parts = append(parts, p.Text)
				}
			}
			c.System = strings.Join(parts, "\n")
		}
		if in.GenerationConfig != nil {
			if in.GenerationConfig.MaxOutputTokens > 0 {
				c.MaxTokens = in.GenerationConfig.MaxOutputTokens
			}
			c.Temperature = in.GenerationConfig.Temperature
			c.TopP = in.GenerationConfig.TopP
			c.Stop = in.GenerationConfig.StopSequences
		}
		for _, content := range in.Contents {
			role := content.Role
			if role == "model" {
				role = "assistant"
			} else if role == "" {
				role = "user"
			}
			msg := canonicalMessage{Role: role}
			for i, p := range content.Parts {
				switch {
				case p.FunctionCall != nil:
					msg.Parts = append(msg.Parts, canonicalPart{
						Kind:      "tool_use",
						ToolID:    fmt.Sprintf("call_%s_%d", p.FunctionCall.Name, i),
						ToolName:  p.FunctionCall.Name,
						ToolInput: string(p.FunctionCall.Args),
					})
				case p.FunctionResponse != nil:
					c.Messages = append(c.Messages, canonicalMessage{
						Role: "tool",
						Parts: []canonicalPart{{
							Kind:      "tool_result",
							ToolID:    p.FunctionResponse.Name,
							ToolName:  p.FunctionResponse.Name,
							ToolInput: string(p.FunctionResponse.Response),
						}},
					})
				case p.Thought && p.Text != "":
					msg.Parts = append(msg.Parts, canonicalPart{Kind: "thinking", Text: p.Text})
				case p.Text != "":
					msg.Parts = append(msg.Parts, canonicalPart{Kind: "text", Text: p.Text})
				}
			}
			if len(msg.Parts) > 0 {
				c.Messages = append(c.Messages, msg)
			}
		}
		for _, t := range in.Tools {
			for _, fn := range t.FunctionDeclarations {
				c.Tools = append(c.Tools, canonicalTool{
					Name:        fn.Name,
					Description: fn.Description,
					Parameters:  fn.Parameters,
				})
			}
		}
	}
	return c, nil
}

// --- Request encoding ---

func encodeCanonicalRequest(to Format, c canonicalRequest) (ConvertedRequest, error) {
	switch to {
	case FormatOpenAIChat:
		msgs := make([]map[string]any, 0, len(c.Messages)+1)
		if c.System != "" {
			msgs = append(msgs, map[string]any{"role": "system", "content": c.System})
		}
		for _, m := range c.Messages {
			if m.Role == "tool" {
				for _, p := range m.Parts {
					msgs = append(msgs, map[string]any{
						"role":         "tool",
						"tool_call_id": p.ToolID,
						"content":      p.ToolInput,
					})
				}
				continue
			}
			var texts []string
			var toolCalls []map[string]any
			for _, p := range m.Parts {
				switch p.Kind {
				case "text":
					texts = append(texts, p.Text)
				case "tool_use":
					args := p.ToolInput
					if args == "" {
						args = "{}"
					}
					toolCalls = append(toolCalls, map[string]any{
						"id":   p.ToolID,
						"type": "function",
						"function": map[string]any{
							"name":      p.ToolName,
							"arguments": args,
						},
					})
				}
			}
			entry := map[string]any{"role": m.Role}
			if len(texts) > 0 {
				entry["content"] = strings.Join(texts, "")
			} else if len(toolCalls) > 0 {
				entry["content"] = nil
			}
			if len(toolCalls) > 0 {
				entry["tool_calls"] = toolCalls
			}
			msgs = append(msgs, entry)
		}
		payload := map[string]any{
			"model":    c.Model,
			"messages": msgs,
			"stream":   c.Stream,
		}
		if c.Stream {
			payload["stream_options"] = map[string]any{"include_usage": true}
		}
		if c.MaxTokens > 0 {
			payload["max_tokens"] = c.MaxTokens
		}
		if c.Temperature != nil {
			payload["temperature"] = *c.Temperature
		}
		if c.TopP != nil {
			payload["top_p"] = *c.TopP
		}
		if len(c.Stop) > 0 {
			payload["stop"] = c.Stop
		}
		if len(c.Tools) > 0 {
			tools := make([]map[string]any, 0, len(c.Tools))
			for _, t := range c.Tools {
				fn := map[string]any{"name": t.Name, "description": t.Description}
				if len(t.Parameters) > 0 {
					fn["parameters"] = json.RawMessage(t.Parameters)
				}
				tools = append(tools, map[string]any{"type": "function", "function": fn})
			}
			payload["tools"] = tools
		}
		body, err := json.Marshal(payload)
		return ConvertedRequest{
			Method:      http.MethodPost,
			Path:        "/v1/chat/completions",
			ContentType: "application/json",
			Body:        body,
		}, err

	case FormatOpenAIResponses:
		input := make([]map[string]any, 0, len(c.Messages))
		for _, m := range c.Messages {
			if m.Role == "tool" {
				for _, p := range m.Parts {
					input = append(input, map[string]any{
						"type":    "function_call_output",
						"call_id": p.ToolID,
						"output":  p.ToolInput,
					})
				}
				continue
			}
			var texts []string
			for _, p := range m.Parts {
				switch p.Kind {
				case "text":
					texts = append(texts, p.Text)
				case "tool_use":
					input = append(input, map[string]any{
						"type":      "function_call",
						"call_id":   p.ToolID,
						"name":      p.ToolName,
						"arguments": p.ToolInput,
					})
				}
			}
			if len(texts) > 0 {
				input = append(input, map[string]any{
					"role":    m.Role,
					"content": strings.Join(texts, ""),
				})
			}
		}
		payload := map[string]any{
			"model":  c.Model,
			"input":  input,
			"stream": c.Stream,
		}
		if c.System != "" {
			payload["instructions"] = c.System
		}
		if c.MaxTokens > 0 {
			payload["max_output_tokens"] = c.MaxTokens
		}
		if c.Temperature != nil {
			payload["temperature"] = *c.Temperature
		}
		if c.TopP != nil {
			payload["top_p"] = *c.TopP
		}
		if len(c.Tools) > 0 {
			tools := make([]map[string]any, 0, len(c.Tools))
			for _, t := range c.Tools {
				entry := map[string]any{"type": "function", "name": t.Name, "description": t.Description}
				if len(t.Parameters) > 0 {
					entry["parameters"] = json.RawMessage(t.Parameters)
				}
				tools = append(tools, entry)
			}
			payload["tools"] = tools
		}
		body, err := json.Marshal(payload)
		return ConvertedRequest{
			Method:      http.MethodPost,
			Path:        "/v1/responses",
			ContentType: "application/json",
			Body:        body,
		}, err

	case FormatAnthropicMessages:
		maxTokens := c.MaxTokens
		if maxTokens <= 0 {
			maxTokens = 4096
		}
		msgs := make([]map[string]any, 0, len(c.Messages))
		for _, m := range c.Messages {
			role := m.Role
			if role == "tool" {
				role = "user"
			}
			blocks := make([]map[string]any, 0, len(m.Parts))
			for _, p := range m.Parts {
				switch p.Kind {
				case "text":
					blocks = append(blocks, map[string]any{"type": "text", "text": p.Text})
				case "thinking":
					blocks = append(blocks, map[string]any{"type": "thinking", "thinking": p.Text})
				case "tool_use":
					raw := json.RawMessage("{}")
					if json.Valid([]byte(p.ToolInput)) {
						raw = json.RawMessage(p.ToolInput)
					}
					blocks = append(blocks, map[string]any{
						"type":  "tool_use",
						"id":    p.ToolID,
						"name":  p.ToolName,
						"input": raw,
					})
				case "tool_result":
					blocks = append(blocks, map[string]any{
						"type":        "tool_result",
						"tool_use_id": p.ToolID,
						"content":     p.ToolInput,
					})
				}
			}
			if len(blocks) > 0 {
				msgs = append(msgs, map[string]any{"role": role, "content": blocks})
			}
		}
		payload := map[string]any{
			"model":      c.Model,
			"max_tokens": maxTokens,
			"messages":   msgs,
			"stream":     c.Stream,
		}
		if c.System != "" {
			payload["system"] = c.System
		}
		if c.Temperature != nil {
			payload["temperature"] = *c.Temperature
		}
		if c.TopP != nil {
			payload["top_p"] = *c.TopP
		}
		if len(c.Stop) > 0 {
			payload["stop_sequences"] = c.Stop
		}
		if len(c.Tools) > 0 {
			tools := make([]map[string]any, 0, len(c.Tools))
			for _, t := range c.Tools {
				schema := json.RawMessage(`{"type":"object","properties":{}}`)
				if len(t.Parameters) > 0 && json.Valid(t.Parameters) {
					schema = json.RawMessage(t.Parameters)
				}
				tools = append(tools, map[string]any{
					"name":         t.Name,
					"description":  t.Description,
					"input_schema": schema,
				})
			}
			payload["tools"] = tools
		}
		body, err := json.Marshal(payload)
		return ConvertedRequest{
			Method:      http.MethodPost,
			Path:        "/v1/messages",
			ContentType: "application/json",
			Body:        body,
		}, err

	case FormatGemini:
		contents := make([]map[string]any, 0, len(c.Messages))
		for _, m := range c.Messages {
			role := "user"
			if m.Role == "assistant" {
				role = "model"
			}
			parts := make([]map[string]any, 0, len(m.Parts))
			for _, p := range m.Parts {
				switch p.Kind {
				case "text":
					parts = append(parts, map[string]any{"text": p.Text})
				case "thinking":
					parts = append(parts, map[string]any{"text": p.Text, "thought": true})
				case "tool_use":
					args := json.RawMessage("{}")
					if json.Valid([]byte(p.ToolInput)) {
						args = json.RawMessage(p.ToolInput)
					}
					parts = append(parts, map[string]any{
						"functionCall": map[string]any{
							"name": p.ToolName,
							"args": args,
						},
					})
				case "tool_result":
					name := p.ToolName
					if name == "" {
						name = p.ToolID
					}
					respVal := map[string]any{"result": p.ToolInput}
					if json.Valid([]byte(p.ToolInput)) {
						var obj map[string]any
						if json.Unmarshal([]byte(p.ToolInput), &obj) == nil && obj != nil {
							respVal = obj
						}
					}
					parts = append(parts, map[string]any{
						"functionResponse": map[string]any{
							"name":     name,
							"response": respVal,
						},
					})
				}
			}
			if len(parts) > 0 {
				contents = append(contents, map[string]any{"role": role, "parts": parts})
			}
		}
		payload := map[string]any{"contents": contents}
		if c.System != "" {
			payload["systemInstruction"] = map[string]any{
				"parts": []map[string]any{{"text": c.System}},
			}
		}
		genCfg := map[string]any{}
		if c.MaxTokens > 0 {
			genCfg["maxOutputTokens"] = c.MaxTokens
		}
		if c.Temperature != nil {
			genCfg["temperature"] = *c.Temperature
		}
		if c.TopP != nil {
			genCfg["topP"] = *c.TopP
		}
		if len(c.Stop) > 0 {
			genCfg["stopSequences"] = c.Stop
		}
		if len(genCfg) > 0 {
			payload["generationConfig"] = genCfg
		}
		if len(c.Tools) > 0 {
			decls := make([]map[string]any, 0, len(c.Tools))
			for _, t := range c.Tools {
				entry := map[string]any{"name": t.Name, "description": t.Description}
				if len(t.Parameters) > 0 && json.Valid(t.Parameters) {
					entry["parameters"] = json.RawMessage(t.Parameters)
				}
				decls = append(decls, entry)
			}
			payload["tools"] = []map[string]any{{"functionDeclarations": decls}}
		}
		body, err := json.Marshal(payload)
		action := ":generateContent"
		rawQuery := ""
		if c.Stream {
			action = ":streamGenerateContent"
			rawQuery = "alt=sse"
		}
		return ConvertedRequest{
			Method:      http.MethodPost,
			Path:        "/v1beta/models/" + url.PathEscape(c.Model) + action,
			RawQuery:    rawQuery,
			ContentType: "application/json",
			Body:        body,
		}, err
	}
	return ConvertedRequest{}, fmt.Errorf("protocol: unsupported target format %q", to)
}

// --- Non-streaming response decoding & encoding ---

func decodeCanonicalResponse(from Format, body []byte) (canonicalResponse, error) {
	obs := NewStreamObserver(from, time.Time{}, false)
	obs.Feed(body, time.Time{})
	observed := obs.Finish()
	c := canonicalResponse{
		Model:        observed.Model,
		Usage:        observed.Usage,
		FinishReason: MapFinishReason(from, FormatOpenAIChat, observed.FinishReason),
	}

	switch from {
	case FormatOpenAIChat:
		var in struct {
			ID      string `json:"id"`
			Model   string `json:"model"`
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Message      struct {
					Content   string `json:"content"`
					Reasoning string `json:"reasoning_content"`
					ToolCalls []struct {
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(body, &in); err != nil {
			return c, err
		}
		c.ID = in.ID
		if in.Model != "" {
			c.Model = in.Model
		}
		if len(in.Choices) > 0 {
			m := in.Choices[0].Message
			if m.Reasoning != "" {
				c.Parts = append(c.Parts, canonicalPart{Kind: "thinking", Text: m.Reasoning})
			}
			if m.Content != "" {
				c.Parts = append(c.Parts, canonicalPart{Kind: "text", Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				c.Parts = append(c.Parts, canonicalPart{
					Kind:      "tool_use",
					ToolID:    tc.ID,
					ToolName:  tc.Function.Name,
					ToolInput: tc.Function.Arguments,
				})
			}
		}

	case FormatOpenAIResponses:
		var in struct {
			ID     string `json:"id"`
			Model  string `json:"model"`
			Output []struct {
				Type      string `json:"type"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
				Content   []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"output"`
		}
		if err := json.Unmarshal(body, &in); err != nil {
			return c, err
		}
		c.ID = in.ID
		if in.Model != "" {
			c.Model = in.Model
		}
		for _, item := range in.Output {
			switch item.Type {
			case "function_call":
				c.Parts = append(c.Parts, canonicalPart{
					Kind:      "tool_use",
					ToolID:    item.CallID,
					ToolName:  item.Name,
					ToolInput: item.Arguments,
				})
				if c.FinishReason == "stop" || c.FinishReason == "" {
					c.FinishReason = "tool_calls"
				}
			default:
				for _, part := range item.Content {
					if part.Text != "" {
						c.Parts = append(c.Parts, canonicalPart{Kind: "text", Text: part.Text})
					}
				}
			}
		}

	case FormatAnthropicMessages:
		var in struct {
			ID      string `json:"id"`
			Model   string `json:"model"`
			Content []struct {
				Type     string          `json:"type"`
				Text     string          `json:"text"`
				Thinking string          `json:"thinking"`
				ID       string          `json:"id"`
				Name     string          `json:"name"`
				Input    json.RawMessage `json:"input"`
			} `json:"content"`
		}
		if err := json.Unmarshal(body, &in); err != nil {
			return c, err
		}
		c.ID = in.ID
		if in.Model != "" {
			c.Model = in.Model
		}
		for _, b := range in.Content {
			switch b.Type {
			case "text":
				c.Parts = append(c.Parts, canonicalPart{Kind: "text", Text: b.Text})
			case "thinking":
				c.Parts = append(c.Parts, canonicalPart{Kind: "thinking", Text: b.Thinking})
			case "tool_use":
				c.Parts = append(c.Parts, canonicalPart{
					Kind:      "tool_use",
					ToolID:    b.ID,
					ToolName:  b.Name,
					ToolInput: string(b.Input),
				})
			}
		}

	case FormatGemini:
		var in struct {
			ResponseID   string `json:"responseId"`
			ModelVersion string `json:"modelVersion"`
			Candidates   []struct {
				Content *struct {
					Parts []struct {
						Text         string `json:"text"`
						Thought      bool   `json:"thought"`
						FunctionCall *struct {
							Name string          `json:"name"`
							Args json.RawMessage `json:"args"`
						} `json:"functionCall"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
		}
		if err := json.Unmarshal(body, &in); err != nil {
			return c, err
		}
		c.ID = in.ResponseID
		if in.ModelVersion != "" {
			c.Model = in.ModelVersion
		}
		if len(in.Candidates) > 0 && in.Candidates[0].Content != nil {
			for i, p := range in.Candidates[0].Content.Parts {
				switch {
				case p.FunctionCall != nil:
					c.Parts = append(c.Parts, canonicalPart{
						Kind:      "tool_use",
						ToolID:    fmt.Sprintf("call_%s_%d", p.FunctionCall.Name, i),
						ToolName:  p.FunctionCall.Name,
						ToolInput: string(p.FunctionCall.Args),
					})
					c.FinishReason = "tool_calls"
				case p.Thought && p.Text != "":
					c.Parts = append(c.Parts, canonicalPart{Kind: "thinking", Text: p.Text})
				case p.Text != "":
					c.Parts = append(c.Parts, canonicalPart{Kind: "text", Text: p.Text})
				}
			}
		}
	}
	if c.FinishReason == "" {
		c.FinishReason = "stop"
	}
	return c, nil
}

func encodeCanonicalResponse(to Format, c canonicalResponse) ([]byte, error) {
	switch to {
	case FormatOpenAIChat:
		var textBuf, thinkBuf strings.Builder
		var toolCalls []map[string]any
		for _, p := range c.Parts {
			switch p.Kind {
			case "text":
				textBuf.WriteString(p.Text)
			case "thinking":
				thinkBuf.WriteString(p.Text)
			case "tool_use":
				args := p.ToolInput
				if args == "" {
					args = "{}"
				}
				toolCalls = append(toolCalls, map[string]any{
					"id":   p.ToolID,
					"type": "function",
					"function": map[string]any{
						"name":      p.ToolName,
						"arguments": args,
					},
				})
			}
		}
		msg := map[string]any{"role": "assistant", "content": textBuf.String()}
		if thinkBuf.Len() > 0 {
			msg["reasoning_content"] = thinkBuf.String()
		}
		if len(toolCalls) > 0 {
			msg["tool_calls"] = toolCalls
		}
		total := c.Usage.TotalTokens
		if total == 0 {
			total = c.Usage.InputTokens + c.Usage.OutputTokens
		}
		return json.Marshal(map[string]any{
			"id":     c.ID,
			"object": "chat.completion",
			"model":  c.Model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       msg,
				"finish_reason": c.FinishReason,
			}},
			"usage": map[string]any{
				"prompt_tokens":     c.Usage.InputTokens,
				"completion_tokens": c.Usage.OutputTokens,
				"total_tokens":      total,
			},
		})

	case FormatOpenAIResponses:
		output := make([]map[string]any, 0, len(c.Parts))
		var textParts []map[string]any
		for _, p := range c.Parts {
			switch p.Kind {
			case "text":
				textParts = append(textParts, map[string]any{"type": "output_text", "text": p.Text})
			case "tool_use":
				output = append(output, map[string]any{
					"type":      "function_call",
					"call_id":   p.ToolID,
					"name":      p.ToolName,
					"arguments": p.ToolInput,
				})
			}
		}
		if len(textParts) > 0 {
			output = append([]map[string]any{{
				"type":    "message",
				"role":    "assistant",
				"status":  "completed",
				"content": textParts,
			}}, output...)
		}
		total := c.Usage.TotalTokens
		if total == 0 {
			total = c.Usage.InputTokens + c.Usage.OutputTokens
		}
		return json.Marshal(map[string]any{
			"id":     c.ID,
			"object": "response",
			"model":  c.Model,
			"status": MapFinishReason(FormatOpenAIChat, FormatOpenAIResponses, c.FinishReason),
			"output": output,
			"usage": map[string]any{
				"input_tokens":  c.Usage.InputTokens,
				"output_tokens": c.Usage.OutputTokens,
				"total_tokens":  total,
			},
		})

	case FormatAnthropicMessages:
		content := make([]map[string]any, 0, len(c.Parts))
		for _, p := range c.Parts {
			switch p.Kind {
			case "text":
				content = append(content, map[string]any{"type": "text", "text": p.Text})
			case "thinking":
				content = append(content, map[string]any{"type": "thinking", "thinking": p.Text})
			case "tool_use":
				raw := json.RawMessage("{}")
				if json.Valid([]byte(p.ToolInput)) {
					raw = json.RawMessage(p.ToolInput)
				}
				content = append(content, map[string]any{
					"type":  "tool_use",
					"id":    p.ToolID,
					"name":  p.ToolName,
					"input": raw,
				})
			}
		}
		return json.Marshal(map[string]any{
			"id":          c.ID,
			"type":        "message",
			"role":        "assistant",
			"model":       c.Model,
			"content":     content,
			"stop_reason": MapFinishReason(FormatOpenAIChat, FormatAnthropicMessages, c.FinishReason),
			"usage": map[string]any{
				"input_tokens":  c.Usage.InputTokens,
				"output_tokens": c.Usage.OutputTokens,
			},
		})

	case FormatGemini:
		parts := make([]map[string]any, 0, len(c.Parts))
		for _, p := range c.Parts {
			switch p.Kind {
			case "text":
				parts = append(parts, map[string]any{"text": p.Text})
			case "thinking":
				parts = append(parts, map[string]any{"text": p.Text, "thought": true})
			case "tool_use":
				args := json.RawMessage("{}")
				if json.Valid([]byte(p.ToolInput)) {
					args = json.RawMessage(p.ToolInput)
				}
				parts = append(parts, map[string]any{
					"functionCall": map[string]any{
						"name": p.ToolName,
						"args": args,
					},
				})
			}
		}
		total := c.Usage.TotalTokens
		if total == 0 {
			total = c.Usage.InputTokens + c.Usage.OutputTokens
		}
		return json.Marshal(map[string]any{
			"responseId":   c.ID,
			"modelVersion": c.Model,
			"candidates": []map[string]any{{
				"index":        0,
				"finishReason": MapFinishReason(FormatOpenAIChat, FormatGemini, c.FinishReason),
				"content": map[string]any{
					"role":  "model",
					"parts": parts,
				},
			}},
			"usageMetadata": map[string]any{
				"promptTokenCount":     c.Usage.InputTokens,
				"candidatesTokenCount": c.Usage.OutputTokens,
				"totalTokenCount":      total,
			},
		})
	}
	return nil, fmt.Errorf("protocol: unsupported response target format %q", to)
}

// --- Streaming SSE 4x4 state machine ---

// StreamConverter incrementally translates upstream SSE frames from `from` format
// into downstream SSE frames in `to` format, tracking tool calls, block indices,
// sequence numbers, and cumulative Usage.
type StreamConverter struct {
	from, to       Format
	responseID     string
	model          string
	buf            []byte
	eventData      []byte
	usage          Usage
	finishReason   string
	started        bool
	finalized      bool
	seq            int
	activeBlockIdx int
	activeBlockTyp string // "", "text", "thinking", "tool_use"
	nextBlockIdx   int
	toolCount      int
	accumText      strings.Builder
}

func NewStreamConverter(from, to Format, responseID, clientModel string) *StreamConverter {
	if responseID == "" {
		responseID = "resp_tokenhub"
	}
	return &StreamConverter{
		from:           from,
		to:             to,
		responseID:     responseID,
		model:          clientModel,
		activeBlockIdx: -1,
	}
}

// FeedChunk ingests raw upstream SSE bytes and returns zero or more downstream SSE frames.
func (sc *StreamConverter) FeedChunk(raw []byte) ([][]byte, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	sc.buf = append(sc.buf, raw...)
	var out [][]byte
	for {
		line, rest, ok := bytes.Cut(sc.buf, []byte{'\n'})
		if !ok {
			break
		}
		sc.buf = rest
		trimmed := bytes.TrimSuffix(line, []byte{'\r'})
		if len(trimmed) == 0 {
			if len(sc.eventData) > 0 {
				frames := sc.handleEventPayload(bytes.TrimSpace(sc.eventData))
				out = append(out, frames...)
				sc.eventData = sc.eventData[:0]
			}
			continue
		}
		if val, ok := bytes.CutPrefix(trimmed, []byte("data:")); ok {
			val = bytes.TrimPrefix(val, []byte{' '})
			sc.eventData = append(sc.eventData, val...)
			sc.eventData = append(sc.eventData, '\n')
		}
	}
	return out, nil
}

// Finalize flushes any remaining buffered event and emits protocol-required terminal SSE frames.
func (sc *StreamConverter) Finalize() ([][]byte, Usage, string) {
	var out [][]byte
	if len(sc.eventData) > 0 {
		out = append(out, sc.handleEventPayload(bytes.TrimSpace(sc.eventData))...)
		sc.eventData = nil
	}
	if !sc.finalized {
		sc.finalized = true
		if sc.finishReason == "" {
			sc.finishReason = "stop"
		}
		out = append(out, sc.emitTerminal()...)
	}
	return out, sc.usage, MapFinishReason(FormatOpenAIChat, sc.to, sc.finishReason)
}

func (sc *StreamConverter) handleEventPayload(data []byte) [][]byte {
	if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
		return nil
	}
	deltas := sc.decodeStreamDeltas(data)
	var out [][]byte
	for _, d := range deltas {
		if d.Usage != nil {
			sc.usage = sc.usage.MergeNonZero(*d.Usage)
		}
		if d.FinishReason != "" {
			sc.finishReason = d.FinishReason
		}
		out = append(out, sc.encodeDelta(d)...)
	}
	return out
}

func (sc *StreamConverter) decodeStreamDeltas(data []byte) []canonicalStreamDelta {
	var deltas []canonicalStreamDelta
	switch sc.from {
	case FormatOpenAIChat:
		var p struct {
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					Content   string `json:"content"`
					Reasoning string `json:"reasoning_content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int64 `json:"prompt_tokens"`
				CompletionTokens int64 `json:"completion_tokens"`
				TotalTokens      int64 `json:"total_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(data, &p) != nil {
			return nil
		}
		for _, c := range p.Choices {
			if c.Delta.Reasoning != "" {
				deltas = append(deltas, canonicalStreamDelta{Kind: "thinking", Text: c.Delta.Reasoning})
			}
			if c.Delta.Content != "" {
				deltas = append(deltas, canonicalStreamDelta{Kind: "text", Text: c.Delta.Content})
			}
			for _, tc := range c.Delta.ToolCalls {
				if tc.ID != "" || tc.Function.Name != "" {
					deltas = append(deltas, canonicalStreamDelta{
						Kind:      "tool_start",
						ToolIndex: tc.Index,
						ToolID:    tc.ID,
						ToolName:  tc.Function.Name,
					})
				}
				if tc.Function.Arguments != "" {
					deltas = append(deltas, canonicalStreamDelta{
						Kind:      "tool_args",
						ToolIndex: tc.Index,
						ToolArgs:  tc.Function.Arguments,
					})
				}
			}
			if c.FinishReason != "" {
				deltas = append(deltas, canonicalStreamDelta{Kind: "finish", FinishReason: c.FinishReason})
			}
		}
		if p.Usage != nil {
			deltas = append(deltas, canonicalStreamDelta{
				Kind: "usage",
				Usage: &Usage{
					InputTokens:  p.Usage.PromptTokens,
					OutputTokens: p.Usage.CompletionTokens,
					TotalTokens:  p.Usage.TotalTokens,
				},
			})
		}

	case FormatOpenAIResponses:
		var p struct {
			Type     string          `json:"type"`
			Delta    json.RawMessage `json:"delta"`
			Item     *struct {
				Type   string `json:"type"`
				CallID string `json:"call_id"`
				Name   string `json:"name"`
			} `json:"item"`
			Response *struct {
				Status string `json:"status"`
				Usage  *struct {
					InputTokens  int64 `json:"input_tokens"`
					OutputTokens int64 `json:"output_tokens"`
					TotalTokens  int64 `json:"total_tokens"`
				} `json:"usage"`
			} `json:"response"`
		}
		if json.Unmarshal(data, &p) != nil {
			return nil
		}
		switch p.Type {
		case "response.output_text.delta":
			var txt string
			if json.Unmarshal(p.Delta, &txt) == nil && txt != "" {
				deltas = append(deltas, canonicalStreamDelta{Kind: "text", Text: txt})
			}
		case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
			var txt string
			if json.Unmarshal(p.Delta, &txt) == nil && txt != "" {
				deltas = append(deltas, canonicalStreamDelta{Kind: "thinking", Text: txt})
			}
		case "response.output_item.added":
			if p.Item != nil && p.Item.Type == "function_call" {
				idx := sc.toolCount
				sc.toolCount++
				deltas = append(deltas, canonicalStreamDelta{
					Kind:      "tool_start",
					ToolIndex: idx,
					ToolID:    p.Item.CallID,
					ToolName:  p.Item.Name,
				})
			}
		case "response.function_call_arguments.delta":
			var args string
			if json.Unmarshal(p.Delta, &args) == nil && args != "" {
				idx := sc.toolCount - 1
				if idx < 0 {
					idx = 0
				}
				deltas = append(deltas, canonicalStreamDelta{Kind: "tool_args", ToolIndex: idx, ToolArgs: args})
			}
		case "response.completed", "response.incomplete":
			if p.Response != nil {
				if p.Response.Usage != nil {
					deltas = append(deltas, canonicalStreamDelta{
						Kind: "usage",
						Usage: &Usage{
							InputTokens:  p.Response.Usage.InputTokens,
							OutputTokens: p.Response.Usage.OutputTokens,
							TotalTokens:  p.Response.Usage.TotalTokens,
						},
					})
				}
				deltas = append(deltas, canonicalStreamDelta{
					Kind:         "finish",
					FinishReason: MapFinishReason(FormatOpenAIResponses, FormatOpenAIChat, p.Response.Status),
				})
			}
		}

	case FormatAnthropicMessages:
		var p struct {
			Type         string                 `json:"type"`
			Usage        *anthropicUsagePayload `json:"usage"`
			Message      *struct {
				Usage *anthropicUsagePayload `json:"usage"`
			} `json:"message"`
			ContentBlock *struct {
				Type string `json:"type"`
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"content_block"`
			Delta *struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
		}
		if json.Unmarshal(data, &p) != nil {
			return nil
		}
		switch p.Type {
		case "message_start":
			if p.Message != nil && p.Message.Usage != nil {
				u := p.Message.Usage.toUsage()
				deltas = append(deltas, canonicalStreamDelta{Kind: "usage", Usage: &u})
			}
		case "content_block_start":
			if p.ContentBlock != nil && p.ContentBlock.Type == "tool_use" {
				idx := sc.toolCount
				sc.toolCount++
				deltas = append(deltas, canonicalStreamDelta{
					Kind:      "tool_start",
					ToolIndex: idx,
					ToolID:    p.ContentBlock.ID,
					ToolName:  p.ContentBlock.Name,
				})
			}
		case "content_block_delta":
			if p.Delta != nil {
				if p.Delta.Text != "" {
					deltas = append(deltas, canonicalStreamDelta{Kind: "text", Text: p.Delta.Text})
				}
				if p.Delta.Thinking != "" {
					deltas = append(deltas, canonicalStreamDelta{Kind: "thinking", Text: p.Delta.Thinking})
				}
				if p.Delta.PartialJSON != "" {
					idx := sc.toolCount - 1
					if idx < 0 {
						idx = 0
					}
					deltas = append(deltas, canonicalStreamDelta{Kind: "tool_args", ToolIndex: idx, ToolArgs: p.Delta.PartialJSON})
				}
			}
		case "message_delta":
			if p.Usage != nil {
				u := p.Usage.toUsage()
				deltas = append(deltas, canonicalStreamDelta{Kind: "usage", Usage: &u})
			}
			if p.Delta != nil && p.Delta.StopReason != "" {
				deltas = append(deltas, canonicalStreamDelta{
					Kind:         "finish",
					FinishReason: MapFinishReason(FormatAnthropicMessages, FormatOpenAIChat, p.Delta.StopReason),
				})
			}
		}

	case FormatGemini:
		var p struct {
			Candidates []struct {
				FinishReason string `json:"finishReason"`
				Content      *struct {
					Parts []struct {
						Text         string `json:"text"`
						Thought      bool   `json:"thought"`
						FunctionCall *struct {
							Name string          `json:"name"`
							Args json.RawMessage `json:"args"`
						} `json:"functionCall"`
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
			return nil
		}
		for _, c := range p.Candidates {
			if c.Content != nil {
				for _, part := range c.Content.Parts {
					switch {
					case part.FunctionCall != nil:
						idx := sc.toolCount
						sc.toolCount++
						id := fmt.Sprintf("call_%s_%d", part.FunctionCall.Name, idx)
						deltas = append(deltas, canonicalStreamDelta{
							Kind:      "tool_start",
							ToolIndex: idx,
							ToolID:    id,
							ToolName:  part.FunctionCall.Name,
						})
						if len(part.FunctionCall.Args) > 0 {
							deltas = append(deltas, canonicalStreamDelta{
								Kind:      "tool_args",
								ToolIndex: idx,
								ToolArgs:  string(part.FunctionCall.Args),
							})
						}
					case part.Thought && part.Text != "":
						deltas = append(deltas, canonicalStreamDelta{Kind: "thinking", Text: part.Text})
					case part.Text != "":
						deltas = append(deltas, canonicalStreamDelta{Kind: "text", Text: part.Text})
					}
				}
			}
			if c.FinishReason != "" {
				deltas = append(deltas, canonicalStreamDelta{
					Kind:         "finish",
					FinishReason: MapFinishReason(FormatGemini, FormatOpenAIChat, c.FinishReason),
				})
			}
		}
		if p.UsageMetadata != nil {
			deltas = append(deltas, canonicalStreamDelta{
				Kind: "usage",
				Usage: &Usage{
					InputTokens:     p.UsageMetadata.PromptTokenCount,
					OutputTokens:    p.UsageMetadata.CandidatesTokenCount + p.UsageMetadata.ThoughtsTokenCount,
					ReasoningTokens: p.UsageMetadata.ThoughtsTokenCount,
					CacheReadTokens: p.UsageMetadata.CachedContentTokenCount,
					TotalTokens:     p.UsageMetadata.TotalTokenCount,
				},
			})
		}
	}
	return deltas
}

func (sc *StreamConverter) encodeDelta(d canonicalStreamDelta) [][]byte {
	var frames [][]byte
	if d.Kind == "text" {
		sc.accumText.WriteString(d.Text)
	}

	switch sc.to {
	case FormatOpenAIChat:
		switch d.Kind {
		case "text":
			delta := map[string]any{"content": d.Text}
			if !sc.started {
				sc.started = true
				delta["role"] = "assistant"
			}
			frames = append(frames, sseFrame("", map[string]any{
				"id": sc.responseID, "object": "chat.completion.chunk", "model": sc.model,
				"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": nil}},
			}))
		case "thinking":
			delta := map[string]any{"reasoning_content": d.Text}
			if !sc.started {
				sc.started = true
				delta["role"] = "assistant"
			}
			frames = append(frames, sseFrame("", map[string]any{
				"id": sc.responseID, "object": "chat.completion.chunk", "model": sc.model,
				"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": nil}},
			}))
		case "tool_start":
			delta := map[string]any{
				"tool_calls": []map[string]any{{
					"index": d.ToolIndex,
					"id":    d.ToolID,
					"type":  "function",
					"function": map[string]any{
						"name":      d.ToolName,
						"arguments": "",
					},
				}},
			}
			if !sc.started {
				sc.started = true
				delta["role"] = "assistant"
			}
			frames = append(frames, sseFrame("", map[string]any{
				"id": sc.responseID, "object": "chat.completion.chunk", "model": sc.model,
				"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": nil}},
			}))
		case "tool_args":
			frames = append(frames, sseFrame("", map[string]any{
				"id": sc.responseID, "object": "chat.completion.chunk", "model": sc.model,
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{
						"tool_calls": []map[string]any{{
							"index":    d.ToolIndex,
							"function": map[string]any{"arguments": d.ToolArgs},
						}},
					},
					"finish_reason": nil,
				}},
			}))
		}

	case FormatOpenAIResponses:
		if !sc.started {
			sc.started = true
			frames = append(frames, sc.responsesEvent("response.created", map[string]any{
				"response": map[string]any{
					"id": sc.responseID, "object": "response", "model": sc.model, "status": "in_progress",
				},
			}))
		}
		switch d.Kind {
		case "text":
			frames = append(frames, sc.responsesEvent("response.output_text.delta", map[string]any{
				"delta": d.Text,
			}))
		case "thinking":
			frames = append(frames, sc.responsesEvent("response.reasoning_text.delta", map[string]any{
				"delta": d.Text,
			}))
		case "tool_start":
			frames = append(frames, sc.responsesEvent("response.output_item.added", map[string]any{
				"item": map[string]any{
					"type": "function_call", "call_id": d.ToolID, "name": d.ToolName, "arguments": "",
				},
			}))
		case "tool_args":
			frames = append(frames, sc.responsesEvent("response.function_call_arguments.delta", map[string]any{
				"delta": d.ToolArgs,
			}))
		}

	case FormatAnthropicMessages:
		if !sc.started {
			sc.started = true
			frames = append(frames, sseFrame("message_start", map[string]any{
				"type": "message_start",
				"message": map[string]any{
					"id": sc.responseID, "type": "message", "role": "assistant", "model": sc.model,
					"content": []any{}, "stop_reason": nil,
					"usage": map[string]any{"input_tokens": sc.usage.InputTokens, "output_tokens": 0},
				},
			}))
		}
		switch d.Kind {
		case "text":
			frames = append(frames, sc.ensureAnthropicBlock("text", "", "")...)
			frames = append(frames, sseFrame("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": sc.activeBlockIdx,
				"delta": map[string]any{"type": "text_delta", "text": d.Text},
			}))
		case "thinking":
			frames = append(frames, sc.ensureAnthropicBlock("thinking", "", "")...)
			frames = append(frames, sseFrame("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": sc.activeBlockIdx,
				"delta": map[string]any{"type": "thinking_delta", "thinking": d.Text},
			}))
		case "tool_start":
			frames = append(frames, sc.closeAnthropicBlock()...)
			idx := sc.nextBlockIdx
			sc.nextBlockIdx++
			sc.activeBlockIdx = idx
			sc.activeBlockTyp = "tool_use"
			frames = append(frames, sseFrame("content_block_start", map[string]any{
				"type":  "content_block_start",
				"index": idx,
				"content_block": map[string]any{
					"type": "tool_use", "id": d.ToolID, "name": d.ToolName, "input": map[string]any{},
				},
			}))
		case "tool_args":
			if sc.activeBlockTyp != "tool_use" {
				frames = append(frames, sc.ensureAnthropicBlock("tool_use", "", "")...)
			}
			frames = append(frames, sseFrame("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": sc.activeBlockIdx,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": d.ToolArgs},
			}))
		}

	case FormatGemini:
		switch d.Kind {
		case "text":
			frames = append(frames, sseFrame("", map[string]any{
				"modelVersion": sc.model,
				"candidates": []map[string]any{{
					"index": 0,
					"content": map[string]any{
						"role":  "model",
						"parts": []map[string]any{{"text": d.Text}},
					},
				}},
			}))
		case "thinking":
			frames = append(frames, sseFrame("", map[string]any{
				"modelVersion": sc.model,
				"candidates": []map[string]any{{
					"index": 0,
					"content": map[string]any{
						"role":  "model",
						"parts": []map[string]any{{"text": d.Text, "thought": true}},
					},
				}},
			}))
		case "tool_start":
			frames = append(frames, sseFrame("", map[string]any{
				"modelVersion": sc.model,
				"candidates": []map[string]any{{
					"index": 0,
					"content": map[string]any{
						"role":  "model",
						"parts": []map[string]any{{"functionCall": map[string]any{"name": d.ToolName, "args": map[string]any{}}}},
					},
				}},
			}))
		}
	}
	return frames
}

func (sc *StreamConverter) emitTerminal() [][]byte {
	var frames [][]byte
	total := sc.usage.TotalTokens
	if total == 0 {
		total = sc.usage.InputTokens + sc.usage.OutputTokens
	}
	switch sc.to {
	case FormatOpenAIChat:
		frames = append(frames, sseFrame("", map[string]any{
			"id": sc.responseID, "object": "chat.completion.chunk", "model": sc.model,
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": sc.finishReason}},
			"usage": map[string]any{
				"prompt_tokens":     sc.usage.InputTokens,
				"completion_tokens": sc.usage.OutputTokens,
				"total_tokens":      total,
			},
		}))
		frames = append(frames, []byte("data: [DONE]\n\n"))

	case FormatOpenAIResponses:
		if !sc.started {
			sc.started = true
			frames = append(frames, sc.responsesEvent("response.created", map[string]any{
				"response": map[string]any{"id": sc.responseID, "object": "response", "model": sc.model, "status": "in_progress"},
			}))
		}
		frames = append(frames, sc.responsesEvent("response.completed", map[string]any{
			"response": map[string]any{
				"id": sc.responseID, "object": "response", "model": sc.model,
				"status": MapFinishReason(FormatOpenAIChat, FormatOpenAIResponses, sc.finishReason),
				"output": []map[string]any{{
					"type": "message", "role": "assistant", "status": "completed",
					"content": []map[string]any{{"type": "output_text", "text": sc.accumText.String()}},
				}},
				"usage": map[string]any{
					"input_tokens":  sc.usage.InputTokens,
					"output_tokens": sc.usage.OutputTokens,
					"total_tokens":  total,
				},
			},
		}))

	case FormatAnthropicMessages:
		if !sc.started {
			sc.started = true
			frames = append(frames, sseFrame("message_start", map[string]any{
				"type": "message_start",
				"message": map[string]any{
					"id": sc.responseID, "type": "message", "role": "assistant", "model": sc.model,
					"content": []any{}, "stop_reason": nil,
					"usage": map[string]any{"input_tokens": sc.usage.InputTokens, "output_tokens": 0},
				},
			}))
		}
		frames = append(frames, sc.closeAnthropicBlock()...)
		frames = append(frames, sseFrame("message_delta", map[string]any{
			"type": "message_delta",
			"delta": map[string]any{
				"stop_reason": MapFinishReason(FormatOpenAIChat, FormatAnthropicMessages, sc.finishReason),
			},
			"usage": map[string]any{
				"input_tokens":  sc.usage.InputTokens,
				"output_tokens": sc.usage.OutputTokens,
			},
		}))
		frames = append(frames, sseFrame("message_stop", map[string]any{"type": "message_stop"}))

	case FormatGemini:
		frames = append(frames, sseFrame("", map[string]any{
			"modelVersion": sc.model,
			"candidates": []map[string]any{{
				"index":        0,
				"finishReason": MapFinishReason(FormatOpenAIChat, FormatGemini, sc.finishReason),
				"content":      map[string]any{"role": "model", "parts": []any{}},
			}},
			"usageMetadata": map[string]any{
				"promptTokenCount":     sc.usage.InputTokens,
				"candidatesTokenCount": sc.usage.OutputTokens,
				"totalTokenCount":      total,
			},
		}))
	}
	return frames
}

func (sc *StreamConverter) ensureAnthropicBlock(kind, id, name string) [][]byte {
	if sc.activeBlockTyp == kind {
		return nil
	}
	var frames [][]byte
	frames = append(frames, sc.closeAnthropicBlock()...)
	idx := sc.nextBlockIdx
	sc.nextBlockIdx++
	sc.activeBlockIdx = idx
	sc.activeBlockTyp = kind
	block := map[string]any{"type": kind}
	switch kind {
	case "text":
		block["text"] = ""
	case "thinking":
		block["thinking"] = ""
	case "tool_use":
		block["id"] = id
		block["name"] = name
		block["input"] = map[string]any{}
	}
	frames = append(frames, sseFrame("content_block_start", map[string]any{
		"type":          "content_block_start",
		"index":         idx,
		"content_block": block,
	}))
	return frames
}

func (sc *StreamConverter) closeAnthropicBlock() [][]byte {
	if sc.activeBlockIdx < 0 {
		return nil
	}
	idx := sc.activeBlockIdx
	sc.activeBlockIdx = -1
	sc.activeBlockTyp = ""
	return [][]byte{sseFrame("content_block_stop", map[string]any{
		"type":  "content_block_stop",
		"index": idx,
	})}
}

func (sc *StreamConverter) responsesEvent(eventType string, fields map[string]any) []byte {
	fields["type"] = eventType
	fields["sequence_number"] = sc.seq
	sc.seq++
	return sseFrame(eventType, fields)
}

func sseFrame(event string, payload any) []byte {
	data, _ := json.Marshal(payload)
	var buf bytes.Buffer
	if event != "" {
		buf.WriteString("event: ")
		buf.WriteString(event)
		buf.WriteByte('\n')
	}
	buf.WriteString("data: ")
	buf.Write(data)
	buf.WriteString("\n\n")
	return buf.Bytes()
}

func extractOpenAIContentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(p.Text)
		}
		return b.String()
	}
	return ""
}

func parseStopSequences(v any) []string {
	switch s := v.(type) {
	case string:
		if s != "" {
			return []string{s}
		}
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok && str != "" {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}


