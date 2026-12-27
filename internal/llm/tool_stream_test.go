package llm

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestToolObserverBeforeStreamEnd(t *testing.T) {
	for _, tc := range []struct {
		wire   string
		blocks []string
		end    string
	}{
		{"responses", []string{
			`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs"}}`,
			`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","call_id":"c","name":"LS"}}`,
			`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{"}`,
			`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","call_id":"c","name":"LS","arguments":"{}"}}`,
		}, `{"type":"response.completed","response":{"status":"completed"}}`},
		{"anthropic", []string{
			`{"type":"content_block_start","index":0,"content_block":{"type":"text"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"c","name":"LS","input":{}}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{"}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"}"}}`,
			`{"type":"content_block_stop","index":1}`,
		}, `{"type":"message_stop"}`},
	} {
		t.Run(tc.wire, func(t *testing.T) {
			ready := make(chan struct{}, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, block := range tc.blocks {
					fmt.Fprintf(w, "data: %s\n\n", block)
				}
				w.(http.Flusher).Flush()
				select {
				case <-ready:
				case <-time.After(3 * time.Second):
					t.Error("observer waited for stream end")
				}
				fmt.Fprintf(w, "data: %s\n\n", tc.end)
			}))
			defer srv.Close()
			c, err := NewClient(Config{BaseURL: srv.URL, APIKey: "k", Model: "m", Wire: tc.wire, Timeout: 5 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			var got []ToolCall
			ctx := WithToolObserver(t.Context(), func() func(ToolCall) {
				return func(call ToolCall) {
					got = append(got, call)
					if len(got) == 1 {
						ready <- struct{}{}
					}
				}
			})
			res, err := c.Stream(ctx, CompletionRequest{Model: "m"}, nil)
			if err != nil || len(got) != 1 || len(res.ToolCalls) != 1 || got[0] != res.ToolCalls[0] || got[0].Function.Arguments != "{}" {
				t.Fatalf("observed=%+v final=%+v err=%v", got, res.ToolCalls, err)
			}
		})
	}
}
