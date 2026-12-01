// Package sheet converts uploaded spreadsheets (.xlsx or delimited text) into a
// simple header + rows table. It uses only the standard library so that no
// third-party spreadsheet dependency enters the supply chain.
package sheet

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// Table is the normalized content of the first visible sheet (XLSX) or the
// whole file (delimited text).
type Table struct {
	SheetName string     // "" for CSV
	Headers   []string   // unique, non-empty column names from the first non-empty row
	Rows      [][]string // data rows; each row has exactly len(Headers) cells
}

const (
	MaxRows    = 50000
	MaxColumns = 200
)

var (
	// ErrUnsupported reports a file that is not .xlsx or delimited text.
	ErrUnsupported = errors.New("unsupported file format; save the spreadsheet as .xlsx or .csv and upload it again")
	// ErrEmpty reports a file without a header row or without data rows.
	ErrEmpty = errors.New("the file has no header row or no data rows")
	// ErrTooLarge reports a file beyond the row, column, or decompression limits.
	ErrTooLarge = errors.New("the file is too large; the limit is 50,000 rows and 200 columns")
)

// Limits are variables so tests can lower them.
var (
	maxRows       = MaxRows
	maxColumns    = MaxColumns
	maxEntryBytes = int64(100 << 20)
	maxTotalBytes = int64(200 << 20)
)

var (
	zipMagic = []byte("PK\x03\x04")
	oleMagic = []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}
)

// detailError keeps errors.Is(err, base) working while adding context.
type detailError struct {
	base   error
	detail string
}

func (e *detailError) Error() string { return e.detail + ": " + e.base.Error() }
func (e *detailError) Unwrap() error { return e.base }

func withDetail(base error, format string, args ...any) error {
	return &detailError{base: base, detail: fmt.Sprintf(format, args...)}
}

// Parse reads an uploaded spreadsheet. The format is chosen by content
// sniffing first (ZIP => XLSX, OLE => legacy .xls) and then by extension.
func Parse(filename string, data []byte) (*Table, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, ErrEmpty
	}
	if bytes.HasPrefix(data, oleMagic) {
		return nil, withDetail(ErrUnsupported, "legacy .xls workbooks cannot be read")
	}
	if bytes.HasPrefix(data, zipMagic) {
		return parseXLSX(data)
	}
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(filename)))
	switch ext {
	case ".xlsx", ".xlsm":
		return nil, withDetail(ErrUnsupported, "the file is not a valid .xlsx workbook")
	case ".csv", ".txt":
		return parseDelimited(data, 0)
	case ".tsv":
		return parseDelimited(data, '\t')
	case ".xls":
		return nil, withDetail(ErrUnsupported, "legacy .xls workbooks cannot be read")
	default:
		if ext == "" {
			return nil, withDetail(ErrUnsupported, "the file has no extension")
		}
		return nil, withDetail(ErrUnsupported, "%s files cannot be read", ext)
	}
}

// collector accumulates raw rows and applies the shared header/row rules.
type collector struct {
	sheetName string
	headers   []string
	rows      [][]string
}

func (c *collector) add(cells []string) error {
	row := make([]string, len(cells))
	for i, cell := range cells {
		row[i] = strings.TrimSpace(cell)
	}
	n := len(row)
	for n > 0 && row[n-1] == "" {
		n--
	}
	row = row[:n]
	if n == 0 {
		return nil
	}
	if n > maxColumns {
		return withDetail(ErrTooLarge, "more than %d columns", maxColumns)
	}
	if c.headers == nil {
		c.headers = row
		return nil
	}
	if len(c.rows) >= maxRows {
		return withDetail(ErrTooLarge, "more than %d data rows", maxRows)
	}
	c.rows = append(c.rows, row)
	return nil
}

func (c *collector) table() (*Table, error) {
	if c.headers == nil || len(c.rows) == 0 {
		return nil, ErrEmpty
	}
	width := len(c.headers)
	for _, row := range c.rows {
		if len(row) > width {
			width = len(row)
		}
	}
	if width > maxColumns {
		return nil, withDetail(ErrTooLarge, "more than %d columns", maxColumns)
	}
	headers := uniqueHeaders(c.headers, width)
	rows := make([][]string, len(c.rows))
	for i, row := range c.rows {
		padded := make([]string, width)
		copy(padded, row)
		rows[i] = padded
	}
	return &Table{SheetName: c.sheetName, Headers: headers, Rows: rows}, nil
}

// uniqueHeaders names empty headers "Column N" and suffixes duplicates
// (compared case-insensitively) with " (2)", " (3)", ...
func uniqueHeaders(raw []string, width int) []string {
	base := make([]string, width)
	for i := 0; i < width; i++ {
		name := ""
		if i < len(raw) {
			name = strings.TrimSpace(raw[i])
		}
		if name == "" {
			name = fmt.Sprintf("Column %d", i+1)
		}
		base[i] = name
	}
	used := make(map[string]bool, width)
	out := make([]string, width)
	for i, name := range base {
		candidate := name
		for k := 2; used[strings.ToLower(candidate)]; k++ {
			candidate = fmt.Sprintf("%s (%d)", name, k)
		}
		used[strings.ToLower(candidate)] = true
		out[i] = candidate
	}
	return out
}
