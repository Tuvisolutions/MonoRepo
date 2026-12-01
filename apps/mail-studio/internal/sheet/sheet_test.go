package sheet

import (
	"archive/zip"
	"bytes"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
)

const (
	nsMain = `xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"`
	nsRel  = `xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"`
)

func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(files[name])); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

type workbookOpts struct {
	sheetXML    string
	shared      string // full <sst> document or ""
	styles      string // full <styleSheet> document or ""
	workbookPr  string
	extraSheets map[string]string
	sheetsXML   string // overrides the <sheets> element
	relsXML     string // overrides workbook rels
}

func makeXLSX(t *testing.T, o workbookOpts) []byte {
	t.Helper()
	sheets := o.sheetsXML
	if sheets == "" {
		sheets = `<sheets><sheet name="Clients" sheetId="1" r:id="rId1"/></sheets>`
	}
	rels := o.relsXML
	if rels == "" {
		rels = `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
			`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>` +
			`<Relationship Id="rId8" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/sharedStrings" Target="sharedStrings.xml"/>` +
			`<Relationship Id="rId9" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>` +
			`</Relationships>`
	}
	files := map[string]string{
		"[Content_Types].xml": `<?xml version="1.0" encoding="UTF-8"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"/>`,
		"_rels/.rels": `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
			`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`,
		"xl/workbook.xml":            `<?xml version="1.0" encoding="UTF-8"?><workbook ` + nsMain + ` ` + nsRel + `>` + o.workbookPr + sheets + `</workbook>`,
		"xl/_rels/workbook.xml.rels": `<?xml version="1.0" encoding="UTF-8"?>` + rels,
	}
	if o.sheetXML != "" {
		files["xl/worksheets/sheet1.xml"] = o.sheetXML
	}
	if o.shared != "" {
		files["xl/sharedStrings.xml"] = o.shared
	}
	if o.styles != "" {
		files["xl/styles.xml"] = o.styles
	}
	for name, content := range o.extraSheets {
		files[name] = content
	}
	return makeZip(t, files)
}

func sheetDoc(rows string) string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><worksheet ` + nsMain + ` ` + nsRel + `><sheetData>` + rows + `</sheetData><mergeCells count="0"/></worksheet>`
}

func mustParse(t *testing.T, name string, data []byte) *Table {
	t.Helper()
	table, err := Parse(name, data)
	if err != nil {
		t.Fatalf("Parse(%s): %v", name, err)
	}
	return table
}

func assertTable(t *testing.T, got *Table, headers []string, rows [][]string) {
	t.Helper()
	if !reflect.DeepEqual(got.Headers, headers) {
		t.Fatalf("headers = %q, want %q", got.Headers, headers)
	}
	if !reflect.DeepEqual(got.Rows, rows) {
		t.Fatalf("rows = %q, want %q", got.Rows, rows)
	}
}

func TestXLSXCellTypesSparseAndSkippedRows(t *testing.T) {
	shared := `<?xml version="1.0" encoding="UTF-8"?><sst ` + nsMain + ` count="5" uniqueCount="5">` +
		`<si><t>Email</t></si>` +
		`<si><t xml:space="preserve"> Name </t></si>` +
		`<si><r><rPr><b/></rPr><t>Ana</t></r><r><t xml:space="preserve"> Lima</t></r><rPh sb="0" eb="1"><t>PHONETIC</t></rPh></si>` +
		`<si><t>ana@example.com</t></si>` +
		`<si><t>Phone</t></si>` +
		`</sst>`
	rows := `<row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>1</v></c><c r="C1" t="s"><v>4</v></c><c r="D1" t="inlineStr"><is><t>Active</t></is></c><c r="E1" t="inlineStr"><is><t>Score</t></is></c><c r="F1" t="inlineStr"><is><t>Formula</t></is></c><c r="G1" t="inlineStr"><is><t>Err</t></is></c></row>` +
		`<row r="2"><c r="A2" t="s"><v>3</v></c><c r="B2" t="s"><v>2</v></c><c r="C2"><v>6.1412345678E10</v></c><c r="D2" t="b"><v>1</v></c><c r="E2"><v>4.5</v></c><c r="F2" t="str"><f>A2</f><v>computed</v></c><c r="G2" t="e"><v>#N/A</v></c></row>` +
		// Row 3 and 4 are absent; row 5 is sparse (no B, no D cell elements).
		`<row r="5"><c r="A5" t="inlineStr"><is><r><t>bo</t></r><r><t>@example.com</t></r></is></c><c r="C5"><v>12</v></c><c r="E5" t="b"><v>0</v></c></row>` +
		// Trailing empty/styled rows are skipped.
		`<row r="6"><c r="A6" s="0"/><c r="B6" t="inlineStr"><is><t>   </t></is></c></row>` +
		`<row r="7"/>`
	data := makeXLSX(t, workbookOpts{sheetXML: sheetDoc(rows), shared: shared})
	got := mustParse(t, "clients.xlsx", data)
	if got.SheetName != "Clients" {
		t.Fatalf("sheet name = %q", got.SheetName)
	}
	assertTable(t, got,
		[]string{"Email", "Name", "Phone", "Active", "Score", "Formula", "Err"},
		[][]string{
			{"ana@example.com", "Ana Lima", "61412345678", "TRUE", "4.5", "computed", ""},
			{"bo@example.com", "", "12", "", "FALSE", "", ""},
		})
}

func TestXLSXCellsWithoutReferencesUseCursor(t *testing.T) {
	rows := `<row><c t="inlineStr"><is><t>Email</t></is></c><c t="inlineStr"><is><t>Name</t></is></c></row>` +
		`<row><c t="inlineStr"><is><t>a@example.com</t></is></c><c t="inlineStr"><is><t>A</t></is></c></row>`
	got := mustParse(t, "x.xlsx", makeXLSX(t, workbookOpts{sheetXML: sheetDoc(rows)}))
	assertTable(t, got, []string{"Email", "Name"}, [][]string{{"a@example.com", "A"}})
}

const dateStyles = `<?xml version="1.0" encoding="UTF-8"?><styleSheet ` + nsMain + `>` +
	`<numFmts count="2"><numFmt numFmtId="164" formatCode="dd/mm/yyyy"/><numFmt numFmtId="165" formatCode="h:mm"/><numFmt numFmtId="166" formatCode="&quot;day&quot;\ 0.00"/></numFmts>` +
	`<cellStyleXfs count="1"><xf numFmtId="14"/></cellStyleXfs>` +
	`<cellXfs count="6"><xf numFmtId="0"/><xf numFmtId="14"/><xf numFmtId="164"/><xf numFmtId="165"/><xf numFmtId="22"/><xf numFmtId="166"/></cellXfs>` +
	`</styleSheet>`

func TestXLSXDates(t *testing.T) {
	rows := `<row r="1"><c r="A1" t="inlineStr"><is><t>Plain</t></is></c><c r="B1" t="inlineStr"><is><t>Builtin</t></is></c><c r="C1" t="inlineStr"><is><t>Custom</t></is></c><c r="D1" t="inlineStr"><is><t>Time</t></is></c><c r="E1" t="inlineStr"><is><t>DateTime</t></is></c><c r="F1" t="inlineStr"><is><t>Quoted</t></is></c></row>` +
		`<row r="2"><c r="A2" s="0"><v>45000</v></c><c r="B2" s="1"><v>45000</v></c><c r="C2" s="2"><v>45000</v></c><c r="D2" s="3"><v>0.5</v></c><c r="E2" s="4"><v>45000.5</v></c><c r="F2" s="5"><v>3</v></c></row>` +
		`<row r="3"><c r="A3" s="0"><v>1</v></c><c r="B3" s="1"><v>1</v></c><c r="C3" s="2"><v>61</v></c><c r="D3" s="4"><v>0.25</v></c></row>`
	got := mustParse(t, "dates.xlsx", makeXLSX(t, workbookOpts{sheetXML: sheetDoc(rows), styles: dateStyles}))
	assertTable(t, got,
		[]string{"Plain", "Builtin", "Custom", "Time", "DateTime", "Quoted"},
		[][]string{
			{"45000", "2023-03-15", "2023-03-15", "0.5", "2023-03-15 12:00", "3"},
			{"1", "1900-01-01", "1900-03-01", "06:00", "", ""},
		})
}

func TestXLSXDate1904(t *testing.T) {
	rows := `<row r="1"><c r="A1" t="inlineStr"><is><t>Joined</t></is></c></row>` +
		`<row r="2"><c r="A2" s="1"><v>43538</v></c></row>` +
		`<row r="3"><c r="A3" s="1"><v>0</v></c></row>`
	got := mustParse(t, "d.xlsx", makeXLSX(t, workbookOpts{
		sheetXML:   sheetDoc(rows),
		styles:     dateStyles,
		workbookPr: `<workbookPr date1904="1"/>`,
	}))
	assertTable(t, got, []string{"Joined"}, [][]string{{"2023-03-15"}, {"1904-01-01"}})
}

func TestXLSXHiddenFirstSheetAndAbsoluteTarget(t *testing.T) {
	hidden := sheetDoc(`<row r="1"><c r="A1" t="inlineStr"><is><t>Secret</t></is></c></row><row r="2"><c r="A2" t="inlineStr"><is><t>x</t></is></c></row>`)
	visible := sheetDoc(`<row r="1"><c r="A1" t="inlineStr"><is><t>Email</t></is></c></row><row r="2"><c r="A2" t="inlineStr"><is><t>v@example.com</t></is></c></row>`)
	data := makeXLSX(t, workbookOpts{
		sheetsXML: `<sheets><sheet name="Hidden" sheetId="1" state="hidden" r:id="rId1"/><sheet name="Visible" sheetId="2" r:id="rId2"/></sheets>`,
		relsXML: `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
			`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>` +
			`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="/xl/worksheets/data.xml"/>` +
			`</Relationships>`,
		sheetXML:    hidden,
		extraSheets: map[string]string{"xl/worksheets/data.xml": visible},
	})
	got := mustParse(t, "two.xlsx", data)
	if got.SheetName != "Visible" {
		t.Fatalf("sheet name = %q, want Visible", got.SheetName)
	}
	assertTable(t, got, []string{"Email"}, [][]string{{"v@example.com"}})
}

func TestXLSXEmptyAndDuplicateHeadersAndWideRows(t *testing.T) {
	rows := `<row r="2"><c r="A2" t="inlineStr"><is><t>Email</t></is></c><c r="C2" t="inlineStr"><is><t>email</t></is></c><c r="D2" t="inlineStr"><is><t>Name</t></is></c><c r="E2" t="inlineStr"><is><t>Name</t></is></c><c r="F2" t="inlineStr"><is><t>Column 2</t></is></c></row>` +
		`<row r="3"><c r="A3" t="inlineStr"><is><t>a@example.com</t></is></c><c r="G3"><v>7</v></c></row>`
	got := mustParse(t, "h.xlsx", makeXLSX(t, workbookOpts{sheetXML: sheetDoc(rows)}))
	assertTable(t, got,
		[]string{"Email", "Column 2", "email (2)", "Name", "Name (2)", "Column 2 (2)", "Column 7"},
		[][]string{{"a@example.com", "", "", "", "", "", "7"}})
}

func TestXLSXSniffedRegardlessOfExtension(t *testing.T) {
	rows := `<row r="1"><c r="A1" t="inlineStr"><is><t>Email</t></is></c></row><row r="2"><c r="A2" t="inlineStr"><is><t>z@example.com</t></is></c></row>`
	got := mustParse(t, "upload.csv", makeXLSX(t, workbookOpts{sheetXML: sheetDoc(rows)}))
	assertTable(t, got, []string{"Email"}, [][]string{{"z@example.com"}})
}

func TestXLSXHeaderOnlyIsEmpty(t *testing.T) {
	rows := `<row r="1"><c r="A1" t="inlineStr"><is><t>Email</t></is></c></row>`
	_, err := Parse("h.xlsx", makeXLSX(t, workbookOpts{sheetXML: sheetDoc(rows)}))
	if !errors.Is(err, ErrEmpty) {
		t.Fatalf("err = %v, want ErrEmpty", err)
	}
}

func TestXLSXDecompressionLimit(t *testing.T) {
	prev := maxEntryBytes
	maxEntryBytes = 2048 // larger than every fixture part except the sheet
	t.Cleanup(func() { maxEntryBytes = prev })
	var rows strings.Builder
	rows.WriteString(`<row r="1"><c r="A1" t="inlineStr"><is><t>Email</t></is></c></row>`)
	for i := 0; i < 50; i++ {
		rows.WriteString(`<row><c t="inlineStr"><is><t>someone@example.com</t></is></c></row>`)
	}
	_, err := Parse("big.xlsx", makeXLSX(t, workbookOpts{sheetXML: sheetDoc(rows.String())}))
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

func TestXLSXColumnLimit(t *testing.T) {
	prev := maxColumns
	maxColumns = 3
	t.Cleanup(func() { maxColumns = prev })
	rows := `<row r="1"><c r="A1" t="inlineStr"><is><t>Email</t></is></c></row>` +
		`<row r="2"><c r="A2" t="inlineStr"><is><t>a@example.com</t></is></c><c r="E2"><v>1</v></c></row>`
	_, err := Parse("wide.xlsx", makeXLSX(t, workbookOpts{sheetXML: sheetDoc(rows)}))
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

func TestInvalidXLSXExtension(t *testing.T) {
	_, err := Parse("fake.xlsx", []byte("Email\nx@example.com\n"))
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported", err)
	}
	if !strings.Contains(err.Error(), ".xlsx or .csv") {
		t.Fatalf("error should tell the user how to fix it: %v", err)
	}
}

func TestCSVBOMSemicolonsAndQuotedNewline(t *testing.T) {
	data := append([]byte{0xEF, 0xBB, 0xBF}, []byte("Email;Name;Note\r\n"+
		"a@example.com;\"Lima, Ana\";\"line one\nline two\"\r\n"+
		"\r\n"+
		";;\r\n"+
		" b@example.com ;Bo\r\n")...)
	got := mustParse(t, "list.csv", data)
	if got.SheetName != "" {
		t.Fatalf("sheet name = %q, want empty", got.SheetName)
	}
	assertTable(t, got, []string{"Email", "Name", "Note"}, [][]string{
		{"a@example.com", "Lima, Ana", "line one\nline two"},
		{"b@example.com", "Bo", ""},
	})
}

func TestCSVCommaPreferredAndWideRow(t *testing.T) {
	got := mustParse(t, "c.txt", []byte("\n\nEmail,Name\na@example.com,A,extra\n"))
	assertTable(t, got, []string{"Email", "Name", "Column 3"}, [][]string{{"a@example.com", "A", "extra"}})
}

func TestTSV(t *testing.T) {
	got := mustParse(t, "list.tsv", []byte("Email\tName, Full\na@example.com\tAna, L\n"))
	assertTable(t, got, []string{"Email", "Name, Full"}, [][]string{{"a@example.com", "Ana, L"}})
}

func TestCSVTabAutoDetect(t *testing.T) {
	got := mustParse(t, "export.txt", []byte("Email\tName\na@example.com\tA\n"))
	assertTable(t, got, []string{"Email", "Name"}, [][]string{{"a@example.com", "A"}})
}

func TestCSVLatin1AndWindows1252(t *testing.T) {
	data := []byte("Name,City,Quote\nJos\xe9,M\xfcnchen,\x93Hi\x94\n")
	got := mustParse(t, "latin.csv", data)
	assertTable(t, got, []string{"Name", "City", "Quote"}, [][]string{{"José", "München", "“Hi”"}})
}

func TestCSVUTF16LE(t *testing.T) {
	text := "Email\tName\na@example.com\tÉmile\n"
	data := []byte{0xFF, 0xFE}
	for _, r := range text {
		data = append(data, byte(r), byte(r>>8))
	}
	got := mustParse(t, "unicode.txt", data)
	assertTable(t, got, []string{"Email", "Name"}, [][]string{{"a@example.com", "Émile"}})
}

func TestLegacyXLSRejected(t *testing.T) {
	ole := append([]byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}, make([]byte, 64)...)
	for _, name := range []string{"old.xls", "renamed.xlsx", "weird.csv"} {
		_, err := Parse(name, ole)
		if !errors.Is(err, ErrUnsupported) {
			t.Fatalf("%s: err = %v, want ErrUnsupported", name, err)
		}
	}
	if _, err := Parse("doc.pdf", []byte("%PDF-1.7")); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("pdf: err = %v, want ErrUnsupported", err)
	}
	if _, err := Parse("legacy.xls", []byte("Email\n")); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("xls extension: err = %v, want ErrUnsupported", err)
	}
}

func TestEmptyInputs(t *testing.T) {
	cases := map[string][]byte{
		"empty.csv":       nil,
		"blank.csv":       []byte("  \n\r\n "),
		"header-only.csv": []byte("Email,Name\n"),
		"commas.csv":      []byte(",,\n,,\n"),
	}
	for name, data := range cases {
		if _, err := Parse(name, data); !errors.Is(err, ErrEmpty) {
			t.Fatalf("%s: err = %v, want ErrEmpty", name, err)
		}
	}
}

func TestRowLimit(t *testing.T) {
	prev := maxRows
	maxRows = 3
	t.Cleanup(func() { maxRows = prev })
	if _, err := Parse("ok.csv", []byte("Email\na\nb\nc\n")); err != nil {
		t.Fatalf("3 rows should fit: %v", err)
	}
	_, err := Parse("big.csv", []byte("Email\na\nb\nc\nd\n"))
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

func TestColumnLimitCSV(t *testing.T) {
	prev := maxColumns
	maxColumns = 3
	t.Cleanup(func() { maxColumns = prev })
	_, err := Parse("wide.csv", []byte("a,b,c,d\n1,2,3,4\n"))
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

func TestColumnIndex(t *testing.T) {
	cases := map[string]int{"A1": 0, "B7": 1, "Z9": 25, "AA1": 26, "az3": 51, "XFD1048576": 16383}
	for ref, want := range cases {
		got, ok := columnIndex(ref)
		if !ok || got != want {
			t.Fatalf("columnIndex(%q) = %d,%v want %d", ref, got, ok, want)
		}
	}
	for _, bad := range []string{"", "12", "ABCD1"} {
		if _, ok := columnIndex(bad); ok {
			t.Fatalf("columnIndex(%q) should fail", bad)
		}
	}
}

func TestIsDateFormatCode(t *testing.T) {
	dates := []string{"dd/mm/yyyy", "yyyy-mm-dd hh:mm", "[$-409]d-mmm-yy", "mmm yyyy", "mmmm"}
	notDates := []string{"General", "0.00", "#,##0", "h:mm", "mm:ss", `"day" 0.00`, `[Red]0.00`, `0.00\d`, "[h]:mm:ss"}
	for _, code := range dates {
		if !isDateFormatCode(code) {
			t.Fatalf("%q should be a date format", code)
		}
	}
	for _, code := range notDates {
		if isDateFormatCode(code) {
			t.Fatalf("%q should not be a date format", code)
		}
	}
}
