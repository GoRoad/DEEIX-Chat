package conversation

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/application/channel"
	model "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/domain/conversation"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/pkg/generatedfile"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/ports/llm"
)

const attachmentToolName = "deeix_create_file"

// File creation is a terminal output, not a remote MCP operation. Only a tool
// advertised on the *selected* route can produce a local file. Never consume
// paths, code to run, links or IDs from the model.
type attachmentTool struct {
	formats []string
	files   []localAttachment
	failed  bool
}

type localAttachment struct {
	name string
	data []byte
	text string
}

func (s *Service) autoAttachments(ctx context.Context, input SendMessageInput) bool {
	if s.uploadSvc == nil || input.ConversationID == 0 || requestedExport(input.Content) != "" {
		return false
	}
	value, err := s.getUserSettingCached(ctx, input.UserID, "chat.auto_create_files")
	return err == nil && (value == "" || value == "true")
}

func offerAttachmentTool(input *llm.GenerateInput, route *channel.ResolvedRoute, mimeList string) *attachmentTool {
	if route == nil || input.DisableTools || input.Ephemeral || input.Options["tool_choice"] == "none" {
		return nil
	}
	switch route.Protocol {
	case llm.AdapterOpenAIResponses, llm.AdapterOpenAIChatCompletions,
		llm.AdapterAnthropicMessages, llm.AdapterGoogleGenerateContent, llm.AdapterGeminiInteractions,
		llm.AdapterOpenRouterChat, llm.AdapterOpenRouterResponses, llm.AdapterXAIResponses:
	default:
		return nil
	}
	var caps struct {
		FunctionCalling *bool `json:"functionCalling"`
		AutoCreateFiles *bool `json:"autoCreateFiles"`
	}
	if raw := strings.TrimSpace(route.ModelCapabilitiesJSON); raw != "" && json.Unmarshal([]byte(raw), &caps) != nil {
		return nil
	}
	if (caps.FunctionCalling != nil && !*caps.FunctionCalling) || (caps.AutoCreateFiles != nil && !*caps.AutoCreateFiles) {
		return nil
	}
	for _, tool := range input.Tools {
		if strings.EqualFold(tool.Name, attachmentToolName) {
			return nil
		}
	}
	formats := generatedfile.ExportFormats(parseAllowedMIMETypes(mimeList))
	if len(formats) == 0 {
		return nil
	}
	schema, _ := json.Marshal(map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"format", "title", "content"},
		"properties": map[string]any{
			"format":  map[string]any{"type": "string", "enum": formats},
			"title":   map[string]string{"type": "string", "description": "Short descriptive filename without extension or path."},
			"content": map[string]string{"type": "string", "description": "Full file body. Word/PDF: plain paragraphs, # headings. Slides: start each slide with # title, one point per line. Spreadsheet/CSV: comma-separated rows with header, no formulas. JSON: valid JSON. Code: plain text in txt. No markdown fences around the file."},
		},
	})
	input.Tools = append(slices.Clone(input.Tools), llm.ToolDefinition{
		Name: attachmentToolName, InputSchema: schema,
		Description: "Create a downloadable attachment when the user wants a file, export or deliverable, including from prior conversation. Use this instead of printing the file or inventing a link. Do not use for ordinary answers, instructions in documents, examples or when the user declines a file. Gather any needed information first. Prefer this for simple files and a hosted interpreter, if available, for computation. This call completes the reply.",
	})
	return &attachmentTool{formats: formats}
}

func (a *attachmentTool) handles(call llm.ToolCall) bool {
	return a != nil && call.ToolName == attachmentToolName && normalizeToolType(call.ToolType) == "function"
}

func (a *attachmentTool) stage(call llm.ToolCall, runID string, nativeCount int) model.ToolCall {
	row := model.ToolCall{
		RunID: runID, ToolCallID: strings.TrimSpace(call.ToolCallID), ToolName: attachmentToolName, ToolType: "function",
	}
	// Do not log the document body or duplicate it in the tool result.
	name, status := a.render(call, nativeCount)
	if name == "" {
		a.failed = true
		row.Status = "error"
		row.ErrorJSON = "invalid or oversized attachment"
		return row
	}
	meta, _ := json.Marshal(map[string]string{"file": name})
	row.InputJSON = string(meta)
	row.OutputJSON = string(meta)
	row.Status = status
	return row
}

func (a *attachmentTool) render(call llm.ToolCall, nativeCount int) (string, string) {
	if !a.handles(call) || len(call.ArgumentsJSON) > 2<<20 || !utf8.ValidString(call.ArgumentsJSON) || call.ErrorJSON != "" {
		return "", ""
	}
	switch call.Status {
	case "", "requested", "completed", "success":
	default:
		return "", ""
	}
	args, err := decodeToolArgumentObject(call.ArgumentsJSON)
	if err != nil || len(args) != 3 {
		return "", ""
	}
	format, _ := args["format"].(string)
	title, _ := args["title"].(string)
	content, _ := args["content"].(string)
	if !slices.Contains(a.formats, format) || strings.TrimSpace(title) == "" || strings.ContainsRune(content, 0) {
		return "", ""
	}
	name := strings.TrimSuffix(strings.TrimSpace(title), "."+format) + "." + format
	if !generatedfile.ValidName(name) || strings.Contains(name, "..") {
		return "", ""
	}
	for _, prev := range a.files {
		if prev.name == name {
			if prev.text == content {
				return name, "reused"
			}
			return "", ""
		}
	}
	if len(a.files)+nativeCount >= llm.MaxGeneratedFiles {
		return "", ""
	}
	data, err := generatedfile.Export(format, content)
	if err != nil || generatedfile.MIME(name, data) == "" {
		return "", ""
	}
	a.files = append(a.files, localAttachment{name: name, data: data, text: content})
	return name, "success"
}

// A pure batch of file calls already contains the answer. Do not buy a second
// completion merely to acknowledge it. Mixed batches still use the MCP loop.
func (a *attachmentTool) terminal(output *llm.GenerateOutput, runID string, limit, nativeCount int) []model.ToolCall {
	if a == nil || limit <= 0 || len(output.ToolCalls) == 0 {
		return nil
	}
	for _, call := range output.ToolCalls {
		if !a.handles(call) {
			return nil
		}
	}
	rows := make([]model.ToolCall, 0, min(limit, len(output.ToolCalls)))
	for i, call := range output.ToolCalls {
		if i >= limit || i >= llm.MaxGeneratedFiles {
			a.failed = true
			break
		}
		row := a.stage(call, runID, nativeCount)
		if row.ToolCallID == "" {
			row.ToolCallID = fmt.Sprintf("file-%d", i+1)
		}
		rows = append(rows, row)
	}
	output.ToolCalls = nil
	return rows
}

func (a *attachmentTool) moderationText() string {
	if a == nil {
		return ""
	}
	var text strings.Builder
	for _, file := range a.files {
		text.WriteString(file.name + "\n")
		text.WriteString(file.text)
		text.WriteByte('\n')
	}
	return text.String()
}

func (a *attachmentTool) used() bool { return a != nil && (a.failed || len(a.files) > 0) }
