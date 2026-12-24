package conversation

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/application/channel"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/application/upload"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/config"
	infrallm "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/llm"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/objectstorage"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/persistence/models"
	persistenceconversation "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/persistence/postgres/conversation"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/ports/llm"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/shared/security"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Use the real conversation loop and Gemini transport. The scanned PDF fixture
// has no fallback text, so accidentally dropping the document cannot pass.
func streamComputePDF(t *testing.T, parent context.Context, serverURL string, maxCalls int, wantFile bool) *SendMessageResult {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = conn.Close() })
	if err := db.AutoMigrate(&models.User{}, &models.Conversation{}, &models.ConversationShare{}, &models.Message{},
		&models.Attachment{}, &models.FileObject{}, &models.UserStorageQuota{}, &models.UserSetting{}, &models.ChatRunEvent{}, &models.ChatContextRecord{}, &models.ConversationRun{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.User{}).Error; err != nil {
		t.Fatal(err)
	}
	chat := models.Conversation{UserID: 1, PublicID: "compute", Title: "compute", Model: "alias", SessionKey: "private-session"}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatal(err)
	}
	doc := scannedPDF()
	if err := db.Create(&models.FileObject{UserID: 1, FileID: doc.FileID, FileName: doc.FileName, FileCategory: doc.FileCategory,
		MimeType: doc.MimeType, DetectedMIME: doc.MimeType, SizeBytes: doc.FileSize, StoragePath: doc.StoragePath, ProcessingStatus: "failed"}).Error; err != nil {
		t.Fatal(err)
	}
	store := objectstorage.NewLocal(t.TempDir())
	if _, err := store.Put(t.Context(), doc.StoragePath, strings.NewReader("%PDF-1.7 scan"), objectstorage.PutOptions{ContentType: doc.MimeType}); err != nil {
		t.Fatal(err)
	}
	svc := failedPDFService(store)
	svc.repo, svc.logger = persistenceconversation.NewRepo(db), zap.NewNop()
	svc.cfg = config.NewRuntime(config.Config{MCPMaxLLMCallsPerRun: maxCalls, FileAllowedMIMETypes: "text/csv", ProcessTraceEnabled: true})
	svc.uploadSvc = upload.NewServiceWithRuntime(svc.cfg, persistenceconversation.NewRepo(db), nil, upload.Hooks{}, upload.ErrorSet{}, "test")
	svc.uploadSvc.SetObjectStoreProvider(&conversationTestStoreProvider{store: store})
	svc.routeResolver = &textTaskRouteResolverStub{routes: map[string]*channel.ResolvedRoute{
		"alias": {Protocol: llm.AdapterGoogleGenerateContent, PlatformModelName: "alias", UpstreamModel: "custom-route", BaseURL: serverURL, APIKey: "test-only",
			ModelCapabilitiesJSON: `{"inputModalities":["text","pdf"],"autoCreateFiles":true,"nativeTools":[
				{"key":"google.code_execution","protocols":["gemini_generate_content"],"type":"code_execution","payload":{"code_execution":{}}},
				{"key":"google.google_search","protocols":["gemini_generate_content"],"type":"google_search","payload":{"google_search":{}}}
			]}`},
	}}
	svc.llmClient = infrallm.NewClient(security.NewStrictOutboundPolicy(true))
	svc.generationStreams = newGenerationStreamRegistry(nil, defaultGenerationStreamOptions())
	defer svc.Close()
	ctx, release, ok := svc.AcquireMessageGenerationLifecycle(parent)
	if !ok {
		t.Fatal("missing generation lease")
	}
	defer release()
	defer svc.FinishMessageGeneration(ctx, "run_compute")
	checkRedacted := func(v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Error(err)
		}
		for _, sensitive := range []string{"multiply-private-task", "sensitive-row:", "result=42", "unverified-text", "str(6*7)", "private-traceback"} {
			if strings.Contains(string(b), sensitive) {
				t.Errorf("private calculation marker %q leaked into trace or storage", sensitive)
			}
		}
	}
	var visible strings.Builder
	result, err := svc.StreamMessage(ctx, SendMessageInput{
		UserID: 1, ConversationID: chat.ID, FileIDs: []string{doc.FileID}, Content: "private-question", ClientRunID: "run_compute",
		Options: map[string]any{"tools": []any{map[string]any{"code_execution": map[string]any{}}, map[string]any{"google_search": map[string]any{}}}},
		OnEvent: func(_ string, payload map[string]any) error { checkRedacted(payload); return nil },
	}, func(delta string) error { visible.WriteString(delta); return nil })
	if parent.Err() != nil {
		if !isMessageGenerationCanceledError(err) || visible.Len() != 0 {
			t.Fatalf("expected canceled run without visible text, got %v and %q", err, visible.String())
		}
	} else if err != nil {
		t.Fatal(err)
	} else if visible.String() != "final" || result.AssistantMessage.Content != "final" {
		t.Fatalf("only the final answer should be visible: stream=%q stored=%q", visible.String(), result.AssistantMessage.Content)
	}
	var events []models.ChatRunEvent
	if err := db.Find(&events).Error; err != nil || len(events) == 0 {
		t.Fatalf("missing persisted trace: %v", err)
	}
	checkRedacted(events)
	if parent.Err() == nil && result.LLMCallCount > 1 && !slices.ContainsFunc(events, func(event models.ChatRunEvent) bool {
		return event.EventScope == "tool_call" && event.ToolName == "deeix_calculate"
	}) {
		t.Error("expected a redacted calculation record, not a missing one")
	}
	var artifacts []models.ChatContextRecord
	if err := db.Find(&artifacts).Error; err != nil {
		t.Fatal(err)
	}
	checkRedacted(artifacts)
	if wantFile {
		var attachment models.Attachment
		if err := db.Where("message_id = ?", result.AssistantMessage.ID).First(&attachment).Error; err != nil || attachment.FileName != "summary.csv" {
			t.Fatalf("expected CSV on the final answer: %v, %s", err, result.AssistantMessage.ErrorCode)
		}
		file, err := svc.uploadSvc.OpenFileContent(t.Context(), 1, attachment.FileID)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Reader.Close()
		if data, err := io.ReadAll(file.Reader); err != nil || string(data) != "item,count\nproduct,42" {
			t.Fatal("downloaded file does not contain the computation result")
		}
	}
	return result
}

