package web

import (
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/merge"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/sheet"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/store"
)

func (s *Server) handleImportPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "import", "Import clients", "import", nil)
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	file, header, err := r.FormFile("file")
	if err != nil {
		s.redirect(w, r, "/import", "error", "Choose an .xlsx or .csv file to upload.")
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxUploadBytes+1))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if len(data) > maxUploadBytes {
		s.redirect(w, r, "/import", "error", "That file is larger than 20 MB.")
		return
	}
	name := filepath.Base(header.Filename)
	table, err := sheet.Parse(name, data)
	if err != nil {
		if errors.Is(err, sheet.ErrUnsupported) || errors.Is(err, sheet.ErrEmpty) || errors.Is(err, sheet.ErrTooLarge) {
			s.redirect(w, r, "/import", "error", err.Error())
			return
		}
		s.redirect(w, r, "/import", "error", "That file couldn't be read. Save it as .xlsx or .csv and try again.")
		s.log.Warn("spreadsheet parse failed", "error", err)
		return
	}
	id, err := s.store.CreateImport(r.Context(), name, table.SheetName, table.Headers, table.Rows, sessionFrom(r).User.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/import/"+id, http.StatusSeeOther)
}

type mappingColumn struct {
	Index   int
	Header  string
	Samples []string
	Filled  int
	Suggest string // suggested new placeholder key
}

type mappingRow struct {
	Key      string
	Label    string
	IsSystem bool
	Selected int // column index, -1 = not mapped
}

type importResult struct {
	ListName    string            `json:"list_name"`
	ListID      string            `json:"list_id"`
	Added       int               `json:"added"`
	Updated     int               `json:"updated"`
	Unchanged   int               `json:"unchanged"`
	Invalid     int               `json:"invalid"`
	DuplicateIn int               `json:"duplicates_in_file"`
	Created     []string          `json:"created_placeholders"`
	Problems    []importProblem   `json:"problems"`
	Mapping     map[string]string `json:"mapping"`
}

type importProblem struct {
	Row    int    `json:"row"`
	Value  string `json:"value"`
	Reason string `json:"reason"`
}

