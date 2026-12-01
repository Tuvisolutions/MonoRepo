package sheet

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

var (
	utf8BOM    = []byte{0xEF, 0xBB, 0xBF}
	utf16LEBOM = []byte{0xFF, 0xFE}
	utf16BEBOM = []byte{0xFE, 0xFF}
)

// windows1252 maps bytes 0x80-0x9F; other bytes map to the same Latin-1 code point.
var windows1252 = [32]rune{
	'€', '\u0081', '‚', 'ƒ', '„', '…', '†', '‡', 'ˆ', '‰', 'Š', '‹', 'Œ', '\u008D', 'Ž', '\u008F',
	'\u0090', '‘', '’', '“', '”', '•', '–', '—', '˜', '™', 'š', '›', 'œ', '\u009D', 'ž', 'Ÿ',
}

// parseDelimited reads CSV/TSV text. A zero delimiter means auto-detect.
func parseDelimited(data []byte, delimiter rune) (*Table, error) {
	text := decodeText(data)
	if strings.TrimSpace(text) == "" {
		return nil, ErrEmpty
	}
	if delimiter == 0 {
		delimiter = detectDelimiter(text)
	}
	reader := csv.NewReader(strings.NewReader(text))
	reader.Comma = delimiter
	reader.LazyQuotes = true
	reader.FieldsPerRecord = -1
	c := &collector{}
	for {
		record, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var parseErr *csv.ParseError
			if errors.As(err, &parseErr) {
				return nil, fmt.Errorf("could not read line %d of the file: %v", parseErr.Line, parseErr.Err)
			}
			return nil, fmt.Errorf("could not read the file: %w", err)
		}
		if err := c.add(record); err != nil {
			return nil, err
		}
	}
	return c.table()
}

// decodeText returns UTF-8 text, handling BOMs, UTF-16 exports, and legacy
// Windows-1252/Latin-1 files.
func decodeText(data []byte) string {
	switch {
	case bytes.HasPrefix(data, utf8BOM):
		data = data[len(utf8BOM):]
	case bytes.HasPrefix(data, utf16LEBOM):
		return decodeUTF16(data[2:], false)
	case bytes.HasPrefix(data, utf16BEBOM):
		return decodeUTF16(data[2:], true)
	}
	if utf8.Valid(data) {
		return string(data)
	}
	var b strings.Builder
	b.Grow(len(data) + len(data)/4)
	for _, c := range data {
		switch {
		case c < 0x80:
			b.WriteByte(c)
		case c < 0xA0:
			b.WriteRune(windows1252[c-0x80])
		default:
			b.WriteRune(rune(c))
		}
	}
	return b.String()
}

func decodeUTF16(data []byte, bigEndian bool) string {
	units := make([]uint16, 0, len(data)/2)
	for i := 0; i+1 < len(data); i += 2 {
		if bigEndian {
			units = append(units, uint16(data[i])<<8|uint16(data[i+1]))
		} else {
			units = append(units, uint16(data[i+1])<<8|uint16(data[i]))
		}
	}
	return string(utf16.Decode(units))
}

// detectDelimiter counts candidate delimiters outside quotes on the first
// non-empty line. Ties prefer comma, then semicolon, then tab.
func detectDelimiter(text string) rune {
	candidates := []rune{',', ';', '\t'}
	counts := map[rune]int{}
	inQuotes := false
	lineHasContent := false
	for _, r := range text {
		if r == '"' {
			inQuotes = !inQuotes
			lineHasContent = true
			continue
		}
		if inQuotes {
			continue
		}
		if r == '\n' || r == '\r' {
			if lineHasContent {
				break
			}
			continue
		}
		if r == ',' || r == ';' || r == '\t' {
			counts[r]++
			lineHasContent = true
			continue
		}
		if r != ' ' {
			lineHasContent = true
		}
	}
	best := ','
	bestCount := 0
	for _, candidate := range candidates {
		if counts[candidate] > bestCount {
			best = candidate
			bestCount = counts[candidate]
		}
	}
	return best
}
