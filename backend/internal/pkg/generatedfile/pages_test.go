package generatedfile

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"io"
	"strings"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
)

func TestPDFTextPagination(t *testing.T) {
	pdf, err := Export("pdf", "# 示例\n"+strings.Repeat("正文 </stream> (x) /JavaScript\n", 60))
	if err != nil || MIME("a.pdf", pdf) != "application/pdf" || !bytes.Contains(pdf, []byte("/Count 2 ")) || bytes.Contains(pdf, []byte("/JavaScript")) {
		t.Fatal("unexpected PDF output")
	}
	if err := api.Validate(bytes.NewReader(pdf), nil); err != nil {
		t.Fatal(err)
	}
	if _, err = Export("pdf", strings.Repeat("文\n", 4000)); err == nil {
		t.Fatal("page limit ignored")
	}
}

func TestPresentationExport(t *testing.T) {
	deck, err := Export("pptx", "# 第一页\n<text>&\n# 第二页\n正文")
	if err != nil || MIME("slides.pptx", deck) != presentationMIME {
		t.Fatal("invalid presentation")
	}
	z, err := zip.NewReader(bytes.NewReader(deck), int64(len(deck)))
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, part := range z.File {
		r, err := part.Open()
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil || xml.Unmarshal(body, new(struct{})) != nil || bytes.Contains(body, []byte("TargetMode=")) {
			t.Fatal(part.Name)
		}
		if strings.HasPrefix(part.Name, "ppt/slides/slide") {
			seen++
		}
		if part.Name == "ppt/slides/slide1.xml" && !bytes.Contains(body, []byte("&lt;text&gt;&amp;")) {
			t.Fatal("markup injected")
		}
	}
	if seen != 2 {
		t.Fatalf("expected two slides, got %d", seen)
	}
	if _, err = Export("pptx", strings.Repeat("# 标题\n", 101)); err == nil {
		t.Fatal("slide limit ignored")
	}
}
