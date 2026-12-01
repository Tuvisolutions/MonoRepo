package sheet

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"math"
	"path"
	"strconv"
	"strings"
	"time"
)

const (
	relTypeOfficeDocument = "/officeDocument"
	relTypeSharedStrings  = "/sharedStrings"
	relTypeStyles         = "/styles"
)

// xlsxArchive tracks the decompression budget across every entry read.
type xlsxArchive struct {
	files      map[string]*zip.File
	totalBytes int64
	exceeded   bool
}

type budgetReader struct {
	r       io.Reader
	archive *xlsxArchive
	entry   int64
}

// Read never hands out bytes from a chunk that crosses a limit, so a parser
// cannot finish successfully on data beyond the budget.
func (br *budgetReader) Read(p []byte) (int, error) {
	if br.archive.exceeded {
		return 0, errBudget
	}
	n, err := br.r.Read(p)
	br.entry += int64(n)
	br.archive.totalBytes += int64(n)
	if br.entry > maxEntryBytes || br.archive.totalBytes > maxTotalBytes {
		br.archive.exceeded = true
		return 0, errBudget
	}
	return n, err
}

var errBudget = withDetail(ErrTooLarge, "the workbook expands beyond the decompression limit")

func (a *xlsxArchive) lookup(name string) *zip.File {
	name = strings.TrimPrefix(path.Clean("/"+name), "/")
	if f, ok := a.files[name]; ok {
		return f
	}
	return a.files[strings.ToLower(name)]
}

// open returns a budgeted reader, or (nil, nil) when the entry is absent.
func (a *xlsxArchive) open(name string) (io.ReadCloser, *budgetReader, error) {
	f := a.lookup(name)
	if f == nil {
		return nil, nil, nil
	}
	rc, err := f.Open()
	if err != nil {
		return nil, nil, withDetail(ErrUnsupported, "the workbook entry %s cannot be read", name)
	}
	return rc, &budgetReader{r: rc, archive: a}, nil
}

// decodeEntry unmarshals a small XML part (workbook, rels, styles).
func (a *xlsxArchive) decodeEntry(name string, dest any) (bool, error) {
	rc, br, err := a.open(name)
	if err != nil || rc == nil {
		return false, err
	}
	defer rc.Close()
	dec := newXMLDecoder(br)
	if err := dec.Decode(dest); err != nil {
		return true, a.xmlError(name, err)
	}
	return true, nil
}

func (a *xlsxArchive) xmlError(name string, err error) error {
	if a.exceeded || errors.Is(err, ErrTooLarge) {
		return withDetail(ErrTooLarge, "the workbook expands beyond the decompression limit")
	}
	return withDetail(ErrUnsupported, "the workbook part %s is malformed", name)
}

func newXMLDecoder(r io.Reader) *xml.Decoder {
	dec := xml.NewDecoder(r)
	// Workbooks are UTF-8 in practice; tolerate other declarations best-effort.
	dec.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	return dec
}

type xRelationships struct {
	Relationships []struct {
		ID     string `xml:"Id,attr"`
		Type   string `xml:"Type,attr"`
		Target string `xml:"Target,attr"`
	} `xml:"Relationship"`
}

type xWorkbook struct {
	WorkbookPr struct {
		Date1904 string `xml:"date1904,attr"`
	} `xml:"workbookPr"`
	Sheets []struct {
		Name  string     `xml:"name,attr"`
		State string     `xml:"state,attr"`
		Attrs []xml.Attr `xml:",any,attr"`
	} `xml:"sheets>sheet"`
}

type xStyles struct {
	NumFmts []struct {
		ID   int    `xml:"numFmtId,attr"`
		Code string `xml:"formatCode,attr"`
	} `xml:"numFmts>numFmt"`
	CellXfs []struct {
		NumFmtID int `xml:"numFmtId,attr"`
	} `xml:"cellXfs>xf"`
}

func resolveTarget(baseDir, target string) string {
	target = strings.TrimSpace(target)
	if strings.HasPrefix(target, "/") {
		return strings.TrimPrefix(path.Clean(target), "/")
	}
	return strings.TrimPrefix(path.Clean(path.Join("/", baseDir, target)), "/")
}

