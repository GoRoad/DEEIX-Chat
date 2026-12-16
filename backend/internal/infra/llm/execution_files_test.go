package llm

import (
	"strings"
	"testing"

	portllm "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/ports/llm"
)

func TestClaudeExecutionFiles(t *testing.T) {
	const call = `{"type":"server_tool_use","name":"bash_code_execution","id":"srv_1","input":{}}`
	const result = `{"type":"bash_code_execution_tool_result","tool_use_id":"srv_1","content":{"type":"bash_code_execution_result","return_code":0,"content":[{"type":"bash_code_execution_output","file_id":"file_1"},{"type":"bash_code_execution_output","file_id":"file_1"},{"type":"bash_code_execution_output","file_id":"file_2"}]}}`
	payload := `{"content":[` + call + "," + result + `]}`
	classifier := anthropicToolClassifier{}
	out, err := parseAnthropicResponse([]byte(payload), classifier)
	if err != nil || len(out.GeneratedFiles) != 2 || out.GeneratedFiles[1].FileID != "file_2" {
		t.Fatalf("Claude JSON %v", err)
	}
	events := "data: " + `{"type":"content_block_start","index":0,"content_block":` + call + "}\n\n" +
		"data: " + `{"type":"content_block_start","index":1,"content_block":` + result + "}\n\n" +
		"data: " + `{"type":"message_stop"}` + "\n\n"
	stream := &portllm.GenerateOutput{}
	if err := consumeAnthropicStream(strings.NewReader(events), stream, nil, classifier); err != nil || len(stream.GeneratedFiles) != 2 {
		t.Fatalf("Claude stream: %v", err)
	}
	for _, bad := range []string{
		strings.Replace(payload, "srv_1", "other", 1),
		strings.Replace(payload, `"return_code":0`, `"return_code":1`, 1),
		strings.ReplaceAll(payload, "bash_code_execution_output", "container_upload"),
		strings.Replace(payload, "server_tool_use", "tool_use", 1),
		strings.Replace(payload, "bash_code_execution", "web_search", 1),
	} {
		o, e := parseAnthropicResponse([]byte(bad), classifier)
		if e == nil && len(o.GeneratedFiles) != 0 {
			t.Fatal("accepted unrelated file")
		}
	}
}

func TestGeminiExecutionFiles(t *testing.T) {
	const packet = `{"candidates":[{"content":{"role":"model","parts":[{"codeExecutionResult":{"outcome":"OUTCOME_OK","output":"OK"}},{"inlineData":{"displayName":"a.csv","mimeType":"text/csv","data":"YSxi"}},{"thought":true,"inlineData":{"mimeType":"text/plain","data":"dA=="}},{"inline_data":{"mime_type":"text/plain","data":"YQ=="}},{"inlineData":{"mimeType":"image/png","data":"cG5n"}},{"fileData":{"fileUri":"https://example.invalid/"}}]}}]}`
	out, err := parseGeminiResponse([]byte(packet))
	if err != nil || len(out.GeneratedFiles) != 2 || len(out.GeneratedImages) != 1 || out.GeneratedFiles[0].Filename != "a.csv" || len(out.ServerToolCalls) != 1 {
		t.Fatalf("Gemini JSON: %v", err)
	}
	stream := &portllm.GenerateOutput{}
	if e := consumeGeminiStream(strings.NewReader("data: "+packet+"\n\n"), stream, nil); e != nil || len(stream.GeneratedFiles) != 2 || len(stream.GeneratedImages) != 1 {
		t.Fatalf("Gemini stream: %v", e)
	}
}

func TestInteractionExecutionFiles(t *testing.T) {
	// A replayed input or thought must not become a new assistant attachment.
	for _, kind := range []string{"user_input", "thought", "model_output"} {
		state := newGeminiInteractionStreamState()
		out := &portllm.GenerateOutput{}
		start := map[string]any{"event_type": "step.start", "index": 0, "step": map[string]any{"type": kind}}
		delta := map[string]any{"event_type": "step.delta", "index": 0, "delta": map[string]any{"type": "document", "mime_type": "text/plain", "data": "YQ=="}}
		for _, event := range []map[string]any{start, delta} {
			if err := applyGeminiInteractionStreamEvent(event, out, state, nil); err != nil {
				t.Fatal(err)
			}
		}
		if (len(out.GeneratedFiles) == 1) != (kind == "model_output") {
			t.Fatal("unexpected streamed attachment", kind)
		}
	}
	const result = `{"type":"code_execution_result","call_id":"code_1","result":"OK"}`
	const output = `{"type":"model_output","content":[{"type":"document","mime_type":"application/pdf","data":"YWJj"}]}`
	payload := `{"status":"completed","steps":[{"type":"user_input","content":[{"type":"document","mime_type":"text/plain","data":"bm8="}]},` + result + "," + output + `]}`
	out, e := parseGeminiInteractionOutput([]byte(payload))
	if e != nil || len(out.GeneratedFiles) != 1 || out.GeneratedFiles[0].MIMEType != "application/pdf" {
		t.Fatalf("Interactions JSON: %v", e)
	}
	events := "data: " + `{"event_type":"step.start","index":1,"step":` + output + "}\n\n" +
		"data: " + `{"event_type":"interaction.completed","interaction":` + payload + "}\n\n"
	stream := &portllm.GenerateOutput{}
	if err := consumeGeminiInteractionStream(strings.NewReader(events), stream, nil); err != nil || len(stream.GeneratedFiles) != 1 || len(stream.ServerToolCalls) != 1 {
		t.Fatalf("Interactions: %v, %d calls", err, len(stream.ServerToolCalls))
	}
}
