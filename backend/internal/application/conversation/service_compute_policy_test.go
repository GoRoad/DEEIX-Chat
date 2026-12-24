package conversation

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/application/channel"
	model "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/domain/conversation"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/ports/llm"
)

func TestCalculationRoutePolicy(t *testing.T) {
	const enabled = `{"nativeTools":[{"key":"google.code_execution","defaultEnabled":true}]}`
	const allowed = `{"nativeToolKeys":["google.code_execution"]}`
	const disabled = `{"nativeTools":[{"key":"google.code_execution","enabled":false}],"nativeToolKeys":["google.code_execution"],"defaultOptions":{"tools":[{"codeExecution":{}}]}}`
	pdf := llm.ContentPart{Kind: llm.ContentPartDocument, MimeType: "Application/PDF; charset=binary", Data: []byte("bytes")}
	text := llm.ContentPart{Kind: llm.ContentPartFile, FileName: "report.pdf", Text: "application/pdf"}
	on := map[string]any{"tools": []any{map[string]any{"codeExecution": map[string]any{}}}}
	for _, tc := range []struct {
		name, capabilities string
		options            map[string]any
		part               llm.ContentPart
		native, separate   bool
	}{
		{"enabled defaults to auto", enabled, nil, pdf, false, true},
		{"missing document mime defaults to PDF", enabled, nil, llm.ContentPart{Kind: llm.ContentPartDocument, Data: []byte{1}}, false, true},
		{"extracted text is not a PDF", enabled, nil, text, true, false},
		{"no document bytes", enabled, nil, llm.ContentPart{Kind: llm.ContentPartDocument, MimeType: "application/pdf"}, true, false},
		{"camel case", allowed, on, pdf, false, true},
		{"legacy native type", allowed, map[string]any{"tools": []any{map[string]any{"type": "code_execution"}}}, text, true, false},
		{"native only", enabled, map[string]any{executionModeKey: executionNativeOnly}, pdf, false, false},
		{"native only compatible", enabled, map[string]any{executionModeKey: executionNativeOnly}, text, true, false},
		{"opt out", enabled, map[string]any{executionModeKey: executionOff}, pdf, false, false},
		{"opt out compatible", enabled, map[string]any{executionModeKey: executionOff}, text, false, false},
		{"opt out list", enabled, map[string]any{"tools": []any{}}, pdf, false, false},
		{"bad mode", enabled, map[string]any{executionModeKey: 42}, pdf, false, false},
		{"no selected tool", allowed, map[string]any{executionModeKey: executionAuto}, pdf, false, false},
		{"no permission", "{}", on, pdf, false, false},
		{"revoked", disabled, on, pdf, false, false},
		{"revoked compatible", disabled, nil, text, false, false},
		{"locked without defaults", `{"nativeToolKeys":["google.code_execution"],"lockedOptionPaths":["tools"]}`, on, pdf, false, false},
		{"locked native", `{"defaultOptions":{"tools":[{"code_execution":{}}],"deeix_code_execution_mode":"native_only"},"lockedOptionPaths":["tools"]}`, map[string]any{executionModeKey: executionAuto}, pdf, false, false},
		{"function calling disabled", `{"nativeToolKeys":["google.code_execution"],"functionCalling":false}`, on, pdf, false, false},
		{"tool choice none", enabled, map[string]any{"tool_choice": "none"}, pdf, false, false},
		{"function allowlist", enabled, map[string]any{"toolConfig": map[string]any{"functionCallingConfig": map[string]any{"allowedFunctionNames": []any{"lookup"}}}}, pdf, false, false},
		{"function mode none", enabled, map[string]any{"tool_config": map[string]any{"function_calling_config": map[string]any{"mode": "NONE"}}}, pdf, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gen := testRouteGenerationContext(&model.Conversation{})
			gen.input.Options = tc.options
			gen.canCalculate = true
			prompt := testRoutePromptPlan()
			prompt.Messages[1].Parts = []llm.ContentPart{tc.part} // earlier turn
			route := &channel.ResolvedRoute{Protocol: llm.AdapterGoogleGenerateContent, UpstreamModel: "custom-alias", ModelCapabilitiesJSON: tc.capabilities}
			plan := (&Service{}).prepareRouteGeneration(t.Context(), routeGenerationPreparationInput{
				Generation: gen, Route: route, PromptPlan: prompt, Mode: routeGenerationFailover,
			})
			if _, leaked := plan.generateInput.Options[executionModeKey]; leaked {
				t.Fatal("local option reached upstream")
			}
			native := providerToolOptionPayloads(plan.generateInput.Options["tools"])
			if (len(native) > 0) != tc.native || (tc.native && native[0]["code_execution"] == nil) || plan.calculationEnabled != tc.separate ||
				slices.ContainsFunc(plan.generateInput.Tools, isCalculationDefinition) != tc.separate {
				t.Fatalf("unexpected native tools: %v; calculator: %t", native, plan.calculationEnabled)
			}
		})
	}
}

