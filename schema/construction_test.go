package schema

import "testing"

func TestSchemaConstructionReportsInvalidDefinitions(t *testing.T) {
	for _, input := range []string{"", `{"type":`, "null", "[]", `{"type":"made_up"}`, `{"type":"string","type":"number"}`, `{"$ref":"#/$defs/missing"}`} {
		s, err := SchemaFromJSON(input)
		if err == nil || s != nil {
			t.Errorf("SchemaFromJSON(%q)=(%+v,%v)", input, s, err)
		}
	}
	for _, input := range []any{nil, make(chan int), func() {}} {
		s, err := SchemaFor(input)
		if err == nil || s != nil {
			t.Errorf("SchemaFor(%T)=(%+v,%v)", input, s, err)
		}
	}
	s, err := SchemaFromJSON(`{}`)
	if err != nil || s == nil {
		t.Fatalf("explicit unconstrained schema rejected: %v", err)
	}
}

func TestMustSchemaPanicsOnInvalidDefinition(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("invalid static schema did not panic")
		}
	}()
	MustSchemaFromJSON(`{"type":`)
}

func TestSchemaValidateUsesCachedResolverAndDetectsRawMutation(t *testing.T) {
	s, err := SchemaFromJSON(`{"type":"object","properties":{"name":{"type":"string"}},"required":["name"],"additionalProperties":false}`)
	if err != nil {
		t.Fatalf("SchemaFromJSON: %v", err)
	}
	if s.resolved == nil {
		t.Fatal("SchemaFromJSON did not cache resolved validator")
	}
	if err := s.Validate(`{"name":"alice"}`); err != nil {
		t.Fatalf("Validate valid: %v", err)
	}
	if err := s.Validate(`{"name":123}`); err == nil {
		t.Fatal("Validate accepted wrong type")
	}
	// Mutating Raw invalidates the cached snapshot and recompiles.
	s.Raw["properties"].(map[string]any)["name"].(map[string]any)["type"] = "integer"
	if err := s.Validate(`{"name":123}`); err != nil {
		t.Fatalf("Validate after Raw mutation failed: %v", err)
	}
	if err := s.Validate(`{"name":"alice"}`); err == nil {
		t.Fatal("Validate used stale cache after Raw mutation")
	}
}

func TestDeepCopyMapAndSnapshotMap(t *testing.T) {
	orig := map[string]any{
		"required": []string{"a", "b"},
		"nested":   map[string]any{"x": []any{"y"}},
	}
	copied := DeepCopyMap(orig)
	copied["nested"].(map[string]any)["x"].([]any)[0] = "mutated"
	if orig["nested"].(map[string]any)["x"].([]any)[0] != "y" {
		t.Fatal("DeepCopyMap aliased nested slice")
	}
	if _, ok := copied["required"].([]any); !ok {
		t.Fatalf("DeepCopyMap required type = %T, want []any", copied["required"])
	}

	snap, ok := SnapshotMap(orig)
	if !ok {
		t.Fatal("SnapshotMap returned ok=false")
	}
	snap["required"].([]string)[0] = "changed"
	if orig["required"].([]string)[0] != "a" {
		t.Fatal("SnapshotMap aliased []string")
	}

	// Cyclic map must not infinite-recurse.
	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	if _, ok := SnapshotMap(cyclic); ok {
		t.Fatal("SnapshotMap accepted cyclic map")
	}
	if got := DeepCopyMap(cyclic); got == nil {
		t.Fatal("DeepCopyMap returned nil for cyclic map")
	}
}
