package conversation

import (
	"regexp"
	"strings"

	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/ports/llm"
)

// Only a command at the very beginning of the actual user turn can trigger an export.
// Never treat quoted assistant output, a prompt fragment or an uploaded file as a request.
var exportCommand = regexp.MustCompile(`(?i)^(?:/export[ \t]+|导出为[ \t]*)(docx|word|excel|xlsx|pdf|pptx|ppt|csv|txt|md|markdown|json)(?:[ \t]*[:：][ \t]*|\s+)(?s:.+)$`)

func requestedExport(content string) string {
	m := exportCommand.FindStringSubmatch(strings.TrimSpace(content))
	if len(m) == 0 {
		return ""
	}
	switch format := strings.ToLower(m[1]); format {
	case "ppt":
		return "pptx"
	case "word":
		return "docx"
	case "excel":
		return "xlsx"
	case "markdown":
		return "md"
	default:
		return format
	}
}

// Ask for the final content in the same model call. The server writes the file.
func prepareExportPrompt(messages []llm.Message, format string) {
	if format == "" {
		return
	}
	instruction := "The application will save this response as a ." + format + " attachment. Return only the requested body, without a preamble, download links, scripts, or surrounding code fences."
	switch format {
	case "csv", "xlsx":
		instruction += " Return comma-separated CSV with a header and the same number of fields per record. Quote fields containing commas."
	case "json":
		instruction += " Return valid JSON."
	case "pptx":
		instruction += " Start each slide with # title on its own line, then one point per line."
	case "docx", "pdf":
		instruction += " Use plain text paragraphs separated by newlines, with # for top-level headings."
	}
	for i := len(messages) - 1; i >= 0; i-- {
		msg := &messages[i]
		if msg.Role != "user" {
			continue
		}
		if len(msg.Parts) > 0 {
			msg.Parts = append(append([]llm.ContentPart(nil), msg.Parts...), llm.ContentPart{Kind: "text", Text: "\n\n" + instruction, Dynamic: true})
		} else {
			msg.Content += "\n\n" + instruction
		}
		return
	}
}
