package conversation

import (
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/application/channel"
	appupload "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/application/upload"
	model "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/domain/conversation"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/config"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/objectstorage"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/ports/llm"
)

func TestAttachmentOfferFollowsSelectedRoute(t *testing.T) {
	svc := &Service{}
	gen := testRouteGenerationContext(&model.Conversation{PublicID: "conv_1"})
	gen.autoFiles = true
	gen.cfg.FileAllowedMIMETypes = "text/csv, image/png"
	gen.tools = []llm.ToolDefinition{{Name: "calendar"}}
	for _, protocol := range []string{llm.AdapterOpenAIResponses, llm.AdapterOpenAIChatCompletions, llm.AdapterGoogleGenerateContent, llm.AdapterAnthropicMessages} {
		route := &channel.ResolvedRoute{Protocol: protocol, UpstreamModel: "independent-alias"}
		prep := routeGenerationPreparationInput{Generation: gen, Route: route, PromptPlan: testRoutePromptPlan(), Mode: routeGenerationFailover}
		plan := svc.prepareRouteGeneration(t.Context(), prep)
		in := plan.generateInput
		if len(in.Tools) != 2 || in.Tools[0].Name != "calendar" || in.Tools[1].Name != attachmentToolName || !json.Valid(in.Tools[1].InputSchema) || !slices.Equal(plan.attachmentTool.formats, []string{"csv"}) {
			t.Fatalf("wrong offer for %s: %v", protocol, in.Tools)
		}
		if _, forced := in.Options["tool_choice"]; forced || plan.attachmentTool.used() {
			t.Fatal("ordinary chat must not force a file")
		}
		route.ModelCapabilitiesJSON = `{"functionCalling":false}`
		fallback := svc.prepareRouteGeneration(t.Context(), prep)
		if fallback.attachmentTool != nil || len(fallback.generateInput.Tools) != 1 || len(gen.tools) != 1 {
			t.Fatal("leaked tool across routes")
		}
	}
}

func TestAttachmentOfferGates(t *testing.T) {
	repo := &mutableUserSettingsRepository{values: map[uint]map[string]string{2: {"chat.auto_create_files": "false"}}}
	svc := &Service{repo: repo, uploadSvc: &appupload.Service{}}
	if !svc.autoAttachments(t.Context(), SendMessageInput{UserID: 1, ConversationID: 9, Content: "请整理一份材料"}) {
		t.Fatal("default off")
	}
	for _, in := range []SendMessageInput{{UserID: 2, ConversationID: 9}, {UserID: 1}, {UserID: 1, ConversationID: 9, Content: "导出为 Word：示例"}} {
		if svc.autoAttachments(t.Context(), in) {
			t.Fatal("preference, ephemeral or explicit export ignored")
		}
	}
	route := &channel.ResolvedRoute{Protocol: llm.AdapterOpenAIResponses}
	for _, in := range []llm.GenerateInput{
		{DisableTools: true}, {Ephemeral: true}, {Options: map[string]any{"tool_choice": "none"}}, {Tools: []llm.ToolDefinition{{Name: attachmentToolName}}},
	} {
		if offerAttachmentTool(&in, route, "") != nil {
			t.Fatal("unexpected file offer")
		}
	}
	if offerAttachmentTool(&llm.GenerateInput{}, route, "image/png") != nil {
		t.Fatal("no eligible format")
	}
	route.ModelCapabilitiesJSON = `{"autoCreateFiles":false}`
	if offerAttachmentTool(&llm.GenerateInput{}, route, "") != nil {
		t.Fatal("ignored model opt-out")
	}
	if offerAttachmentTool(&llm.GenerateInput{}, &channel.ResolvedRoute{Protocol: llm.AdapterOpenAIImageGenerations}, "") != nil {
		t.Fatal("unsupported route")
	}
}

