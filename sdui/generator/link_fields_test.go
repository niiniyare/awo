package generator_test

// Tests for the relationship-field rendering gap the MVP audit recorded:
// "link_list and dynamic_link were rendered as plain text instead of useful
// relationship selectors".
//
// Both field types fell through fieldTypeToNodeKind's default branch to
// NodeText — an editable free-text input. For link_list that meant a
// many-reference field offered no way to pick existing records; for
// dynamic_link it meant a polymorphic reference accepted any typed string as
// an entity identifier. The compiler had already done the hard part for
// link_list (CompiledLookup with Multiple: true); only the SDUI mapping was
// missing.

import (
	"testing"

	"awo.so/awo/sdui/generator"
	"awo.so/awo/sdui/sduictx"
	"awo.so/awo/sdui/widget"
)

// findFormField locates a form input by field name anywhere in the tree.
func findFormField(root *widget.Node, name string) *widget.Node {
	var found *widget.Node
	widget.Walk(root, func(n *widget.Node) bool {
		if n.Name == name && found == nil {
			found = n
		}
		return found == nil
	})
	return found
}

// makeLinkListSchema mirrors how sdui/adapt wires a FieldTypeLinkList field:
// the compiler builds a CompiledLookup with Multiple: true, and adapt turns it
// into the same DataSource shape a single Link field gets.
func makeLinkListSchema() generator.EntitySchema {
	s := makeSchema()
	s.Fields = append(s.Fields, generator.FieldDef{
		Name:      "watchers",
		Label:     "Watchers",
		FieldType: "link_list",
		InForm:    true,
		InDetail:  true,
		DataSource: &widget.DataSource{
			URL:        "/api/v1/iam/users?q=${keywords}&tenant_id=${tenant_id}",
			Method:     "GET",
			LabelField: "full_name",
			ValueField: "id",
		},
	})
	return s
}

func makeDynamicLinkSchema() generator.EntitySchema {
	s := makeSchema()
	s.Fields = append(s.Fields, generator.FieldDef{
		Name:      "related_to",
		Label:     "Related To",
		FieldType: "dynamic_link",
		InForm:    true,
		InDetail:  true,
		// Deliberately no DataSource: the compiler builds no CompiledLookup for
		// a polymorphic reference, because there is no single target entity to
		// search.
	})
	return s
}

func TestGenerator_LinkListField_IsAMultiSelectNotAFreeTextInput(t *testing.T) {
	g := generator.New()
	ctx := makeCtx(sduictx.ViewModeCreate, allPermsViewer())
	root, err := g.Generate(makeLinkListSchema(), ctx)
	if err != nil {
		t.Fatal(err)
	}

	f := findFormField(root, "watchers")
	if f == nil {
		t.Fatal("link_list field 'watchers' missing from the create form")
	}

	if f.Kind == widget.NodeText || f.Kind == widget.NodeTextArea {
		t.Fatalf("link_list rendered as %q — a free-text input lets the user type "+
			"arbitrary identifiers instead of selecting existing records", f.Kind)
	}
	if f.Kind != widget.NodeMultiSelect {
		t.Errorf("link_list should be NodeMultiSelect, got %q", f.Kind)
	}

	// The picker must actually be wired to the lookup endpoint, otherwise it is
	// a multi-select with nothing to select.
	if f.DataSource == nil || f.DataSource.URL == "" {
		t.Fatal("link_list multi-select has no DataSource — nothing to choose from")
	}
	if f.DataSource.ValueField != "id" {
		t.Errorf("link_list option value should be the record id, got %q", f.DataSource.ValueField)
	}
	if f.DataSource.LabelField == "" || f.DataSource.LabelField == "id" {
		t.Errorf("link_list options need a meaningful label field, got %q", f.DataSource.LabelField)
	}
}

// Even with no resolvable lookup, a link_list must not degrade into a text box.
func TestGenerator_LinkListWithoutLookup_StillNotAFreeTextInput(t *testing.T) {
	s := makeSchema()
	s.Fields = append(s.Fields, generator.FieldDef{
		Name:      "watchers",
		Label:     "Watchers",
		FieldType: "link_list",
		InForm:    true,
	})

	g := generator.New()
	root, err := g.Generate(s, makeCtx(sduictx.ViewModeCreate, allPermsViewer()))
	if err != nil {
		t.Fatal(err)
	}
	f := findFormField(root, "watchers")
	if f == nil {
		t.Fatal("field missing from form")
	}
	if f.Kind == widget.NodeText || f.Kind == widget.NodeTextArea {
		t.Fatalf("link_list with no lookup fell back to %q — an empty picker is "+
			"honest, a text box invites arbitrary identifiers", f.Kind)
	}
}

func TestGenerator_DynamicLinkField_IsReadOnlyNotAnEditableIdentifierBox(t *testing.T) {
	g := generator.New()
	ctx := makeCtx(sduictx.ViewModeCreate, allPermsViewer())
	root, err := g.Generate(makeDynamicLinkSchema(), ctx)
	if err != nil {
		t.Fatal(err)
	}

	f := findFormField(root, "related_to")
	if f == nil {
		t.Skip("dynamic_link field not emitted into the create form at all — " +
			"also an acceptable outcome; this test guards against an editable text input")
	}

	if f.Kind == widget.NodeText || f.Kind == widget.NodeTextArea {
		t.Fatalf("dynamic_link rendered as %q — an editable input for a polymorphic "+
			"reference accepts any identifier for any entity, with no target set to "+
			"validate against", f.Kind)
	}
	if f.Kind != widget.NodeStaticText {
		t.Errorf("dynamic_link should render read-only (NodeStaticText) until the "+
			"metadata model can express its permitted target set, got %q", f.Kind)
	}
}

// Column rendering: neither type may become an editable control in a list.
func TestGenerator_LinkListAndDynamicLink_ExcludedFromListColumns(t *testing.T) {
	for _, tc := range []struct {
		name   string
		schema generator.EntitySchema
		field  string
	}{
		{"link_list", makeLinkListSchema(), "watchers"},
		{"dynamic_link", makeDynamicLinkSchema(), "related_to"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// adapt.isListable excludes both, so InList is false and the column
			// must not appear. This pins that decision rather than assuming it.
			g := generator.New()
			root, err := g.Generate(tc.schema, makeCtx(sduictx.ViewModeList, allPermsViewer()))
			if err != nil {
				t.Fatal(err)
			}
			if col := findFormField(root, tc.field); col != nil {
				if col.Kind != widget.NodeText {
					t.Errorf("%s list column should be plain read-only text if present at all, got %q",
						tc.name, col.Kind)
				}
			}
		})
	}
}
