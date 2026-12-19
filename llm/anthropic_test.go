package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	anthropicoption "github.com/anthropics/anthropic-sdk-go/option"
)

const anthropicSchemaWithDefs = `{
	"type": "object",
	"description": "Order payload",
	"properties": {
		"items": {"type": "array", "items": {"$ref": "#/$defs/item"}}
	},
	"required": ["items"],
	"additionalProperties": false,
	"$defs": {
		"item": {
			"type": "object",
			"properties": {"sku": {"type": "string"}},
			"required": ["sku"]
		}
	}
}`

// Regression (#380): the Anthropic adapter must forward the whole JSON Schema
// (including $defs, additionalProperties and other top-level keywords) for both
// tools and structured response schemas, and forward Schema.Strict to
// ToolParam.Strict.
func TestAnthropicPreservesFullToolAndResponseSchema(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		decode(t, r, &body)
		bodies = append(bodies, body)

		writeJSON(w, map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-test",
			"stop_reason": "tool_use",
			"content": []any{map[string]any{
				"type": "tool_use", "id": "tu_1", "name": "respond",
				"input": map[string]any{"items": []any{}},
			}},
			"usage": map[string]any{"input_tokens": 1, "output_tokens": 1},
		})
	}))
	defer srv.Close()

	chat := Anthropic("k", anthropicoption.WithBaseURL(srv.URL), anthropicoption.WithMaxRetries(0))

	// Request 1: both a regular tool and a Strict response schema.
	_, err := chat.Complete(context.Background(), Request{
		Model:    "claude-test",
		Messages: []Message{User("order")},
		Tools: []ToolDef{{
			Name:        "record_order",
			Description: "Record an order",
			Schema:      json.RawMessage(anthropicSchemaWithDefs),
		}},
		Schema: &Schema{
			Name:        "respond",
			Description: "Structured answer",
			Definition:  json.RawMessage(anthropicSchemaWithDefs),
			Strict:      true,
		},
	})
	if err != nil {
		t.Fatalf("strict request: %v", err)
	}

	// Request 2: non-strict response schema must omit strict.
	_, err = chat.Complete(context.Background(), Request{
		Model:    "claude-test",
		Messages: []Message{User("order")},
		Schema: &Schema{
			Name:       "respond",
			Definition: json.RawMessage(anthropicSchemaWithDefs),
			Strict:     false,
		},
	})
	if err != nil {
		t.Fatalf("non-strict request: %v", err)
	}

	if len(bodies) != 2 {
		t.Fatalf("captured %d requests, want 2", len(bodies))
	}

	assertFullSchema := func(label string, tool map[string]any) {
		t.Helper()
		schema, ok := tool["input_schema"].(map[string]any)
		if !ok {
			t.Fatalf("%s: missing input_schema: %v", label, tool)
		}
		if schema["type"] != "object" {
			t.Errorf("%s: input_schema.type = %v, want object", label, schema["type"])
		}
		if schema["description"] != "Order payload" {
			t.Errorf("%s: input_schema.description = %v, want Order payload", label, schema["description"])
		}
		ap, hasAP := schema["additionalProperties"]
		if !hasAP || ap != false {
			t.Errorf("%s: input_schema.additionalProperties = %v (present=%v), want false", label, ap, hasAP)
		}
		defs, ok := schema["$defs"].(map[string]any)
		if !ok || defs["item"] == nil {
			t.Errorf("%s: input_schema.$defs missing item: %v", label, schema)
		}
		if !reflect.DeepEqual(schema["required"], []any{"items"}) {
			t.Errorf("%s: input_schema.required = %v, want [items]", label, schema["required"])
		}
	}

	tools1, _ := bodies[0]["tools"].([]any)
	if len(tools1) != 2 {
		t.Fatalf("request 1 tools = %v, want 2", bodies[0]["tools"])
	}
	regTool := tools1[0].(map[string]any)
	assertFullSchema("regular tool", regTool)
	if _, hasStrict := regTool["strict"]; hasStrict {
		t.Errorf("regular tool unexpectedly set strict: %v", regTool["strict"])
	}

	strictSchemaTool := tools1[1].(map[string]any)
	assertFullSchema("strict response schema tool", strictSchemaTool)
	if strictSchemaTool["strict"] != true {
		t.Errorf("strict response schema tool strict = %v, want true", strictSchemaTool["strict"])
	}

	tools2, _ := bodies[1]["tools"].([]any)
	if len(tools2) != 1 {
		t.Fatalf("request 2 tools = %v, want 1", bodies[1]["tools"])
	}
	nonStrictTool := tools2[0].(map[string]any)
	assertFullSchema("non-strict response schema tool", nonStrictTool)
	if _, hasStrict := nonStrictTool["strict"]; hasStrict {
		t.Errorf("non-strict response schema tool unexpectedly set strict: %v", nonStrictTool["strict"])
	}
}