func TestTerminalAttachmentPersistsWithoutText(t *testing.T) {
	cfg := config.NewRuntime(config.Config{})
	upload := appupload.NewServiceWithRuntime(cfg, &wordUploadRepo{}, nil, appupload.Hooks{}, appupload.ErrorSet{}, "test")
	upload.SetObjectStoreProvider(&conversationTestStoreProvider{store: objectstorage.NewLocal(t.TempDir())})
	repo := &mediaImageResultRepository{}
	svc := &Service{uploadSvc: upload, repo: repo, cfg: cfg}
	a := &attachmentTool{formats: []string{"csv"}}
	call := llm.ToolCall{ToolName: attachmentToolName, ArgumentsJSON: `{"format":"csv","title":"结果.csv","content":"a,b\nprivate,=1+1"}`}
	output := &llm.GenerateOutput{ToolCalls: []llm.ToolCall{call, call}}
	rows := a.terminal(output, "run", 2, 0)
	if len(rows) != 2 || rows[0].Status != "success" || rows[1].Status != "reused" || len(output.ToolCalls) != 0 || len(a.files) != 1 || a.failed {
		t.Fatal("file-only turn must terminate without another completion")
	}
	if strings.Contains(rows[0].InputJSON+rows[0].OutputJSON, "private") || !strings.Contains(a.moderationText(), "private") {
		t.Fatal("trace or moderation boundary")
	}
	msg := &model.Message{ID: 3}
	arg := persistMessageGenerationInput{SendInput: SendMessageInput{UserID: 1, ConversationID: 11}, AssistantMessage: msg, UserMessage: &model.Message{ID: 2}, AttachmentTool: a}
	ok, err := svc.persistAssistantArtifactsIfPresent(t.Context(), arg)
	if !ok || err != nil || len(repo.attachments) != 1 || repo.attachments[0].FileName != "结果.csv" || !strings.Contains(msg.Content, "附件下载") {
		t.Fatalf("save failed: %v %s", err, msg.Content)
	}
	file, err := upload.OpenFileContent(t.Context(), 1, repo.attachments[0].FileID)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Reader.Close()
	if b, err := io.ReadAll(file.Reader); err != nil || string(b) != "a,b\nprivate,'=1+1" {
		t.Fatal("download or spreadsheet safety")
	}
}

func TestAttachmentValidationAndBudget(t *testing.T) {
	good := llm.ToolCall{ToolName: attachmentToolName, ArgumentsJSON: `{"format":"txt","title":"test","content":"ok"}`}
	for _, raw := range []string{
		`{"format":"txt","title":"../test","content":"ok"}`, `{"format":"txt","title":"test","content":""}`,
		`{"format":"txt","title":"test","content":"ok","url":"https://invalid"}`, `{"format":"json","title":"test","content":"xyz"}`,
		`{"format":"pdf","title":"test","content":"ok"}`, `{}`, good.ArgumentsJSON + "{}", strings.Repeat("a", 2<<20+1),
	} {
		a := &attachmentTool{formats: []string{"txt", "json"}}
		call := good
		call.ArgumentsJSON = raw
		if a.stage(call, "run", 0).Status != "error" || len(a.files) != 0 || !a.failed {
			t.Fatal("invalid input accepted")
		}
	}
	a := &attachmentTool{formats: []string{"txt"}}
	out := &llm.GenerateOutput{ToolCalls: []llm.ToolCall{good, {ToolName: "calendar"}}}
	if a.terminal(out, "run", 2, 0) != nil || a.used() {
		t.Fatal("mixed calls must preserve the tool loop")
	}
	result := (&Service{}).executeAssistantToolCalls(t.Context(), executeAssistantToolCallsInput{AttachmentTool: a, ToolCalls: out.ToolCalls, RunID: "run"})
	if len(result.Rows) != 2 || result.Rows[0].Status != "success" || result.Rows[1].Status != "error" || result.FatalErr == nil || len(result.MCPToolUsage) != 0 {
		t.Fatal("wrong mixed batch routing or billing")
	}
	b := &attachmentTool{formats: []string{"txt"}}
	if b.stage(good, "run", llm.MaxGeneratedFiles).Status != "error" || len(b.files) != 0 {
		t.Fatal("shared file limit bypassed")
	}
}
