package plugin

import "testing"

func TestCodeBlocksAndTextareaDefaultsKeepAngleBrackets(t *testing.T) {
	edit := ActionSpec{ID: "edit", Label: "Edit", Operator: true, Fields: []Field{
		{Key: "path", Label: "File", Type: Text, Required: true, Hidden: true},
		{Key: "content", Label: "Content", Type: Textarea, Required: true},
	}}
	m := Manifest{ID: "files", Name: "Files", Actions: []ActionSpec{edit}}
	if err := validateManifest(m); err != nil {
		t.Fatal(err)
	}
	offer := edit
	offer.Values = map[string]any{"path": "SKILL.md"}
	offer.Fields = append([]Field(nil), edit.Fields...)
	offer.Fields[1].Default = "Use <this> -> that."
	ok := View{Title: "SKILL.md", Actions: []ActionSpec{offer}, Blocks: []Block{{Type: "code", Title: "SKILL.md", Text: "a <b> c"}}}
	if _, err := ValidateView(ok, m); err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]View{
		"html outside code":     {Blocks: []Block{{Type: "code", Title: "<b>", Text: "x"}}},
		"text on a list":        {Blocks: []Block{{Type: "list", Text: "x"}}},
		"tone on code":          {Blocks: []Block{{Type: "code", Tone: "warn", Text: "x"}}},
		"hidden without preset": {Actions: []ActionSpec{edit}},
		"textarea preset": {Actions: []ActionSpec{func() ActionSpec {
			a := offer
			a.Values = map[string]any{"path": "SKILL.md", "content": "x"}
			return a
		}()}},
		"submit with html": {Actions: []ActionSpec{func() ActionSpec { a := offer; a.Submit = "<b>"; return a }()}},
	} {
		if _, err := ValidateView(v, m); err == nil {
			t.Error(name, "accepted")
		}
	}
	for name, fields := range map[string][]Field{
		"textarea setting": {{Key: "notes", Label: "Notes", Type: Textarea}},
		"hidden setting":   {{Key: "notes", Label: "Notes", Type: Text, Hidden: true}},
	} {
		if validateManifest(Manifest{ID: "files", Name: "Files", Settings: fields}) == nil {
			t.Error(name, "accepted")
		}
	}
}