func relsPathFor(part string) string {
	return path.Join(path.Dir(part), "_rels", path.Base(part)+".rels")
}

func parseXLSX(data []byte) (*Table, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, withDetail(ErrUnsupported, "the file is not a valid .xlsx workbook")
	}
	archive := &xlsxArchive{files: make(map[string]*zip.File, len(zr.File))}
	for _, f := range zr.File {
		name := strings.TrimPrefix(path.Clean("/"+f.Name), "/")
		archive.files[name] = f
		if _, exists := archive.files[strings.ToLower(name)]; !exists {
			archive.files[strings.ToLower(name)] = f
		}
	}

	workbookPath := "xl/workbook.xml"
	var rootRels xRelationships
	if found, err := archive.decodeEntry("_rels/.rels", &rootRels); err != nil {
		return nil, err
	} else if found {
		for _, rel := range rootRels.Relationships {
			if strings.HasSuffix(rel.Type, relTypeOfficeDocument) {
				workbookPath = resolveTarget("", rel.Target)
				break
			}
		}
	}

	var workbook xWorkbook
	found, err := archive.decodeEntry(workbookPath, &workbook)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, withDetail(ErrUnsupported, "the file is not a valid .xlsx workbook")
	}
	if len(workbook.Sheets) == 0 {
		return nil, ErrEmpty
	}

	var wbRels xRelationships
	if _, err := archive.decodeEntry(relsPathFor(workbookPath), &wbRels); err != nil {
		return nil, err
	}
	workbookDir := path.Dir(workbookPath)
	relTargets := make(map[string]string, len(wbRels.Relationships))
	sharedPath := path.Join(workbookDir, "sharedStrings.xml")
	stylesPath := path.Join(workbookDir, "styles.xml")
	for _, rel := range wbRels.Relationships {
		target := resolveTarget(workbookDir, rel.Target)
		relTargets[rel.ID] = target
		switch {
		case strings.HasSuffix(rel.Type, relTypeSharedStrings):
			sharedPath = target
		case strings.HasSuffix(rel.Type, relTypeStyles):
			stylesPath = target
		}
	}

	chosen := -1
	for i, s := range workbook.Sheets {
		state := strings.ToLower(strings.TrimSpace(s.State))
		if state != "hidden" && state != "veryhidden" {
			chosen = i
			break
		}
	}
	if chosen < 0 {
		chosen = 0
	}
	sheetMeta := workbook.Sheets[chosen]
	sheetPath := ""
	for _, attr := range sheetMeta.Attrs {
		if attr.Name.Local == "id" && attr.Name.Space != "" {
			sheetPath = relTargets[attr.Value]
			break
		}
	}
	if sheetPath == "" || archive.lookup(sheetPath) == nil {
		fallback := path.Join(workbookDir, "worksheets", "sheet"+strconv.Itoa(chosen+1)+".xml")
		if archive.lookup(fallback) == nil {
			return nil, withDetail(ErrUnsupported, "the workbook sheet %q cannot be found", sheetMeta.Name)
		}
		sheetPath = fallback
	}

	shared, err := readSharedStrings(archive, sharedPath)
	if err != nil {
		return nil, err
	}
	dateStyles, err := readDateStyles(archive, stylesPath)
	if err != nil {
		return nil, err
	}
	date1904 := false
	switch strings.ToLower(strings.TrimSpace(workbook.WorkbookPr.Date1904)) {
	case "1", "true", "on":
		date1904 = true
	}

	c := &collector{sheetName: sheetMeta.Name}
	if err := readSheet(archive, sheetPath, shared, dateStyles, date1904, c); err != nil {
		return nil, err
	}
	return c.table()
}

