package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testJSONSchemaFormat() *ResponseFormat {
	return &ResponseFormat{
		Name:   "test_result",
		Strict: true,
		Schema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"ok"},
			"properties": map[string]any{
				"ok": map[string]any{"type": "boolean"},
			},
		},
	}
}

func TestResponseFormatWireBodiesAndAnthropicBetaHeader(t *testing.T) {
	rf := testJSONSchemaFormat()

	t.Run("chat", func(t *testing.T) {
		c, err := NewClient(Config{BaseURL: "https://example.test/v1", Model: "gpt-4o", Wire: "chat"})
		if err != nil {
			t.Fatal(err)
		}
		body, err := c.marshalRequestBody(CompletionRequest{
			Model:          "gpt-4o",
			Stream:         true,
			ResponseFormat: rf,
			Messages:       []ChatMessage{{Role: "user", Content: "hi"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			ResponseFormat *chatResponseFormat `json:"response_format"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatal(err)
		}
		if doc.ResponseFormat == nil || doc.ResponseFormat.Type != "json_schema" || doc.ResponseFormat.JSONSchema == nil {
			t.Fatalf("unexpected chat response_format: %s", body)
		}
		if doc.ResponseFormat.JSONSchema.Name != "test_result" || !doc.ResponseFormat.JSONSchema.Strict {
			t.Fatalf("unexpected chat json_schema: %+v", doc.ResponseFormat.JSONSchema)
		}
	})

	t.Run("responses", func(t *testing.T) {
		c, err := NewClient(Config{BaseURL: "https://example.test/v1", Model: "gpt-5", Wire: "responses"})
		if err != nil {
			t.Fatal(err)
		}
		body, err := c.marshalRequestBody(CompletionRequest{
			Model:          "gpt-5",
			Stream:         true,
			Verbosity:      "low",
			ResponseFormat: rf,
			Messages:       []ChatMessage{{Role: "user", Content: "hi"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Text *responsesText `json:"text"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Text == nil || doc.Text.Verbosity != "low" || doc.Text.Format == nil {
			t.Fatalf("unexpected responses text: %s", body)
		}
		if doc.Text.Format.Type != "json_schema" || doc.Text.Format.Name != "test_result" || !doc.Text.Format.Strict {
			t.Fatalf("unexpected responses text.format: %+v", doc.Text.Format)
		}
	})

	t.Run("anthropic format only omits effort beta", func(t *testing.T) {
		c, err := NewClient(Config{BaseURL: "https://example.test/v1", Model: "claude-sonnet-4-5", Wire: "anthropic"})
		if err != nil {
			t.Fatal(err)
		}
		body, err := c.marshalRequestBody(CompletionRequest{
			Model:          "claude-sonnet-4-5",
			Stream:         true,
			ResponseFormat: rf,
			Messages:       []ChatMessage{{Role: "user", Content: "hi"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			OutputCfg *anthropicOutputConfig `json:"output_config"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatal(err)
		}
		if doc.OutputCfg == nil || doc.OutputCfg.Format == nil || doc.OutputCfg.Format.Type != "json_schema" || doc.OutputCfg.Effort != "" {
			t.Fatalf("unexpected anthropic output_config: %s", body)
		}
		if betas := anthropicBetaHeader(body); betas != "" {
			t.Fatalf("format-only anthropic request should not send effort beta, got %q", betas)
		}
	})

	t.Run("anthropic format with effort keeps both", func(t *testing.T) {
		c, err := NewClient(Config{BaseURL: "https://example.test/v1", Model: "claude-sonnet-4-5", Wire: "anthropic"})
		if err != nil {
			t.Fatal(err)
		}
		body, err := c.marshalRequestBody(CompletionRequest{
			Model:           "claude-sonnet-4-5",
			Stream:          true,
			ReasoningEffort: "medium",
			ResponseFormat:  rf,
			Messages:        []ChatMessage{{Role: "user", Content: "hi"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			OutputCfg *anthropicOutputConfig `json:"output_config"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatal(err)
		}
		if doc.OutputCfg == nil || doc.OutputCfg.Effort != "medium" || doc.OutputCfg.Format == nil || doc.OutputCfg.Format.Type != "json_schema" {
			t.Fatalf("unexpected anthropic output_config with effort: %s", body)
		}
		if betas := anthropicBetaHeader(body); !strings.Contains(betas, anthropicEffortBeta) {
			t.Fatalf("expected effort beta, got %q", betas)
		}
	})
}

func TestResponseFormatFallbackAcrossWires(t *testing.T) {
	cases := []struct {
		name       string
		wire       string
		rejectCode int
		rejectBody string
		wantField  string
		sseBody    string
	}{
		{
			name:       "chat",
			wire:       "chat",
			rejectCode: http.StatusBadRequest,
			rejectBody: `{"error":{"message":"Invalid parameter: response_format json_schema is not supported"}}`,
			wantField:  `"response_format"`,
			sseBody:    "data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"ok\\\":true}\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
		},
		{
			name:       "responses",
			wire:       "responses",
			rejectCode: http.StatusUnprocessableEntity,
			rejectBody: `{"error":{"message":"Unknown parameter: text.format"}}`,
			wantField:  `"format"`,
			sseBody: "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"{\\\"ok\\\":true}\"}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n",
		},
		{
			name:       "anthropic",
			wire:       "anthropic",
			rejectCode: http.StatusBadRequest,
			rejectBody: `{"type":"error","error":{"type":"invalid_request_error","message":"output_config.format: Extra inputs are not permitted"}}`,
			wantField:  `"format"`,
			sseBody: "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5}}}\n\n" +
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"{\\\"ok\\\":true}\"}}\n\n" +
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			bodies := make(chan string, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				bodies <- string(raw)
				if attempts.Add(1) == 1 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.rejectCode)
					_, _ = w.Write([]byte(tc.rejectBody))
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(tc.sseBody))
			}))
			defer server.Close()

			client, err := NewClient(Config{
				BaseURL:    server.URL + "/v1",
				APIKey:     "test-key",
				Model:      "test-model",
				Wire:       tc.wire,
				MaxRetries: 2,
				RetryDelay: time.Millisecond,
			})
			if err != nil {
				t.Fatal(err)
			}
			req := CompletionRequest{
				Model:          "test-model",
				ResponseFormat: testJSONSchemaFormat(),
				Messages:       []ChatMessage{{Role: "user", Content: "return json"}},
			}
			res, err := client.Stream(context.Background(), req, nil)
			if err != nil {
				t.Fatalf("fallback failed: %v", err)
			}
			if res.Text != `{"ok":true}` {
				t.Fatalf("unexpected text: %q", res.Text)
			}
			if attempts.Load() != 2 {
				t.Fatalf("attempts = %d, want 2", attempts.Load())
			}
			first, second := <-bodies, <-bodies
			if !strings.Contains(first, tc.wantField) {
				t.Fatalf("first attempt missing %s: %s", tc.wantField, first)
			}
			if strings.Contains(second, tc.wantField) {
				t.Fatalf("fallback attempt still sent %s: %s", tc.wantField, second)
			}

			// Subsequent call remembers the fallback and succeeds in 1 attempt.
			if _, err := client.Stream(context.Background(), req, nil); err != nil {
				t.Fatalf("cached fallback failed: %v", err)
			}
			if attempts.Load() != 3 {
				t.Fatalf("expected 1 attempt after caching fallback, total attempts = %d", attempts.Load())
			}
			third := <-bodies
			if strings.Contains(third, tc.wantField) {
				t.Fatalf("cached fallback still sent %s: %s", tc.wantField, third)
			}
		})
	}
}

func TestResponseFormatUnrelated400DoesNotFallback(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"model not found"}}`))
	}))
	defer server.Close()

	client, err := NewClient(Config{
		BaseURL:    server.URL + "/v1",
		APIKey:     "test-key",
		Model:      "missing-model",
		Wire:       "chat",
		MaxRetries: 2,
		RetryDelay: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Stream(context.Background(), CompletionRequest{
		Model:          "missing-model",
		ResponseFormat: testJSONSchemaFormat(),
		Messages:       []ChatMessage{{Role: "user", Content: "hi"}},
	}, nil)
	if err == nil {
		t.Fatal("expected error for missing model")
	}
	if attempts.Load() != 1 {
		t.Fatalf("unrelated 400 retried %d times", attempts.Load())
	}
}

func TestPreparedCallPreservesResponseFormatAndBudget(t *testing.T) {
	c, err := NewClient(Config{BaseURL: "https://example.test/v1", Model: "gpt-4o", Wire: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	plainReq := CompletionRequest{
		Model:    "gpt-4o",
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}
	schemaReq := plainReq
	schemaReq.ResponseFormat = testJSONSchemaFormat()

	call, err := NewPreparedCall(c, "gpt-4o", c.Endpoint(), schemaReq)
	if err != nil {
		t.Fatal(err)
	}
	defer call.Close()

	decoded, err := PreparedRequest(call)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.ResponseFormat == nil || decoded.ResponseFormat.Name != "test_result" || !decoded.ResponseFormat.Strict {
		t.Fatalf("prepared call lost ResponseFormat: %+v", decoded.ResponseFormat)
	}
	plainBudget := EstimateRequestBudget(plainReq, 128000)
	schemaBudget := EstimateRequestBudget(schemaReq, 128000)
	if schemaBudget.SchemaTokens <= plainBudget.SchemaTokens {
		t.Fatalf("expected ResponseFormat to add schema tokens: plain=%d schema=%d", plainBudget.SchemaTokens, schemaBudget.SchemaTokens)
	}
}
