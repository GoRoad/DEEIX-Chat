package llm

import "testing"

func TestResponseFilesRequireCompletedMatchingContainer(t *testing.T) {
	call := map[string]any{"type": "code_interpreter_call", "status": "completed", "container_id": "cntr_demo"}
	ref := map[string]any{"type": "container_file_citation", "container_id": "cntr_demo", "file_id": "cfile_test", "filename": "报告.docx"}
	block := map[string]any{"type": "output_text", "annotations": []any{ref, ref}}
	msg := map[string]any{"type": "message", "role": "assistant", "content": []any{block}}
	items := []any{msg, call}
	if len(responseFiles(items)) != 1 {
		t.Fatal("duplicates or order")
	}
	for _, ext := range []string{".xlsx", ".pdf", ".pptx", ".csv", ".png", ".md", ".json", ".txt"} {
		ref["filename"] = "report" + ext
		if files := responseFiles(items); len(files) != 1 || files[0].Filename != "report"+ext {
			t.Fatal("missing output", ext)
		}
	}
	for _, bad := range []struct {
		obj          map[string]any
		field, other string
	}{
		{msg, "role", "user"}, {ref, "type", "file_citation"}, {ref, "container_id", "cntr_other"},
		{ref, "filename", ""}, {call, "status", "failed"}, {block, "type", "input_text"},
	} {
		orig := bad.obj[bad.field]
		bad.obj[bad.field] = bad.other
		if len(responseFiles(items)) != 0 {
			t.Errorf("unexpected document: %s", bad.field)
		}
		bad.obj[bad.field] = orig
	}
}