func readSharedStrings(archive *xlsxArchive, name string) ([]string, error) {
	rc, br, err := archive.open(name)
	if err != nil || rc == nil {
		return nil, err
	}
	defer rc.Close()
	dec := newXMLDecoder(br)
	var (
		out     []string
		current strings.Builder
		inSI    bool
		inT     bool
		rphDep  int
	)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, archive.xmlError(name, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "si":
				inSI = true
				current.Reset()
			case "rPh":
				rphDep++
			case "t":
				inT = inSI
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "si":
				out = append(out, current.String())
				inSI = false
			case "rPh":
				if rphDep > 0 {
					rphDep--
				}
			case "t":
				inT = false
			}
		case xml.CharData:
			if inSI && inT && rphDep == 0 {
				current.Write(t)
			}
		}
	}
	return out, nil
}

func readDateStyles(archive *xlsxArchive, name string) ([]bool, error) {
	var styles xStyles
	found, err := archive.decodeEntry(name, &styles)
	if err != nil || !found {
		return nil, err
	}
	custom := make(map[int]string, len(styles.NumFmts))
	for _, f := range styles.NumFmts {
		custom[f.ID] = f.Code
	}
	out := make([]bool, len(styles.CellXfs))
	for i, xf := range styles.CellXfs {
		if code, ok := custom[xf.NumFmtID]; ok {
			out[i] = isDateFormatCode(code)
		} else {
			out[i] = isBuiltinDateFormat(xf.NumFmtID)
		}
	}
	return out, nil
}

func isBuiltinDateFormat(id int) bool {
	switch {
	case id >= 14 && id <= 22,
		id >= 27 && id <= 36,
		id >= 45 && id <= 47,
		id >= 50 && id <= 58:
		return true
	}
	return false
}

// isDateFormatCode reports whether the first section of a custom number format
// contains day/year tokens (or month tokens without hour/second tokens, which
// would mean minutes), ignoring quoted literals, bracketed sections, and
// escaped characters.
func isDateFormatCode(code string) bool {
	hasD, hasY, hasM, hasH, hasS := false, false, false, false, false
	inQuote, inBracket := false, false
	runes := []rune(strings.ToLower(code))
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case inQuote:
			if r == '"' {
				inQuote = false
			}
			continue
		case inBracket:
			if r == ']' {
				inBracket = false
			}
			continue
		}
		switch r {
		case '"':
			inQuote = true
		case '[':
			inBracket = true
		case '\\', '_', '*':
			i++ // skip the escaped/padding/repeat character
		case ';':
			i = len(runes) // only the first (positive) section matters
		case 'd':
			hasD = true
		case 'y':
			hasY = true
		case 'm':
			hasM = true
		case 'h':
			hasH = true
		case 's':
			hasS = true
		}
	}
	return hasD || hasY || (hasM && !hasH && !hasS)
}

// readSheet streams the worksheet XML into the collector.
func readSheet(archive *xlsxArchive, name string, shared []string, dateStyles []bool, date1904 bool, c *collector) error {
	rc, br, err := archive.open(name)
	if err != nil {
		return err
	}
	if rc == nil {
		return withDetail(ErrUnsupported, "the workbook sheet cannot be found")
	}
	defer rc.Close()
	dec := newXMLDecoder(br)

	var (
		row       []string
		inRow     bool
		colCursor int

		inCell    bool
		cellCol   int
		cellType  string
		cellStyle int
		inV       bool
		inIS      bool
		inT       bool
		rphDepth  int
		vBuf      strings.Builder
		isBuf     strings.Builder
	)

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return archive.xmlError(name, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "row":
				inRow = true
				row = row[:0]
				colCursor = 0
			case "c":
				if !inRow {
					continue
				}
				inCell = true
				cellCol = colCursor
				cellType = ""
				cellStyle = -1
				vBuf.Reset()
				isBuf.Reset()
				for _, attr := range t.Attr {
					switch attr.Name.Local {
					case "r":
						if col, ok := columnIndex(attr.Value); ok {
							cellCol = col
						}
					case "t":
						cellType = attr.Value
					case "s":
						if s, err := strconv.Atoi(attr.Value); err == nil {
							cellStyle = s
						}
					}
				}
			case "v":
				inV = inCell
			case "is":
				inIS = inCell
			case "t":
				inT = inIS
			case "rPh":
				rphDepth++
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "v":
				inV = false
			case "t":
				inT = false
			case "is":
				inIS = false
			case "rPh":
				if rphDepth > 0 {
					rphDepth--
				}
			case "c":
				if !inCell {
					continue
				}
				inCell = false
				value := cellValue(cellType, cellStyle, vBuf.String(), isBuf.String(), shared, dateStyles, date1904)
				colCursor = cellCol + 1
				if strings.TrimSpace(value) == "" {
					continue
				}
				if cellCol >= maxColumns {
					return withDetail(ErrTooLarge, "more than %d columns", maxColumns)
				}
				for len(row) <= cellCol {
					row = append(row, "")
				}
				row[cellCol] = value
			case "row":
				if !inRow {
					continue
				}
				inRow = false
				if err := c.add(row); err != nil {
					return err
				}
			case "sheetData":
				return nil
			}
		case xml.CharData:
			if inV {
				vBuf.Write(t)
			} else if inIS && inT && rphDepth == 0 {
				isBuf.Write(t)
			}
		}
	}
	return nil
}

