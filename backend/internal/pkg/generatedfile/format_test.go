package generatedfile

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"
)

func TestExportOffice(t *testing.T) {
	document, err := Export("docx", "# Example\n检验文本 & <>")
	if err != nil || MIME("example.docx", document) != WordMIME {
		t.Fatalf("Word export: %v (%d bytes)", err, len(document))
	}
	r, err := zip.NewReader(bytes.NewReader(document), int64(len(document)))
	if err != nil {
		t.Fatal(err)
	}
	xml, err := r.Open("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	defer xml.Close()
	data, err := io.ReadAll(xml)
	if err != nil || !bytes.Contains(data, []byte("检验文本 &amp; &lt;&gt;")) {
		t.Fatal("missing or unescaped text")
	}
	sheet, err := Export("xlsx", "name,item\n中文,\"=1+2\"")
	if err != nil || MIME("book.xlsx", sheet) != workbookMIME {
		t.Fatalf("Excel export: %v (%d bytes)", err, len(sheet))
	}
	book, err := excelize.OpenReader(bytes.NewReader(sheet))
	if err != nil {
		t.Fatal(err)
	}
	defer book.Close()
	if s, e := book.GetCellValue("Sheet1", "B2"); e != nil || s != "=1+2" {
		t.Fatal("value not preserved")
	}
	if s, e := book.GetCellFormula("Sheet1", "B2"); e != nil || s != "" {
		t.Fatal("formula injected")
	}
	if _, err := Export("xlsx", "a,b\nc"); err == nil {
		t.Fatal("inconsistent table")
	}
	if MIME("wrong.docx", sheet) != "" || MIME("wrong.xlsx", document) != "" {
		t.Fatal("wrong OOXML extension")
	}
}

func TestGeneratedFileValidation(t *testing.T) {
	if b, err := Export("csv", "a,b\n=1+2,-5"); err != nil || string(b) != "a,b\n'=1+2,-5" {
		t.Fatal("unsafe CSV export")
	}
	good := map[string]string{"资料.MD": "# Notes", "example.txt": "hello", "a.csv": "a,b\n1,2", "f.json": "{\"a\":1}", "a.pdf": "%PDF-1.4\n%%EOF"}
	for name, s := range good {
		if MIME(name, []byte(s)) == "" {
			t.Errorf("rejected %s", name)
		}
	}
	for name, s := range map[string]string{"foo.json": "not json", "a.md": "<html>oops", "foo.pdf": "not a PDF", "a.txt": "\x00", "a.bmp": "foo", "a.jpeg": "bad", "a.exe": "exe", "a.txt.exe": "no", "../d.md": "no", "data.svg": "<svg/>"} {
		if MIME(name, []byte(s)) != "" {
			t.Errorf("accepted %s", name)
		}
	}
	if InlineName("", "text/plain;charset=utf-8", 2) != "result-2.txt" || InlineName("a.txt", "application/pdf", 1) != "" || InlineName("../x", "text/csv", 1) != "" {
		t.Fatal("inline filename policy")
	}
	if _, e := Export("docx", strings.Repeat("\nA", 8000)); e == nil {
		t.Fatal("paragraph limit")
	}
	if _, e := Export("txt", strings.Repeat("x", 1<<20+1)); e == nil {
		t.Fatal("size limit")
	}
}

func TestPresentationArchive(t *testing.T) {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for k, v := range map[string]string{
		"_rels/.rels": "<Relationships/>", "ppt/presentation.xml": "<presentation/>",
		"[Content_Types].xml": fmt.Sprintf("<Types><Override PartName=\"/ppt/presentation.xml\" ContentType=\"%s.main+xml\"/></Types>", presentationMIME),
	} {
		f, e := z.Create(k)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = io.WriteString(f, v); e != nil {
			t.Fatal(e)
		}
	}
	if e := z.Close(); e != nil {
		t.Fatal(e)
	}
	if MIME("slides.pptx", b.Bytes()) != presentationMIME {
		t.Fatal("presentation")
	}
}