func TestCalculationOptInBoundary(t *testing.T) {
	const caps = `{"nativeToolKeys":["google.google_search"]}`
	opts, _ := restrictUserChatOptions(map[string]any{executionModeKey: executionAuto, "tools": []any{
		map[string]any{"googleSearch": map[string]any{}, "code_execution": map[string]any{}},
	}, "headers": map[string]any{"extra": true}}, nil, false)
	if opts[executionModeKey] != executionAuto || opts["headers"] != nil {
		t.Fatalf("unexpected user options: %v", opts)
	}
	filtered, _, _ := resolveChatOptionsAndExecution(opts, llm.AdapterGoogleGenerateContent, modelOptionPolicyConfig{ModelCapabilitiesJSON: caps})
	tools := providerToolOptionPayloads(filtered["tools"])
	if len(tools) != 1 || len(tools[0]) != 1 || tools[0]["google_search"] == nil {
		t.Fatalf("unexpected mixed tool: %v", tools)
	}
	for _, protocol := range []string{llm.AdapterAnthropicMessages, llm.AdapterOpenAIResponses, llm.AdapterGeminiInteractions} {
		got, _ := resolveChatModelOptions(opts, protocol, modelOptionPolicyConfig{})
		if _, found := got[executionModeKey]; found {
			t.Fatalf("leaked mode on %s", protocol)
		}
	}
	route := &channel.ResolvedRoute{Protocol: llm.AdapterGoogleGenerateContent, ModelCapabilitiesJSON: `{"nativeToolKeys":["google.code_execution"]}`}
	original := map[string]any{"tools": []any{map[string]any{"code_execution": map[string]any{}}}}
	messages := []llm.Message{{Role: "user", Parts: []llm.ContentPart{{Kind: llm.ContentPartDocument, Data: []byte("doc")}}}}
	for _, tc := range []struct {
		input llm.GenerateInput
		fit   promptBudgetFit
	}{
		{llm.GenerateInput{Tools: []llm.ToolDefinition{{Name: calculationName}}}, promptBudgetFit{}},
		{llm.GenerateInput{DisableTools: true}, promptBudgetFit{}},
		{llm.GenerateInput{Ephemeral: true}, promptBudgetFit{}},
		{llm.GenerateInput{}, promptBudgetFit{Budget: 1, TokensAfter: 1}},
	} {
		input := tc.input
		input.Messages, input.Options = messages, original
		if planCalculation(&input, route, executionAuto, true, tc.fit) || input.Options["tools"] != nil ||
			len(input.Tools) != len(tc.input.Tools) || original["tools"] == nil {
			t.Fatal("unexpected tool grant or mutation")
		}
	}
}

func TestCalculationValidationAndBudgetStop(t *testing.T) {
	const valid = `{"task":"multiply","data":"6,7"}`
	for _, args := range []string{"", `{"task":"add"}`, `{"task":"add","data":" ","extra":"bad"}`, `{"task":"add","data":[1]}`, strings.Repeat("X", 65537)} {
		if _, ok := calculationArguments(llm.ToolCall{ArgumentsJSON: args}); ok {
			t.Fatal("accepted malformed arguments")
		}
	}
	call := llm.ToolCall{ToolName: calculationName, ArgumentsJSON: valid, ToolType: "function"}
	stopped := errors.New("budget exhausted")
	calls := 0
	run := func(context.Context, string) (string, error) { calls++; return "", stopped }
	service := &Service{}
	for _, input := range []executeAssistantToolCallsInput{
		{ToolCalls: []llm.ToolCall{call}},
		{ToolCalls: []llm.ToolCall{call}, Calculate: run, Ephemeral: true},
		{ToolCalls: []llm.ToolCall{{ToolName: calculationName, ArgumentsJSON: valid, ToolType: "mcp"}}, Calculate: run},
	} {
		res := service.executeAssistantToolCalls(t.Context(), input)
		if calls != 0 || len(res.Rows) != 1 || res.Rows[0].InputJSON != "" || res.Rows[0].Status != "error" {
			t.Fatalf("unexpected unauthorized call: %+v", res.Rows)
		}
	}
	res := service.executeAssistantToolCalls(t.Context(), executeAssistantToolCallsInput{ToolCalls: []llm.ToolCall{call, call}, Calculate: run})
	if !errors.Is(res.StopErr, stopped) || calls != 1 || len(res.Rows) != 1 || res.Rows[0].InputJSON != "" || res.Rows[0].OutputJSON != "" {
		t.Fatalf("unexpected budget refusal: %+v", res)
	}
	child := calculationInput(valid, map[string]any{"max_output_tokens": 300, "system": "private", "cachedContent": "cache", "safetySettings": "strict"})
	if messageRequestMaxOutputTokens(child.Options) != 300 || len(child.Options) != 3 || child.Options["safetySettings"] != "strict" || !child.Ephemeral {
		t.Fatalf("unsafe child request: %+v", child)
	}
	large := `{"outcome":"OUTCOME_OK","output":"` + strings.Repeat("x", 32769) + `"}`
	if calculationOutput(&llm.GenerateOutput{ServerToolCalls: []llm.ToolCall{{ToolName: "code_execution", Status: "completed", OutputJSON: large}}}) != "" {
		t.Fatal("oversize stdout accepted")
	}
}