// columnIndex converts a cell reference such as "B7" to a zero-based column.
func columnIndex(ref string) (int, bool) {
	col := 0
	letters := 0
	for _, r := range ref {
		switch {
		case r >= 'A' && r <= 'Z':
			col = col*26 + int(r-'A'+1)
		case r >= 'a' && r <= 'z':
			col = col*26 + int(r-'a'+1)
		default:
			if letters == 0 {
				return 0, false
			}
			return col - 1, true
		}
		letters++
		if letters > 3 {
			return 0, false
		}
	}
	if letters == 0 {
		return 0, false
	}
	return col - 1, true
}

func cellValue(cellType string, style int, v, inline string, shared []string, dateStyles []bool, date1904 bool) string {
	switch cellType {
	case "s":
		idx, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || idx < 0 || idx >= len(shared) {
			return ""
		}
		return shared[idx]
	case "inlineStr":
		return inline
	case "str":
		return v
	case "b":
		if strings.TrimSpace(v) == "1" || strings.EqualFold(strings.TrimSpace(v), "true") {
			return "TRUE"
		}
		return "FALSE"
	case "e":
		return ""
	case "d":
		return formatISODate(strings.TrimSpace(v))
	}
	raw := strings.TrimSpace(v)
	if raw == "" {
		return ""
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return raw
	}
	if style >= 0 && style < len(dateStyles) && dateStyles[style] {
		if formatted, ok := excelSerialToString(f, date1904); ok {
			return formatted
		}
	}
	return formatNumber(f)
}

func formatNumber(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return strconv.FormatFloat(f, 'f', 0, 64)
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

var (
	excelEpoch1900 = time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)
	excelEpoch1904 = time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC)
)

// excelSerialToString converts an Excel date serial. Pure time values (serial
// below 1 in the 1900 system) are formatted as "15:04".
func excelSerialToString(serial float64, date1904 bool) (string, bool) {
	if serial < 0 || serial > 2958465 { // beyond 9999-12-31
		return "", false
	}
	days := math.Floor(serial)
	seconds := math.Round((serial - days) * 86400)
	if seconds >= 86400 {
		days++
		seconds = 0
	}
	var base time.Time
	if date1904 {
		base = excelEpoch1904
	} else {
		if days == 0 {
			if seconds == 0 {
				return "", false
			}
			return time.Time{}.Add(time.Duration(seconds) * time.Second).Format("15:04"), true
		}
		base = excelEpoch1900
		if days < 61 {
			// Excel treats 1900 as a leap year; serials before 1900-03-01 are off by one.
			days++
		}
	}
	t := base.AddDate(0, 0, int(days)).Add(time.Duration(seconds) * time.Second)
	if seconds != 0 {
		return t.Format("2006-01-02 15:04"), true
	}
	return t.Format("2006-01-02"), true
}

func formatISODate(raw string) string {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			if t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 {
				return t.Format("2006-01-02")
			}
			return t.Format("2006-01-02 15:04")
		}
	}
	return raw
}
