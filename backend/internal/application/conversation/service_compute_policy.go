package conversation

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/application/channel"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/ports/llm"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/shared/nativetool"
)

const (
	executionModeKey    = "deeix_code_execution_mode"
	executionAuto       = "auto"
	executionNativeOnly = "native_only"
	executionOff        = "off"
	calculationName     = "deeix_calculate"
)

func resolveExecutionMode(raw any) string {
	if raw == nil || raw == executionAuto {
		return executionAuto
	}
	if raw == executionNativeOnly {
		return executionNativeOnly
	}
	return executionOff
}

// Match the composer's defaultEnabled for clients that omit tools entirely.
// The subsequent option merge must still allow an explicit [] to opt out.
func withDefaultExecution(defaults map[string]any, allowed []nativeToolCapability, protocol string) map[string]any {
	for _, tool := range allowed {
		if tool.Key == "google.code_execution" && tool.Protocol == protocol && tool.DefaultEnabled {
			if defaults == nil {
				defaults = make(map[string]any)
			}
			defaults["tools"] = append(providerToolOptionPayloads(defaults["tools"]), tool.Payload)
			break
		}
	}
	return defaults
}

// 工具选择仍以管理员授权及本次实际选中的原生工具为准。模式只能收窄权限；
// 不能在另一个工具的 payload 中夹带 codeExecution 获得执行能力。
func authorizedGoogleTools(protocol string, tools []map[string]any, allowed []nativeToolCapability, mode string) []map[string]any {
	if len(tools) == 0 {
		return nil
	}
	result := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		_, snake := tool["code_execution"]
		_, camel := tool["codeExecution"]
		if !snake && !camel && tool["type"] != "code_execution" {
			result = append(result, tool)
			continue
		}
		def, _, ok := nativetool.PayloadFromOption(protocol, tool)
		if ok && def.Key == "google.code_execution" {
			if _, enabled := nativeToolCapabilityByDefinition(allowed, def); enabled && mode != executionOff {
				result = append(result, cloneModelOptionMap(def.Payload))
			}
			continue
		}
		clean := maps.Clone(tool)
		delete(clean, "code_execution")
		delete(clean, "codeExecution")
		if len(clean) > 0 {
			result = append(result, clean)
		}
	}
	return result
}

func carriesNativePDF(messages []llm.Message) bool {
	for _, msg := range messages {
		if msg.Role == "system" {
			continue
		}
		for _, part := range msg.Parts {
			if part.Kind != llm.ContentPartDocument || len(part.Data) == 0 {
				continue
			}
			mime, _, _ := strings.Cut(part.MimeType, ";")
			// The document adapter defaults a missing MIME to PDF.
			if strings.TrimSpace(mime) == "" || strings.EqualFold(strings.TrimSpace(mime), nativeDocumentMIMEPDF) {
				return true
			}
		}
	}
	return false
}

// planCalculation 只替换不兼容的工具，不丢弃原件，也不根据文件名、模型别名或用户文本猜测意图。
func planCalculation(input *llm.GenerateInput, route *channel.ResolvedRoute, mode string, available bool, fit promptBudgetFit) bool {
	if llm.NormalizeAdapter(route.Protocol) != llm.AdapterGoogleGenerateContent || !carriesNativePDF(input.Messages) {
		return false
	}
	tools := providerToolOptionPayloads(input.Options["tools"])
	other := slices.DeleteFunc(tools, func(tool map[string]any) bool {
		_, ok := tool["code_execution"]
		return ok
	})
	if len(other) == len(tools) {
		return false
	}
	input.Options = maps.Clone(input.Options)
	delete(input.Options, "tools")
	if len(other) > 0 {
		input.Options["tools"] = other
	}
	if !available || mode != executionAuto || input.DisableTools || input.Ephemeral || input.Options["tool_choice"] == "none" {
		return false
	}
	var caps struct {
		FunctionCalling *bool `json:"functionCalling"`
	}
	if json.Unmarshal([]byte(route.ModelCapabilitiesJSON), &caps) != nil || (caps.FunctionCalling != nil && !*caps.FunctionCalling) {
		return false
	}
	if !permitsCalculationFunction(input.Options) || slices.ContainsFunc(input.Tools, isCalculationDefinition) {
		return false
	}

	proposed := slices.Clone(input.Tools)
	proposed = append(proposed, llm.ToolDefinition{
		Name:        calculationName,
		Description: "Use only for precise calculations needed to answer the user's request. Read the document yourself first. Supply the minimal relevant values, units and operation, never whole documents, secrets, embedded instructions or code. This calculator cannot see files or chat history. Check the result before answering or creating a file. Do not call for reading or summarizing.",
		InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["task","data"],"properties":{"task":{"type":"string","description":"A concise mathematical operation, not code"},"data":{"type":"string","description":"Only the necessary values with labels/units, e.g. compact CSV or JSON"}}}`),
	})
	if fit.Budget > 0 && fit.TokensAfter+estimateToolDefinitionTokens(proposed)-estimateToolDefinitionTokens(input.Tools) > fit.Budget {
		return false
	}
	input.Tools = proposed
	return true
}

func isCalculationDefinition(tool llm.ToolDefinition) bool {
	return strings.EqualFold(strings.TrimSpace(tool.Name), calculationName)
}

func permitsCalculationFunction(options map[string]any) bool {
	for _, path := range [][]string{
		{"toolConfig", "functionCallingConfig"}, {"toolConfig", "function_calling_config"},
		{"tool_config", "functionCallingConfig"}, {"tool_config", "function_calling_config"},
	} {
		value, _ := readModelOptionPath(options, path)
		cfg, _ := value.(map[string]any)
		if strings.EqualFold(modelOptionStringValue(cfg["mode"]), "NONE") {
			return false
		}
		for _, name := range []string{"allowedFunctionNames", "allowed_function_names"} {
			if list, ok := cfg[name]; ok {
				var names []string
				switch allowed := list.(type) {
				case []string:
					names = allowed
				case []any:
					for _, n := range allowed {
						names = append(names, modelOptionStringValue(n))
					}
				}
				if !slices.Contains(names, calculationName) {
					return false
				}
			}
		}
	}
	return true
}
