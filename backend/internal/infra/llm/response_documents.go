package llm

import (
	"strings"

	portllm "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/ports/llm"
)

// responseFiles 仅信任本次成功的解释器输出，不扫描 Markdown、工具参数或历史消息。
func responseFiles(items []any) []portllm.GeneratedFile {
	containers := map[string]bool{}
	for _, raw := range items {
		item := asMap(raw)
		if item["type"] == "code_interpreter_call" && item["status"] == "completed" {
			if id, ok := item["container_id"].(string); ok && id != "" {
				containers[id] = true
			}
		}
	}
	if len(containers) == 0 {
		return nil
	}
	seen := map[[2]string]bool{}
	var docs []portllm.GeneratedFile
	for _, raw := range items {
		item := asMap(raw)
		if item["type"] != "message" || item["role"] != "assistant" {
			continue
		}
		for _, part := range asSlice(item["content"]) {
			block := asMap(part)
			if block["type"] != "output_text" {
				continue
			}
			for _, entry := range asSlice(block["annotations"]) {
				a := asMap(entry)
				cid, _ := a["container_id"].(string)
				fid, _ := a["file_id"].(string)
				name, _ := a["filename"].(string)
				key := [2]string{cid, fid}
				if a["type"] != "container_file_citation" || !containers[cid] || fid == "" || seen[key] || strings.TrimSpace(name) == "" {
					continue
				}
				seen[key] = true
				docs = append(docs, portllm.GeneratedFile{ContainerID: cid, FileID: fid, Filename: name})
				if len(docs) == portllm.MaxGeneratedFiles {
					return docs
				}
			}
		}
	}
	return docs
}
