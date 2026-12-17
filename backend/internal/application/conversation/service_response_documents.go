package conversation

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/application/channel"
	appupload "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/application/upload"
	model "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/domain/conversation"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/pkg/generatedfile"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/ports/llm"
)

type containerFileDownloader interface {
	DownloadContainerFile(ctx context.Context, endpoint, key, containerID, fileID string, limit int64) ([]byte, error)
}
type anthropicFileDownloader interface {
	DownloadAnthropicFile(ctx context.Context, endpoint, key, fileID string, limit int64) (string, []byte, error)
}

// Check the actual, policy-filtered tools, not just the model name or provider.
func selectedGeneratedFiles(route *channel.ResolvedRoute, input llm.GenerateInput, output *llm.GenerateOutput) []llm.GeneratedFile {
	if route == nil || input.DisableTools || input.Ephemeral || output == nil || len(output.GeneratedFiles) == 0 {
		return nil
	}
	for _, tool := range providerToolOptionPayloads(input.Options["tools"]) {
		switch route.Protocol {
		case llm.AdapterOpenAIResponses:
			container, _ := tool["container"].(map[string]any)
			if tool["type"] == "code_interpreter" && container["type"] == "auto" {
				return output.GeneratedFiles
			}
		case llm.AdapterAnthropicMessages:
			switch tool["type"] {
			case "code_execution_20250825", "code_execution_20260120", "code_execution_20260521":
				return output.GeneratedFiles
			}
		case llm.AdapterGoogleGenerateContent, llm.AdapterGeminiInteractions:
			_, snake := tool["code_execution"].(map[string]any)
			_, camel := tool["codeExecution"].(map[string]any)
			if snake || camel || tool["type"] == "code_execution" {
				for _, call := range output.ServerToolCalls {
					if call.ToolName == "code_execution" && call.Status == "completed" && call.OutputJSON != "" {
						return output.GeneratedFiles
					}
				}
			}
		}
	}
	return nil
}

func mergeGeneratedFiles(files, more []llm.GeneratedFile) []llm.GeneratedFile {
	for _, f := range more {
		if len(files) >= llm.MaxGeneratedFiles {
			break
		}
		duplicate := false
		for _, existing := range files {
			if f == existing || (f.FileID != "" && existing.FileID == f.FileID && existing.ContainerID == f.ContainerID) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			files = append(files, f)
		}
	}
	return files
}

// Sandbox links aren't usable by the browser. Don't interpret arbitrary URLs or paths as sources.
var sandboxFileLink = regexp.MustCompile(`(?i)!?\[[^\]\r\n]*\]\(sandbox:/mnt/(?:data|user-data/outputs)/[^)\r\n]+\)`)

func documentReplyText(text string) string {
	return strings.TrimSpace(sandboxFileLink.ReplaceAllString(text, ""))
}

func (s *Service) fetchGeneratedFile(ctx context.Context, route *channel.ResolvedRoute, f llm.GeneratedFile, index int, limit int64) (string, []byte, error) {
	if route != nil && limit > 0 {
		src := mediaArtifactSourceFor(route)
		switch route.Protocol {
		case llm.AdapterOpenAIResponses:
			if client, ok := s.mediaDownloaderFor(src).(containerFileDownloader); ok && generatedfile.ValidName(f.Filename) {
				data, err := client.DownloadContainerFile(ctx, src.endpoint, src.apiKey, f.ContainerID, f.FileID, limit)
				return f.Filename, data, err
			}
		case llm.AdapterAnthropicMessages:
			if client, ok := s.mediaDownloaderFor(src).(anthropicFileDownloader); ok {
				return client.DownloadAnthropicFile(ctx, src.endpoint, src.apiKey, f.FileID, limit)
			}
		case llm.AdapterGoogleGenerateContent, llm.AdapterGeminiInteractions:
			name := generatedfile.InlineName(f.Filename, f.MIMEType, index)
			if name != "" && len(f.InlineBase64) <= base64.StdEncoding.EncodedLen(int(limit)) {
				data, err := base64.StdEncoding.DecodeString(f.InlineBase64)
				return name, data, err
			}
		}
	}
	return "", nil, errors.New("invalid generated file reference")
}

