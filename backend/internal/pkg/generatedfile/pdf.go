package generatedfile

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
)

// Both fixed-page exporters wrap long lines and reject oversized documents
// instead of silently truncating them.
func wrapLines(line string, width int) []string {
	var lines []string
	start, n := 0, 0
	for i, r := range line {
		units := 2
		if r >= ' ' && r < 127 {
			units = 1
		}
		if n+units > width {
			lines = append(lines, line[start:i])
			start = i
			n = 0
		}
		n += units
	}
	return append(lines, line[start:])
}

// exportPDF emits text only, using the reader's standard Simplified Chinese
// CJK font. Model text is never interpreted as PDF syntax.
func exportPDF(text string) ([]byte, error) {
	var pages []string
	var page strings.Builder
	y := 780
	for line := range strings.SplitSeq(strings.ReplaceAll(text, "\t", "    "), "\n") {
		line, heading := strings.CutPrefix(strings.TrimSuffix(line, "\r"), "# ")
		size := 11
		if heading {
			size = 16
		}
		for _, part := range wrapLines(line, 900/size) {
			if y < 55 {
				pages = append(pages, page.String())
				if len(pages) >= 100 {
					return nil, errors.New("too many PDF pages")
				}
				page.Reset()
				y = 780
			}
			fmt.Fprintf(&page, "BT /F1 %d Tf 50 %d Td <", size, y)
			for _, r := range part {
				if r > 0xffff || r < 32 {
					return nil, errors.New("unsupported PDF character")
				}
				fmt.Fprintf(&page, "%04X", r)
			}
			page.WriteString("> Tj ET\n")
			y -= size + 9
		}
	}
	pages = append(pages, page.String())
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"", // Filled below after assigning page references.
		"<< /Type /Font /Subtype /Type0 /BaseFont /STSong-Light /Encoding /UniGB-UCS2-H /DescendantFonts [4 0 R] /ToUnicode 6 0 R >>",
		"<< /Type /Font /Subtype /CIDFontType0 /BaseFont /STSong-Light /CIDSystemInfo << /Registry (Adobe) /Ordering (GB1) /Supplement 4 >> /FontDescriptor 5 0 R /DW 1000 /W [1 95 500] >>",
		"<< /Type /FontDescriptor /FontName /STSong-Light /Flags 6 /FontBBox [-25 -254 1000 880] /ItalicAngle 0 /Ascent 880 /Descent -120 /CapHeight 700 /StemV 90 >>",
		pdfStream("/CIDInit /ProcSet findresource begin\n12 dict begin begincmap\n/CIDSystemInfo << /Registry (Adobe) /Ordering (UCS) /Supplement 0 >> def\n/CMapName /DEEIX-UCS def /CMapType 2 def\n1 begincodespacerange\n<0000> <FFFF>\nendcodespacerange\n1 beginbfrange\n<0000> <FFFF> <0000>\nendbfrange\nendcmap CMapName currentdict /CMap defineresource pop end end\n"),
	}
	var refs strings.Builder
	for _, p := range pages {
		id := len(objects) + 1
		fmt.Fprintf(&refs, "%d 0 R ", id)
		objects = append(objects, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>", id+1), pdfStream(p))
	}
	objects[1] = fmt.Sprintf("<< /Type /Pages /Count %d /Kids [%s] >>", len(pages), refs.String())
	var out, xref bytes.Buffer
	out.WriteString("%PDF-1.5\n%\xe2\xe3\xcf\xd3\n")
	fmt.Fprintf(&xref, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for i, obj := range objects {
		fmt.Fprintf(&xref, "%010d 00000 n \n", out.Len())
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	offset := out.Len()
	out.Write(xref.Bytes())
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, offset)
	return out.Bytes(), nil
}

func pdfStream(s string) string {
	return fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(s), s)
}