func TestGeminiPDFComputeProtocol(t *testing.T) {
	const (
		stream = "/v1beta/models/custom-route:streamGenerateContent"
		child  = "/v1beta/models/custom-route:generateContent"
		call   = `{"functionCall":{"name":"deeix_calculate","args":{"task":"multiply-private-task","data":"sensitive-row:6,7"}}}`
		second = `{"functionCall":{"name":"deeix_calculate","args":{"task":"multiply-private-task","data":"sensitive-row:8,9"}}}`
		exec   = `{"executableCode":{"language":"PYTHON","code":"print('result='+str(6*7))"}},{"codeExecutionResult":{"outcome":"OUTCOME_OK","output":"result=42\n"}},`
		failed = `{"executableCode":{"language":"PYTHON","code":"raise Exception()"}},{"codeExecutionResult":{"outcome":"OUTCOME_FAILED","output":"private-traceback"}},`
		answer = `{"candidates":[{"content":{"role":"model","parts":[{"text":"final"}]}}],"usageMetadata":{"promptTokenCount":300,"candidatesTokenCount":30}}`
	)
	for _, tc := range []struct {
		name                    string
		limit                   int
		calls, execution        string
		wantSuccess, wantErrors int
		cancelChild             bool
		wantFile                bool
	}{
		{name: "read without computing", limit: 5},
		{name: "only two calls allowed", limit: 2},
		{name: "isolated execution", limit: 5, calls: call, execution: exec, wantSuccess: 1},
		{name: "compute and export CSV", limit: 5, calls: call, execution: exec, wantSuccess: 1, wantFile: true},
		{name: "text is not proof of execution", limit: 5, calls: call, wantErrors: 1},
		{name: "hide failed execution details", limit: 5, calls: call, execution: failed, wantErrors: 1},
		{name: "reuse duplicate calculation", limit: 5, calls: call + "," + call, execution: exec, wantSuccess: 2},
		{name: "reserve final answer", limit: 3, calls: call + "," + second, execution: exec, wantSuccess: 1, wantErrors: 1},
		{name: "cancel while computing", limit: 5, calls: call, cancelChild: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var count atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				step := count.Add(1)
				var req struct {
					Tools    []map[string]json.RawMessage
					Contents json.RawMessage
				}
				raw, err := io.ReadAll(r.Body)
				if err != nil || json.Unmarshal(raw, &req) != nil || step > 3 || r.Method != http.MethodPost {
					t.Error("invalid or excess request")
					http.Error(w, "invalid", http.StatusBadRequest)
					return
				}
				body := string(raw)
				contains := func(s string) bool { return strings.Contains(body, s) }
				var native, search bool
				var functions string
				for _, tool := range req.Tools {
					native = native || tool["code_execution"] != nil || tool["codeExecution"] != nil
					search = search || tool["google_search"] != nil || tool["googleSearch"] != nil
					functions += string(tool["functionDeclarations"])
				}
				hasPDF := contains("application/pdf") && contains(base64.StdEncoding.EncodeToString([]byte("%PDF-1.7 scan")))
				if step == 2 {
					if r.URL.Path != child || r.URL.Query().Has("alt") || len(req.Tools) != 1 || len(req.Tools[0]) != 1 || !native || !contains(`"maxOutputTokens":4096`) ||
						!contains("sensitive-row:6,7") || !contains("multiply-private-task") || contains("private-question") || contains("private-session") ||
						contains("inlineData") || contains("fileData") || contains("parent-only") || contains("functionCall") {
						t.Errorf("calculation should receive only task data and hosted execution: %s %s", r.URL.Path, raw)
					}
					if tc.cancelChild {
						cancel()
						select {
						case <-r.Context().Done():
						case <-time.After(3 * time.Second):
							t.Error("child request did not honor cancellation")
						}
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[`+tc.execution+`{"text":"unverified-text"}]}}],"usageMetadata":{"promptTokenCount":200,"candidatesTokenCount":20,"toolUsePromptTokenCount":7}}`)
					return
				}
				if r.URL.Path != stream || r.URL.Query().Get("alt") != "sse" || !hasPDF || !contains("private-question") || native {
					t.Errorf("main request path=%s pdf=%v native execution=%v", r.URL.Path, hasPDF, native)
				}
				if step == 1 && (!search || !strings.Contains(functions, "deeix_create_file") || strings.Contains(functions, "deeix_calculate") != (tc.limit > 2)) {
					t.Errorf("unexpected tool selection (limit %d)", tc.limit)
				}
				if step == 3 {
					history := string(req.Contents)
					if !strings.Contains(history, "parent-only") || strings.Contains(history, "unverified-text") || strings.Contains(history, "private-traceback") ||
						strings.Count(history, "functionResponse") != tc.wantSuccess+tc.wantErrors ||
						strings.Count(history, "result=42") != tc.wantSuccess || strings.Count(history, `"error":`) != tc.wantErrors {
						t.Errorf("unexpected function result: %s", history)
					}
					if tc.limit == 3 && len(req.Tools) != 0 {
						t.Error("final synthesis must not offer more tools")
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				event := answer
				if step == 3 && tc.wantFile {
					if !strings.Contains(functions, "deeix_create_file") {
						t.Error("file tool must remain available for the final answer")
					}
					event = strings.Replace(answer, `{"text":"final"}`, `{"text":"final"},{"functionCall":{"name":"deeix_create_file","args":{"format":"csv","title":"summary","content":"item,count\nproduct,42"}}}`, 1)
				}
				if step == 1 && tc.calls != "" {
					parts := strings.Replace(tc.calls, `{"functionCall"`, `{"thoughtSignature":"parent-only","functionCall"`, 1)
					event = `{"candidates":[{"content":{"role":"model","parts":[` + parts + `]}}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":10}}`
				}
				_, _ = io.WriteString(w, "data: "+event+"\n\n")
			}))
			defer server.Close()
			got := streamComputePDF(t, ctx, server.URL, tc.limit, tc.wantFile)
			if tc.cancelChild {
				if count.Load() != 2 {
					t.Fatalf("expected cancellation after second request, got %d requests", count.Load())
				}
				return
			}
			calls, input, output := 1, int64(300), int64(30)
			if tc.calls != "" {
				calls, input, output = 3, 607, 60
			}
			var executions int64
			if tc.execution != "" {
				executions = 1
			}
			if int(count.Load()) != calls || got.LLMCallCount != calls || got.UserMessage.InputTokens != input ||
				got.AssistantMessage.OutputTokens != output || got.ServerSideToolUsage["code_execution"] != executions {
				t.Fatalf("requests=%d calls=%d tokens=%d/%d tools=%v", count.Load(), got.LLMCallCount, got.UserMessage.InputTokens, got.AssistantMessage.OutputTokens, got.ServerSideToolUsage)
			}
		})
	}
}
