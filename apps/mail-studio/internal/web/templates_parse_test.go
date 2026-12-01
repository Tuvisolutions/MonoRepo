package web

import "testing"

// TestTemplatesParse guards against template syntax errors and missing funcs.
func TestTemplatesParse(t *testing.T) {
	s := &Server{}
	if err := s.parseTemplates(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"login", "dashboard", "placeholders", "templates", "template_form", "clients",
		"client_form", "lists", "optouts", "import", "import_map", "import_result", "accounts", "account_form",
		"campaigns", "campaign_form", "campaign", "inbox", "message", "settings", "notfound"} {
		if _, ok := s.pages[name]; !ok {
			t.Errorf("missing page %q", name)
		}
	}
}