func (s *Server) handleMappingPage(w http.ResponseWriter, r *http.Request) {
	imp, err := s.store.GetImport(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if imp.Status == "completed" {
		var result importResult
		_ = jsonUnmarshal(imp.Result, &result)
		s.render(w, r, "import_result", "Import complete", "import", map[string]any{"Import": imp, "Result": result})
		return
	}
	s.renderMapping(w, r, imp, nil)
}

func (s *Server) renderMapping(w http.ResponseWriter, r *http.Request, imp store.Import, problems []string) {
	placeholders, err := s.store.ListPlaceholders(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	lists, err := s.store.ListLists(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	columns := make([]mappingColumn, len(imp.Headers))
	for i, h := range imp.Headers {
		columns[i] = mappingColumn{Index: i, Header: h, Suggest: merge.Slug(h)}
		for _, row := range imp.Rows {
			if i < len(row) && strings.TrimSpace(row[i]) != "" {
				columns[i].Filled++
				if len(columns[i].Samples) < 3 {
					columns[i].Samples = append(columns[i].Samples, row[i])
				}
			}
		}
	}
	guesses := GuessMapping(imp.Headers, imp.Rows, placeholders)
	used := map[int]bool{}
	rows := make([]mappingRow, 0, len(placeholders))
	for _, p := range placeholders {
		selected, ok := guesses[p.Key]
		if !ok {
			selected = -1
		} else {
			used[selected] = true
		}
		rows = append(rows, mappingRow{Key: p.Key, Label: p.Label, IsSystem: p.IsSystem, Selected: selected})
	}
	var unmapped []mappingColumn
	for _, c := range columns {
		if !used[c.Index] && c.Filled > 0 {
			unmapped = append(unmapped, c)
		}
	}
	preview := imp.Rows
	if len(preview) > 5 {
		preview = preview[:5]
	}
	defaultList := strings.TrimSuffix(imp.Filename, filepath.Ext(imp.Filename))
	s.render(w, r, "import_map", "Map columns", "import", map[string]any{
		"Import": imp, "Columns": columns, "Rows": rows, "Unmapped": unmapped, "Preview": preview,
		"Lists": lists, "DefaultList": defaultList, "Problems": problems,
	})
}

// GuessMapping suggests a column for each placeholder by header name, falling
// back to the column that looks most like email addresses for the email key.
func GuessMapping(headers []string, rows [][]string, placeholders []store.Placeholder) map[string]int {
	out := map[string]int{}
	taken := map[int]bool{}
	norm := func(s string) string { return strings.ReplaceAll(merge.Slug(s), "_", "") }
	aliases := map[string][]string{
		"email":      {"email", "emailaddress", "mail", "emailid", "e_mail", "contactemail", "workemail"},
		"first_name": {"firstname", "first", "fname", "givenname", "name", "contactname", "fullname"},
		"last_name":  {"lastname", "last", "lname", "surname", "familyname"},
		"company":    {"company", "companyname", "organisation", "organization", "business", "businessname", "account"},
	}
	for _, p := range placeholders {
		candidates := append([]string{norm(p.Key), norm(p.Label)}, aliases[p.Key]...)
		best := -1
		for rank, want := range candidates {
			for i, h := range headers {
				if !taken[i] && norm(h) == strings.ReplaceAll(want, "_", "") {
					best = i
					break
				}
			}
			if best >= 0 {
				_ = rank
				break
			}
		}
		if best >= 0 {
			out[p.Key] = best
			taken[best] = true
		}
	}
	if _, ok := out[merge.EmailKey]; !ok {
		bestCol, bestCount := -1, 0
		for i := range headers {
			if taken[i] {
				continue
			}
			count := 0
			for n, row := range rows {
				if n >= 200 {
					break
				}
				if i < len(row) && strings.Contains(row[i], "@") {
					if _, err := normalizeEmail(row[i]); err == nil {
						count++
					}
				}
			}
			if count > bestCount {
				bestCol, bestCount = i, count
			}
		}
		if bestCol >= 0 {
			out[merge.EmailKey] = bestCol
		}
	}
	return out
}

func (s *Server) handleApplyMapping(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	imp, err := s.store.GetImport(ctx, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if imp.Status == "completed" {
		http.Redirect(w, r, "/import/"+imp.ID, http.StatusSeeOther)
		return
	}
	placeholders, err := s.store.ListPlaceholders(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	existing := map[string]bool{}
	for _, p := range placeholders {
		existing[p.Key] = true
	}
	column := func(field string) int {
		v := strings.TrimSpace(r.FormValue(field))
		if v == "" {
			return -1
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n >= len(imp.Headers) {
			return -1
		}
		return n
	}

	var problems []string
	mapping := map[string]int{}
	for _, p := range placeholders {
		if col := column("map_" + p.Key); col >= 0 {
			mapping[p.Key] = col
		}
	}
	emailCol, ok := mapping[merge.EmailKey]
	if !ok {
		problems = append(problems, "Choose the column that holds the email address.")
	}
	// New placeholders created from unmapped columns.
	type newPlaceholder struct {
		key, label string
		col        int
	}
	var creates []newPlaceholder
	for i, header := range imp.Headers {
		if r.FormValue("new_"+strconv.Itoa(i)) == "" {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(r.FormValue("newkey_" + strconv.Itoa(i))))
		if !merge.ValidKey(key) {
			problems = append(problems, "“"+header+"”: placeholder keys use lowercase letters, numbers and underscores and start with a letter.")
			continue
		}
		if prev, mapped := mapping[key]; mapped && prev != i {
			problems = append(problems, "{{"+key+"}} is already mapped to another column.")
			continue
		}
		mapping[key] = i
		if !existing[key] {
			creates = append(creates, newPlaceholder{key: key, label: header, col: i})
		}
	}

	listID := ""
	listName := ""
	switch r.FormValue("list_mode") {
	case "new":
		listName = strings.TrimSpace(r.FormValue("new_list_name"))
		if listName == "" || len(listName) > 120 {
			problems = append(problems, "Name the new list (1–120 characters).")
		}
	default:
		listID = r.FormValue("list_id")
		l, err := s.store.GetList(ctx, listID)
		if err != nil {
			problems = append(problems, "Choose a list to import into.")
		} else {
			listName = l.Name
		}
	}
	if len(problems) > 0 {
		w.WriteHeader(http.StatusUnprocessableEntity)
		s.renderMapping(w, r, imp, problems)
		return
	}

	for _, c := range creates {
		label := c.label
		if len(label) > 120 {
			label = label[:120]
		}
		if err := s.store.CreatePlaceholder(ctx, c.key, label, ""); err != nil && !errors.Is(err, store.ErrDuplicate) {
			s.serverError(w, r, err)
			return
		}
	}
	if listID == "" {
		if listID, err = s.store.EnsureList(ctx, listName); err != nil {
			s.serverError(w, r, err)
			return
		}
	}

	result := importResult{ListName: listName, ListID: listID, Mapping: map[string]string{}}
	for _, c := range creates {
		result.Created = append(result.Created, c.key)
	}
	for key, col := range mapping {
		result.Mapping[key] = imp.Headers[col]
	}
	seen := map[string]bool{}
	var inputs []store.ClientInput
	for n, row := range imp.Rows {
		rowNumber := n + 2 // header is row 1
		raw := cell(row, emailCol)
		email, err := normalizeEmail(raw)
		if err != nil {
			result.Invalid++
			if len(result.Problems) < 50 {
				reason := "invalid email"
				if strings.TrimSpace(raw) == "" {
					reason = "no email"
				}
				result.Problems = append(result.Problems, importProblem{Row: rowNumber, Value: truncateRunes(raw, 80), Reason: reason})
			}
			continue
		}
		if seen[email] {
			result.DuplicateIn++
			continue
		}
		seen[email] = true
		fields := map[string]string{}
		for key, col := range mapping {
			if key == merge.EmailKey {
				continue
			}
			if v := strings.TrimSpace(cell(row, col)); v != "" {
				fields[key] = truncateRunes(v, 2000)
			}
		}
		inputs = append(inputs, store.ClientInput{Email: email, Fields: fields})
	}
	upsert, err := s.store.UpsertClients(ctx, listID, inputs, r.FormValue("duplicates") != "skip")
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	result.Added, result.Updated, result.Unchanged = upsert.Added, upsert.Updated, upsert.Unchanged
	sort.Strings(result.Created)
	if err := s.store.CompleteImport(ctx, imp.ID, result); err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/import/"+imp.ID, http.StatusSeeOther)
}

func cell(row []string, col int) string {
	if col < 0 || col >= len(row) {
		return ""
	}
	return row[col]
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
