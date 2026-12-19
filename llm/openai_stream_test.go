package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	openaioption "github.com/openai/openai-go/v3/option"
)

// Regression (#381): an OpenAI stream that ends without a finish_reason (e.g.
// dropped connection before [DONE] or empty stream) must return an error rather
// than succeeding with partial text and an empty StopReason.
func TestOpenAITruncatedStreamIsAnError(t *testing.T) {
	t.Run("truncated after text delta", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"id":"1","object":"chat.completion.chunk","model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant","content":"Your refund of 1"}}]}`+"\n\n")
			w.(http.Flusher).Flush()
		}))
		defer srv.Close()

		chat := OpenAI("k", openaioption.WithBaseURL(srv.URL), openaioption.WithMaxRetries(0))
		res, err := chat.Stream(context.Background(), Request{
			Model:    "gpt-test",
			Messages: []Message{User("hi")},
		}, func(Delta) error { return nil })
		if err == nil {
			t.Fatalf("truncated stream returned err == nil, text %q, stop reason %q", res.Text, res.StopReason)
		}
	})

	t.Run("empty stream", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
		}))
		defer srv.Close()

		chat := OpenAI("k", openaioption.WithBaseURL(srv.URL), openaioption.WithMaxRetries(0))
		if _, err := chat.Stream(context.Background(), Request{
			Model:    "gpt-test",
			Messages: []Message{User("hi")},
		}, func(Delta) error { return nil }); err == nil {
			t.Fatal("empty stream returned err == nil")
		}
	})

	t.Run("callback error is not masked", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"id":"1","object":"chat.completion.chunk","model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}]}`+"\n\n")
			w.(http.Flusher).Flush()
		}))
		defer srv.Close()

		stop := errors.New("client disconnected")
		chat := OpenAI("k", openaioption.WithBaseURL(srv.URL), openaioption.WithMaxRetries(0))
		_, err := chat.Stream(context.Background(), Request{
			Model:    "gpt-test",
			Messages: []Message{User("hi")},
		}, func(Delta) error { return stop })
		if !errors.Is(err, stop) {
			t.Fatalf("err = %v, want %v", err, stop)
		}
	})
}

// Regression (#381): OpenAI streams token usage only when the request sets
// stream_options.include_usage = true, and rejects stream_options on
// non-streaming Complete calls.
func TestOpenAIStreamRequestsAndReportsUsage(t *testing.T) {
	var streamReq struct {
		StreamOptions *struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	var completeBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var peek struct {
			Stream bool `json:"stream"`
		}
		_ = json.Unmarshal(raw, &peek)

		if !peek.Stream {
			_ = json.Unmarshal(raw, &completeBody)
			writeJSON(w, map[string]any{
				"id": "1", "object": "chat.completion", "model": "gpt-test",
				"choices": []any{map[string]any{
					"index": 0, "finish_reason": "stop",
					"message": map[string]any{"role": "assistant", "content": "ok"},
				}},
				"usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 1, "total_tokens": 4},
			})
			return
		}

		_ = json.Unmarshal(raw, &streamReq)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		fmt.Fprint(w, `data: {"id":"1","object":"chat.completion.chunk","model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant","content":"Hi"},"finish_reason":"stop"}]}`+"\n\n")
		flusher.Flush()
		if streamReq.StreamOptions != nil && streamReq.StreamOptions.IncludeUsage {
			fmt.Fprint(w, `data: {"id":"1","object":"chat.completion.chunk","model":"gpt-test","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9,"prompt_tokens_details":{"cached_tokens":3}}}`+"\n\n")
			flusher.Flush()
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer srv.Close()

	chat := OpenAI("k", openaioption.WithBaseURL(srv.URL), openaioption.WithMaxRetries(0))
	res, err := chat.Stream(context.Background(), Request{
		Model:    "gpt-test",
		Messages: []Message{User("hi")},
	}, func(Delta) error { return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if res.StopReason != "stop" {
		t.Errorf("StopReason = %q, want stop", res.StopReason)
	}
	if res.Usage.InputTokens != 7 || res.Usage.OutputTokens != 2 || res.Usage.CachedInputTokens != 3 {
		t.Fatalf("Usage = %+v, want input=7 output=2 cached=3 (stream_options.include_usage was not requested)", res.Usage)
	}

	if _, err := chat.Complete(context.Background(), Request{
		Model:    "gpt-test",
		Messages: []Message{User("hi")},
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if _, has := completeBody["stream_options"]; has {
		t.Errorf("Complete unexpectedly sent stream_options: %v", completeBody["stream_options"])
	}
}

// Regression (#381): OpenAI requires a non-empty response_format.json_schema.name.
// Blank Schema.Name defaults to "respond", matching the Anthropic adapter.
func TestOpenAISchemaWithoutNameDefaultsToRespond(t *testing.T) {
	for _, tc := range []struct {
		label string
		in    string
		want  string
	}{
		{"empty", "", "respond"},
		{"whitespace", "   ", "respond"},
		{"explicit", "order_summary", "order_summary"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			var gotName string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					ResponseFormat struct {
						JSONSchema struct {
							Name string `json:"name"`
						} `json:"json_schema"`
					} `json:"response_format"`
				}
				decode(t, r, &req)
				gotName = req.ResponseFormat.JSONSchema.Name
				writeJSON(w, map[string]any{
					"id": "1", "object": "chat.completion", "model": "gpt-test",
					"choices": []any{map[string]any{
						"index": 0, "finish_reason": "stop",
						"message": map[string]any{"role": "assistant", "content": "{}"},
					}},
					"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
				})
			}))
			defer srv.Close()

			chat := OpenAI("k", openaioption.WithBaseURL(srv.URL), openaioption.WithMaxRetries(0))
			if _, err := chat.Complete(context.Background(), Request{
				Model:    "gpt-test",
				Messages: []Message{User("hi")},
				Schema: &Schema{
					Name:       tc.in,
					Definition: json.RawMessage(`{"type":"object","properties":{}}`),
				},
			}); err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if gotName != tc.want {
				t.Errorf("json_schema.name = %q, want %q", gotName, tc.want)
			}
		})
	}
}