// Regression (#380): an Anthropic stream that ends without message_stop (e.g.
// dropped by a proxy, deploy, or idle timeout) must return an error rather than
// succeeding with truncated text.
func TestAnthropicStreamCompleteAndTruncated(t *testing.T) {
	type sseEvent struct {
		name string
		data string
	}

	serveEvents := func(t *testing.T, events []sseEvent) *httptest.Server {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			for _, ev := range events {
				fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.name, ev.data)
				flusher.Flush()
			}
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	baseEvents := []sseEvent{
		{"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"usage":{"input_tokens":5,"output_tokens":1}}}`},
		{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Your refund of 1"}}`},
	}

	t.Run("complete stream with message_stop succeeds", func(t *testing.T) {
		events := append(append([]sseEvent{}, baseEvents...),
			sseEvent{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"00 SEK is done."}}`},
			sseEvent{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			sseEvent{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":9}}`},
			sseEvent{"message_stop", `{"type":"message_stop"}`},
		)
		srv := serveEvents(t, events)
		chat := Anthropic("k", anthropicoption.WithBaseURL(srv.URL), anthropicoption.WithMaxRetries(0))

		var deltas []string
		res, err := chat.Stream(context.Background(), Request{
			Model:    "claude-test",
			Messages: []Message{User("hi")},
		}, func(d Delta) error {
			if d.Text != "" {
				deltas = append(deltas, d.Text)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("complete stream failed: %v", err)
		}
		if res.Text != "Your refund of 100 SEK is done." {
			t.Errorf("res.Text = %q", res.Text)
		}
		if strings.Join(deltas, "|") != "Your refund of 1|00 SEK is done." {
			t.Errorf("deltas = %v", deltas)
		}
		if res.StopReason != "end_turn" {
			t.Errorf("res.StopReason = %q, want end_turn", res.StopReason)
		}
		if res.Usage.InputTokens != 5 || res.Usage.OutputTokens != 9 {
			t.Errorf("res.Usage = %+v, want input=5 output=9", res.Usage)
		}
	})

	t.Run("truncated after text delta returns error", func(t *testing.T) {
		srv := serveEvents(t, baseEvents)
		chat := Anthropic("k", anthropicoption.WithBaseURL(srv.URL), anthropicoption.WithMaxRetries(0))

		res, err := chat.Stream(context.Background(), Request{
			Model:    "claude-test",
			Messages: []Message{User("hi")},
		}, func(Delta) error { return nil })
		if err == nil {
			t.Fatalf("truncated stream returned err == nil, text %q, stop reason %q", res.Text, res.StopReason)
		}
		if !strings.Contains(err.Error(), "message_stop") {
			t.Errorf("err = %q, want mention of message_stop", err)
		}
	})

	t.Run("truncated after message_delta before message_stop returns error", func(t *testing.T) {
		events := append(append([]sseEvent{}, baseEvents...),
			sseEvent{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			sseEvent{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":4}}`},
		)
		srv := serveEvents(t, events)
		chat := Anthropic("k", anthropicoption.WithBaseURL(srv.URL), anthropicoption.WithMaxRetries(0))

		res, err := chat.Stream(context.Background(), Request{
			Model:    "claude-test",
			Messages: []Message{User("hi")},
		}, func(Delta) error { return nil })
		if err == nil {
			t.Fatalf("stream missing message_stop returned err == nil, text %q, stop reason %q", res.Text, res.StopReason)
		}
		if !strings.Contains(err.Error(), "message_stop") {
			t.Errorf("err = %q, want mention of message_stop", err)
		}
	})

	t.Run("empty stream returns error", func(t *testing.T) {
		srv := serveEvents(t, nil)
		chat := Anthropic("k", anthropicoption.WithBaseURL(srv.URL), anthropicoption.WithMaxRetries(0))

		if _, err := chat.Stream(context.Background(), Request{
			Model:    "claude-test",
			Messages: []Message{User("hi")},
		}, func(Delta) error { return nil }); err == nil {
			t.Fatal("empty stream returned err == nil")
		}
	})

	t.Run("callback error is not masked by missing message_stop", func(t *testing.T) {
		srv := serveEvents(t, baseEvents)
		chat := Anthropic("k", anthropicoption.WithBaseURL(srv.URL), anthropicoption.WithMaxRetries(0))

		stop := errors.New("client disconnected")
		_, err := chat.Stream(context.Background(), Request{
			Model:    "claude-test",
			Messages: []Message{User("hi")},
		}, func(Delta) error { return stop })
		if !errors.Is(err, stop) {
			t.Fatalf("err = %v, want %v", err, stop)
		}
	})
}
