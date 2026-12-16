package conversation

import (
	"context"
	"encoding/base64"
	"io"
	"strings"
	"testing"

	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/application/channel"
	appupload "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/application/upload"
	model "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/domain/conversation"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/config"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/objectstorage"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/ports/llm"
)

func TestExplicitExportCommand(t *testing.T) {
	for input, want := range map[string]string{
		"导出为 Word：会议纪要": "docx", "导出为Excel: 统计": "xlsx", "/export csv data": "csv",
		"解释 /export txt example": "", "/export html example": "", "导出为文件": "", "导出为JSON：示例": "json",
	} {
		if got := requestedExport(input); got != want {
			t.Errorf("%q: %s", input, got)
		}
	}
	original := []llm.Message{{Role: "system", Content: "keep"}, {Role: "user", Parts: []llm.ContentPart{{Kind: "text", Text: "export"}}}}
	cp := cloneLLMMessages(original)
	prepareExportPrompt(cp, "xlsx")
	if cp[0].Content != "keep" || len(original[1].Parts) != 1 || len(cp[1].Parts) != 2 || !strings.Contains(cp[1].Parts[1].Text, "CSV") {
		t.Fatal("prompt insertion")
	}
}

type testClaudeFiles struct{ generatedMediaDownloaderStub }

func (testClaudeFiles) DownloadAnthropicFile(_ context.Context, _, _, _ string, _ int64) (string, []byte, error) {
	return "data.csv", []byte("a,b"), nil
}

func TestGeneratedFilePersistence(t *testing.T) {
	for _, tc := range []struct {
		protocol string
		tool     map[string]any
		file     llm.GeneratedFile
		export   string
	}{
		{llm.AdapterAnthropicMessages, map[string]any{"type": "code_execution_20250825", "name": "code_execution"}, llm.GeneratedFile{FileID: "file_test"}, ""},
		{llm.AdapterGoogleGenerateContent, map[string]any{"code_execution": map[string]any{}}, llm.GeneratedFile{MIMEType: "text/csv", InlineBase64: base64.StdEncoding.EncodeToString([]byte("a,b"))}, ""},
		{llm.AdapterGeminiInteractions, map[string]any{"type": "code_execution"}, llm.GeneratedFile{MIMEType: "text/csv", InlineBase64: "YSxi"}, ""},
		{llm.AdapterOpenAIResponses, nil, llm.GeneratedFile{}, "csv"},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			route := &channel.ResolvedRoute{Protocol: tc.protocol}
			in := llm.GenerateInput{Options: map[string]any{"tools": []any{tc.tool}}}
			out := &llm.GenerateOutput{GeneratedFiles: []llm.GeneratedFile{tc.file}, ServerToolCalls: []llm.ToolCall{{ToolName: "code_execution", Status: "completed", OutputJSON: "ok"}}}
			files := selectedGeneratedFiles(route, in, out)
			if tc.export == "" && len(files) != 1 {
				t.Fatal("missing tool output")
			}
			in.DisableTools = true
			if len(selectedGeneratedFiles(route, in, out)) != 0 {
				t.Fatal("accepted disabled tools")
			}
			cfg := config.NewRuntime(config.Config{})
			upload := appupload.NewServiceWithRuntime(cfg, &wordUploadRepo{}, nil, appupload.Hooks{}, appupload.ErrorSet{}, "test")
			upload.SetObjectStoreProvider(&conversationTestStoreProvider{store: objectstorage.NewLocal(t.TempDir())})
			repo := &mediaImageResultRepository{}
			svc := &Service{uploadSvc: upload, repo: repo, mediaDownloader: testClaudeFiles{}, cfg: cfg}
			msg := &model.Message{ID: 3}
			arg := persistMessageGenerationInput{SendInput: SendMessageInput{UserID: 1, ConversationID: 11}, AssistantMessage: msg, UserMessage: &model.Message{ID: 2}, AssistantText: "a,b", Route: route, GeneratedFiles: files, ExportFormat: tc.export}
			ok, err := svc.persistAssistantArtifactsIfPresent(t.Context(), arg)
			if !ok || err != nil || len(repo.attachments) != 1 || msg.Content != "a,b" {
				t.Fatalf("persistence: %v %s", err, msg.Content)
			}
			f, err := upload.OpenFileContent(t.Context(), 1, repo.attachments[0].FileID)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Reader.Close()
			if b, err := io.ReadAll(f.Reader); err != nil || string(b) != "a,b" {
				t.Fatal("file content mismatch")
			}
			arg.Route = nil
			arg.GeneratedFiles = []llm.GeneratedFile{{FileID: "invalid"}}
			if ok, err := svc.persistAssistantArtifactsIfPresent(t.Context(), arg); !ok || err != nil || len(repo.attachments) != 0 || !strings.HasPrefix(msg.Content, "a,b") || !strings.Contains(msg.Content, "未能保存") {
				t.Fatal("lost answer on download failure")
			}
		})
	}
}

func TestGeneratedFileLimit(t *testing.T) {
	files := mergeGeneratedFiles(nil, []llm.GeneratedFile{{FileID: "a"}, {FileID: "a"}, {FileID: "b"}, {FileID: "c"}, {FileID: "d"}, {FileID: "e"}})
	if len(files) != 4 || files[3].FileID != "d" {
		t.Fatal("file cap or dedup")
	}
}
