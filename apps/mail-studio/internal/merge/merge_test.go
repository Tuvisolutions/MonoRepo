package merge

import (
	"reflect"
	"testing"
)

func TestRender(t *testing.T) {
	defs := map[string]Placeholder{
		"first_name": {Key: "first_name", Fallback: "there"},
		"company":    {Key: "company"},
		"city":       {Key: "city"},
	}
	tests := []struct {
		name        string
		tpl         string
		values      map[string]string
		opts        Options
		want        string
		wantMissing []string
	}{
		{"value", "Hi {{first_name}}", map[string]string{"first_name": "Ana"}, Options{}, "Hi Ana", nil},
		{"case and spaces", "Hi {{ First_Name }}", map[string]string{"first_name": "Ana"}, Options{}, "Hi Ana", nil},
		{"definition fallback", "Hi {{first_name}}", nil, Options{}, "Hi there", nil},
		{"inline fallback beats definition", "Hi {{first_name | friend}}", nil, Options{}, "Hi friend", nil},
		{"whitespace value uses fallback", "At {{company|your team}}", map[string]string{"company": "  "}, Options{}, "At your team", nil},
		{"missing reported", "In {{city}} at {{company}}", nil, Options{}, "In  at ", []string{"city", "company"}},
		{"html escaped", "<b>{{company}}</b>", map[string]string{"company": `<script>"x"</script>`}, Options{EscapeHTML: true},
			"<b>&lt;script&gt;&#34;x&#34;&lt;/script&gt;</b>", nil},
		{"single line subject", "Re: {{company}}\r\nBcc: x", map[string]string{"company": "A\nB"}, Options{SingleLine: true}, "Re: A B Bcc: x", nil},
		{"not a token", "Use {{ 9x }} and {single}", nil, Options{}, "Use {{ 9x }} and {single}", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, missing := Render(tt.tpl, tt.values, defs, tt.opts)
			if got != tt.want {
				t.Errorf("Render = %q, want %q", got, tt.want)
			}
			if len(missing) == 0 {
				missing = nil
			}
			if !reflect.DeepEqual(missing, tt.wantMissing) {
				t.Errorf("missing = %v, want %v", missing, tt.wantMissing)
			}
		})
	}
}

func TestKeysAndUnknown(t *testing.T) {
	defs := map[string]Placeholder{"first_name": {}}
	if got := Keys("{{First_Name}} {{email}}", "{{first_name|x}} {{zip}}"); !reflect.DeepEqual(got, []string{"first_name", "email", "zip"}) {
		t.Fatalf("Keys = %v", got)
	}
	if got := Unknown(defs, "{{first_name}} {{email}} {{zip}}"); !reflect.DeepEqual(got, []string{"zip"}) {
		t.Fatalf("Unknown = %v", got)
	}
}

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{
		"First Name":       "first_name",
		"  E-mail Address": "e_mail_address",
		"2024 Revenue ($)": "f_2024_revenue",
		"Café":             "caf",
		"***":              "",
	} {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
		if want != "" && !ValidKey(Slug(in)) {
			t.Errorf("Slug(%q) produced invalid key", in)
		}
	}
}

func TestHTMLToText(t *testing.T) {
	got := HTMLToText("<p>Hi <b>Ana</b>,</p><p>Line&nbsp;two<br>three</p><style>p{}</style>")
	want := "Hi Ana,\nLine two\nthree"
	if got != want {
		t.Fatalf("HTMLToText = %q, want %q", got, want)
	}
}
