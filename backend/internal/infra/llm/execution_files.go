package llm

import (
	"encoding/base64"
	"encoding/json"
	"strings"

	portllm "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/ports/llm"
)

// Both the final response and earlier SSE events may refer to the same file.
func appendGeneratedFile(out *portllm.GenerateOutput, file portllm.GeneratedFile) {
	if len(out.GeneratedFiles) >= portllm.MaxGeneratedFiles {
		return
	}
	size := len(file.InlineBase64)
	for _, old := range out.GeneratedFiles {
		if file == old {
			return
		}
		size += len(old.InlineBase64)
	}
	if size <= base64.StdEncoding.EncodedLen(portllm.MaxGeneratedFileBytes)+12 {
		out.GeneratedFiles = append(out.GeneratedFiles, file)
	}
}

// The existing Anthropic parser ties server results to server_tool_use by ID in
// both transports. Never walk tool inputs, stdout, citations or container_upload.
func collectAnthropicFiles(out *portllm.GenerateOutput) {
	for _, call := range out.ServerToolCalls {
		if call.ToolType != "server_tool_use" || call.Status != "completed" || call.ToolCallID == "" || call.OutputJSON == "" {
			continue
		}
		if call.ToolName != "bash_code_execution" && call.ToolName != "code_execution" {
			continue
		}
		var block struct {
			Type      string
			ToolUseID string `json:"tool_use_id"`
			Content   struct {
				Type       string
				ReturnCode int `json:"return_code"`
				Content    []struct {
					Type   string
					FileID string `json:"file_id"`
				}
			}
		}
		if json.Unmarshal([]byte(call.OutputJSON), &block) != nil || block.ToolUseID != call.ToolCallID || block.Content.ReturnCode != 0 {
			continue
		}
		prefix := strings.TrimSuffix(block.Type, "_tool_result")
		if (prefix != "bash_code_execution" && prefix != "code_execution") || block.Type != prefix+"_tool_result" || block.Content.Type != prefix+"_result" {
			continue
		}
		for _, f := range block.Content.Content {
			if f.Type == prefix+"_output" && f.FileID != "" {
				appendGeneratedFile(out, portllm.GeneratedFile{FileID: f.FileID})
			}
		}
	}
}

func collectGeminiFiles(out *portllm.GenerateOutput, response map[string]any) {
	// Only the selected candidate contributes assistant text and documents.
	content := asMap(firstMapItem(asSlice(response["candidates"]))["content"])
	if role := getString(content["role"]); role != "" && role != "model" {
		return
	}
	for _, raw := range asSlice(content["parts"]) {
		part := asMap(raw)
		if isGeminiThoughtPart(part) {
			continue
		}
		data := asMap(part["inlineData"])
		if len(data) == 0 {
			data = asMap(part["inline_data"])
		}
		collectGeminiBlob(out, data)
	}
}

func collectGeminiBlob(out *portllm.GenerateOutput, blob map[string]any) {
	encoded, ok := blob["data"].(string)
	if !ok || encoded == "" {
		return
	}
	mimeType := strings.ToLower(strings.TrimSpace(getString(blob["mimeType"])))
	if mimeType == "" {
		mimeType = strings.ToLower(strings.TrimSpace(getString(blob["mime_type"])))
	}
	if mimeType == "" || strings.HasPrefix(mimeType, "image/") {
		return
	} // use existing image path
	name := getString(blob["displayName"])
	if name == "" {
		name = getString(blob["display_name"])
	}
	if name == "" {
		name = getString(blob["filename"])
	}
	appendGeneratedFile(out, portllm.GeneratedFile{MIMEType: mimeType, Filename: name, InlineBase64: encoded})
}

func collectInteractionFiles(out *portllm.GenerateOutput, step map[string]any) {
	if step["type"] != "model_output" {
		return
	}
	for _, raw := range asSlice(step["content"]) {
		collectInteractionFile(out, asMap(raw))
	}
}
func collectInteractionFile(out *portllm.GenerateOutput, item map[string]any) {
	if item["type"] == "document" && !isGeminiThoughtPart(item) {
		collectGeminiBlob(out, item)
	}
}
