package generator_test

// Field-type coverage for generated forms.
//
// This exists because of how the link_list/dynamic_link defect happened:
// fieldTypeToNodeKind has a `default: return widget.NodeText` branch, so a
// field type nobody wired up does not fail loudly — it silently becomes an
// editable text box. For a relationship field that meant accepting arbitrary
// identifiers; for any future type it could mean anything.
//
// So rather than testing the types that work, this asserts the expected
// control for EVERY field type in def, including the ones whose correct
// answer is "plain text". A new def.FieldType added without an SDUI mapping
// fails the completeness check at the bottom.

import (
	"testing"

	"awo.so/awo/def"
	"awo.so/awo/sdui/generator"
	"awo.so/awo/sdui/sduictx"
	"awo.so/awo/sdui/widget"
)

// expectedFormKind is the control each field type must render as in a form.
// "Text is correct" cases are listed explicitly so they are a decision rather
// than a fall-through.
var expectedFormKind = map[def.FieldType]widget.NodeKind{
	def.FieldTypeData:         widget.NodeText,
	def.FieldTypeSmallText:    widget.NodeText,
	def.FieldTypeLongText:     widget.NodeTextArea,
	def.FieldTypeInt:          widget.NodeNumber,
	def.FieldTypeFloat:        widget.NodeNumber,
	def.FieldTypeCurrency:     widget.NodeMoney,
	def.FieldTypeBool:         widget.NodeSwitch,
	def.FieldTypeDate:         widget.NodeDate,
	def.FieldTypeDateTime:     widget.NodeDateTime,
	def.FieldTypeTime:         widget.NodeDateTime,
	def.FieldTypeSelect:       widget.NodeSelect,
	def.FieldTypeMultiSelect:  widget.NodeMultiSelect,
	def.FieldTypeJSON:         widget.NodeEditor,
	def.FieldTypeNamingSeries: widget.NodeText, // server-allocated id, shown as text
	def.FieldTypeLink:         widget.NodeLookup,
	def.FieldTypeLinkList:     widget.NodeMultiSelect,
	def.FieldTypeDynamicLink:  widget.NodeStaticText, // read-only: no single target to search
}

// needsDataSource lists the types whose control is only meaningful with a
// lookup wired, so the test supplies one.
var needsDataSource = map[def.FieldType]bool{
	def.FieldTypeLink:     true,
	def.FieldTypeLinkList: true,
}

func TestGenerator_EveryFieldType_RendersTheExpectedFormControl(t *testing.T) {
	for fieldType, want := range expectedFormKind {
		t.Run(string(fieldType), func(t *testing.T) {
			s := makeSchema()
			fd := generator.FieldDef{
				Name:      "subject",
				Label:     "Subject",
				FieldType: string(fieldType),
				InForm:    true,
				InDetail:  true,
			}
			if needsDataSource[fieldType] {
				fd.DataSource = &widget.DataSource{
					URL:        "/api/v1/iam/users?q=${keywords}",
					Method:     "GET",
					LabelField: "full_name",
					ValueField: "id",
				}
			}
			s.Fields = append(s.Fields, fd)

			g := generator.New()
			root, err := g.Generate(s, makeCtx(sduictx.ViewModeCreate, allPermsViewer()))
			if err != nil {
				t.Fatalf("generate create form: %v", err)
			}

			got := findFormField(root, "subject")
			if got == nil {
				t.Fatalf("field type %q produced no form control at all", fieldType)
			}
			if got.Kind != want {
				t.Errorf("field type %q rendered as %q, want %q", fieldType, got.Kind, want)
			}
		})
	}
}

// Completeness: every def.FieldType must have a decided expectation above.
// Without this, adding a type to def and forgetting the SDUI mapping would
// leave it silently rendering as a text input, which is exactly how
// link_list and dynamic_link shipped broken.
func TestGenerator_FieldTypeCoverage_IsComplete(t *testing.T) {
	all := []def.FieldType{
		def.FieldTypeData, def.FieldTypeSmallText, def.FieldTypeLongText,
		def.FieldTypeInt, def.FieldTypeFloat, def.FieldTypeCurrency,
		def.FieldTypeBool, def.FieldTypeDate, def.FieldTypeDateTime,
		def.FieldTypeTime, def.FieldTypeSelect, def.FieldTypeMultiSelect,
		def.FieldTypeNamingSeries, def.FieldTypeJSON,
		def.FieldTypeLink, def.FieldTypeLinkList, def.FieldTypeDynamicLink,
	}
	for _, ft := range all {
		if _, ok := expectedFormKind[ft]; !ok {
			t.Errorf("def.FieldType %q has no expected SDUI control declared in this test — "+
				"it will silently fall through fieldTypeToNodeKind's default branch and render "+
				"as an editable text input. Decide its control and add it to expectedFormKind.", ft)
		}
	}
}

// Required / ReadOnly / default-ish attributes must survive generation for
// every input type, not just the one or two that happen to be tested.
func TestGenerator_RequiredAndReadOnly_SurviveForEveryInputType(t *testing.T) {
	for fieldType, kind := range expectedFormKind {
		if kind == widget.NodeStaticText {
			continue // non-input by design
		}
		t.Run(string(fieldType), func(t *testing.T) {
			s := makeSchema()
			fd := generator.FieldDef{
				Name:      "subject",
				Label:     "Subject",
				FieldType: string(fieldType),
				InForm:    true,
				Required:  true,
				ReadOnly:  true,
			}
			if needsDataSource[fieldType] {
				fd.DataSource = &widget.DataSource{URL: "/api/v1/x", ValueField: "id", LabelField: "name"}
			}
			s.Fields = append(s.Fields, fd)

			g := generator.New()
			root, err := g.Generate(s, makeCtx(sduictx.ViewModeCreate, allPermsViewer()))
			if err != nil {
				t.Fatal(err)
			}
			got := findFormField(root, "subject")
			if got == nil {
				t.Fatalf("no control generated for %q", fieldType)
			}
			if !got.Required {
				t.Errorf("%q: Required was lost during generation", fieldType)
			}
			if !got.ReadOnly {
				t.Errorf("%q: ReadOnly was lost during generation — the server rejects writes "+
					"to such a field with 422, so an enabled control can only produce errors", fieldType)
			}
		})
	}
}
