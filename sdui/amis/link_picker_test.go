package amis

import (
	"testing"

	"awo.so/awo/sdui/renderer"
	"awo.so/awo/sdui/widget"
)

// The AMIS contract a generated Link picker must satisfy.
//
// AMIS distinguishes two things the previous renderer conflated:
//
//   - `searchable: true` adds a filter box over the options already LOADED.
//     Against a paginated API that means "filter the first page".
//   - `autoComplete` is an API AMIS calls with what the user typed, and is
//     the only thing that makes a picker search the whole table.
//
// The renderer emitted `"autoComplete": true`. AMIS expects an API there, so
// a boolean configured nothing: every generated Link picker silently searched
// only its first twenty records, no matter what the user typed.

func renderNode(t *testing.T, n *widget.Node) map[string]any {
	t.Helper()
	out, err := New().Render(n, renderer.RendererContext{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	return out.AMISSchema
}

func linkNode(ds *widget.DataSource) *widget.Node {
	return &widget.Node{Kind: widget.NodeLookup, Name: "owner", Label: "Owner", DataSource: ds}
}

func TestLinkPicker_EmitsRemoteSearchAPI(t *testing.T) {
	out := renderNode(t, linkNode(&widget.DataSource{
		URL:         "/api/v1/iam/users",
		ValueField:  "id",
		LabelField:  "full_name",
		SearchParam: "q",
	}))

	if out["type"] != "select" {
		t.Fatalf("a Link field must render as a select, got %v", out["type"])
	}
	if searchable, _ := out["searchable"].(bool); !searchable {
		t.Error("a Link picker must be searchable")
	}

	ac, ok := out["autoComplete"].(map[string]any)
	if !ok {
		t.Fatalf("autoComplete must be an API object AMIS can call, got %T (%v) — "+
			"a boolean configures no remote search at all", out["autoComplete"], out["autoComplete"])
	}
	if got := ac["url"]; got != "/api/v1/iam/users?q=$term" {
		t.Errorf("the search URL must bind AMIS's own $term to the ?q= contract, got %v", got)
	}
	if got := ac["method"]; got != "GET" {
		t.Errorf("expected a GET search, got %v", got)
	}

	// The option source itself stays the plain, authenticated list route —
	// no templated tenant parameter, which would at best be ignored and at
	// worst be read as authoritative.
	src, ok := out["source"].(map[string]any)
	if !ok {
		t.Fatalf("expected a source object, got %T", out["source"])
	}
	if got := src["url"]; got != "/api/v1/iam/users" {
		t.Errorf("expected the bare list route as the option source, got %v", got)
	}
	if out["labelField"] != "full_name" || out["valueField"] != "id" {
		t.Errorf("label/value binding must come from the compiled lookup, got %v / %v",
			out["labelField"], out["valueField"])
	}
}

func TestLinkPicker_OmitsRemoteSearchWhenTheTargetCannotServeIt(t *testing.T) {
	// SearchParam is empty when the target entity declares no searchable text
	// field. The target's list route answers ?q= with a 400 in that case, so
	// emitting the parameter anyway would turn typing into an error.
	out := renderNode(t, linkNode(&widget.DataSource{
		URL:        "/api/v1/mod/opaques",
		ValueField: "id",
		LabelField: "id",
	}))
	if _, present := out["autoComplete"]; present {
		t.Errorf("no remote-search API may be emitted for a target that cannot search, got %v",
			out["autoComplete"])
	}
	if out["source"] == nil {
		t.Error("the picker must still load its options")
	}
}

func TestLinkPicker_AppendsSearchParamToAURLThatAlreadyHasAQueryString(t *testing.T) {
	out := renderNode(t, linkNode(&widget.DataSource{
		URL:         "/api/v1/iam/users?filter[status][eq]=active",
		SearchParam: "q",
	}))
	ac := out["autoComplete"].(map[string]any)
	if got := ac["url"]; got != "/api/v1/iam/users?filter[status][eq]=active&q=$term" {
		t.Errorf("the search parameter must be appended, not start a second query string, got %v", got)
	}
}

func TestLinkListPicker_IsARemoteMultiSelectWithSearch(t *testing.T) {
	out := renderNode(t, &widget.Node{
		Kind: widget.NodeMultiSelect, Name: "watchers", Label: "Watchers",
		DataSource: &widget.DataSource{
			URL: "/api/v1/iam/users", ValueField: "id", LabelField: "full_name", SearchParam: "q",
		},
	})

	if out["type"] != "select" {
		t.Fatalf("a LinkList must render as a select, got %v", out["type"])
	}
	if multiple, _ := out["multiple"].(bool); !multiple {
		t.Error("a LinkList picker must allow several selections")
	}
	if searchable, _ := out["searchable"].(bool); !searchable {
		t.Error("a LinkList picker over a remote source must be searchable")
	}
	ac, ok := out["autoComplete"].(map[string]any)
	if !ok {
		t.Fatalf("a LinkList needs the same server-side search a Link gets, got %T", out["autoComplete"])
	}
	if got := ac["url"]; got != "/api/v1/iam/users?q=$term" {
		t.Errorf("unexpected search URL %v", got)
	}
}

func TestStaticMultiSelect_GetsNoRemoteSearch(t *testing.T) {
	// A multi-select over declared Options has every option loaded already;
	// a remote-search API would point at nothing.
	out := renderNode(t, &widget.Node{
		Kind: widget.NodeMultiSelect, Name: "tags", Label: "Tags",
		Options: []widget.StaticOption{{Label: "X", Value: "x"}},
	})
	if _, present := out["autoComplete"]; present {
		t.Error("a static multi-select must not declare a remote-search API")
	}
	if out["options"] == nil {
		t.Error("declared options must still be rendered")
	}
}