func (s *Service) saveGeneratedFile(ctx context.Context, input persistMessageGenerationInput, out *assistantImageContentNormalization, name string, data []byte) bool {
	mimeType := generatedfile.MIME(name, data)
	if mimeType == "" || s.uploadSvc == nil {
		return false
	}
	upload, err := s.uploadSvc.UploadFile(ctx, appupload.UploadFileInput{
		UserID: input.SendInput.UserID, Purpose: "generated_document", FileName: name, MimeType: mimeType,
		DeclaredSize: int64(len(data)), Reader: bytes.NewReader(data),
	})
	if err != nil {
		return false
	}
	f := upload.File
	for _, row := range out.AttachmentRows {
		if row.FileID == f.FileID {
			return true
		}
	}
	a := attachmentsFromFiles([]model.FileObject{f})[0]
	// A user's blob can be reused across turns (e.g. identical Markdown and CSV).
	// Keep the original object intact, but label this attachment by the requested format.
	a.FileName = name
	a.MimeType = mimeType
	a.Kind = "file"
	if strings.HasPrefix(mimeType, "image/") {
		a.Kind = "image"
	}
	out.AttachmentSnapshots = append(out.AttachmentSnapshots, a)
	out.AttachmentRows = append(out.AttachmentRows, model.Attachment{
		ConversationID: input.SendInput.ConversationID, MessageID: input.AssistantMessage.ID, UserID: input.SendInput.UserID,
		FileID: f.FileID, Kind: a.Kind, FileName: a.FileName, MimeType: a.MimeType, FileSize: f.SizeBytes,
		SHA256: f.SHA256, StoragePath: f.StoragePath, Status: "active", UploadedAt: time.Now(),
	})
	return true
}

func (s *Service) appendGeneratedFiles(ctx context.Context, input persistMessageGenerationInput, out *assistantImageContentNormalization) error {
	remaining := int64(llm.MaxGeneratedFileBytes)
	downloadCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	failed := false
	if len(input.GeneratedFiles) == 0 && input.ExportFormat != "" {
		// A text-only provider can still export the visible answer in the same turn.
		data, err := generatedfile.Export(input.ExportFormat, input.AssistantText)
		failed = err != nil || int64(len(data)) > remaining || !s.saveGeneratedFile(ctx, input, out, "result."+input.ExportFormat, data)
	}
	for i, f := range input.GeneratedFiles {
		if i >= llm.MaxGeneratedFiles || remaining <= 0 || downloadCtx.Err() != nil {
			failed = true
			break
		}
		name, data, err := s.fetchGeneratedFile(downloadCtx, input.Route, f, i+1, remaining)
		remaining -= int64(len(data))
		if err != nil || remaining < 0 || !s.saveGeneratedFile(ctx, input, out, name, data) {
			failed = true
		}
	}
	if tool := input.AttachmentTool; tool.used() {
		failed = failed || tool.failed
		for i, f := range tool.files {
			if len(input.GeneratedFiles)+i >= llm.MaxGeneratedFiles || int64(len(f.data)) > remaining || ctx.Err() != nil {
				failed = true
				break
			}
			remaining -= int64(len(f.data))
			if !s.saveGeneratedFile(ctx, input, out, f.name, f.data) {
				failed = true
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(out.AttachmentRows) > 0 && documentReplyText(input.AssistantText) == "" {
		out.Content += "\n\n文件已生成，请从附件下载。"
	}
	if failed {
		out.Content += "\n\n部分或全部附件未能保存，请检查文件格式、大小、额度及上游下载支持。"
	}
	return nil
}
