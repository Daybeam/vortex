package verify

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daybeam/vortex/schemas"
)

func TestValidateArtifact_NoConstraints_NoOp(t *testing.T) {
	tmpDir := t.TempDir()
	artPath := filepath.Join(tmpDir, "data.json")
	os.WriteFile(artPath, []byte(`{"anything":"goes"}`), 0644)

	ac := schemas.ArtifactContract{Path: artPath, RequiredFields: nil, TypeSchema: nil}
	if err := ValidateArtifact(ac); err != nil {
		t.Fatalf("no constraints should pass, got: %v", err)
	}
}

func TestValidateArtifact_MissingRequiredField(t *testing.T) {
	tmpDir := t.TempDir()
	artPath := filepath.Join(tmpDir, "data.json")
	os.WriteFile(artPath, []byte(`{"foo":"bar"}`), 0644)

	ac := schemas.ArtifactContract{
		Path:           artPath,
		RequiredFields: []string{"foo", "missing_field"},
	}
	err := ValidateArtifact(ac)
	if err == nil {
		t.Fatal("expected error for missing required field")
	}
	if !strings.Contains(err.Error(), string(schemas.FailureSchemaViolation)) {
		t.Errorf("expected schema_violation, got: %v", err)
	}
}

func TestValidateArtifact_TypeMismatch(t *testing.T) {
	tmpDir := t.TempDir()
	artPath := filepath.Join(tmpDir, "data.json")
	os.WriteFile(artPath, []byte(`{"name":"Alice","age":"twenty-nine"}`), 0644)

	ac := schemas.ArtifactContract{
		Path:       artPath,
		TypeSchema: map[string]string{"name": "string", "age": "number"},
	}
	err := ValidateArtifact(ac)
	if err == nil {
		t.Fatal("expected error for type mismatch")
	}
	if !strings.Contains(err.Error(), "age") {
		t.Errorf("expected 'age' in error, got: %v", err)
	}
}

func TestValidateArtifact_AllPass(t *testing.T) {
	tmpDir := t.TempDir()
	artPath := filepath.Join(tmpDir, "data.json")
	doc := map[string]interface{}{
		"name":      "test",
		"count":     float64(42),
		"items":     []interface{}{"a", "b"},
		"metadata":  map[string]interface{}{"key": "val"},
		"active":    true,
		"deletable": nil,
	}
	raw, _ := json.Marshal(doc)
	os.WriteFile(artPath, raw, 0644)

	ac := schemas.ArtifactContract{
		Path:           artPath,
		RequiredFields: []string{"name", "count", "items", "metadata", "active", "deletable"},
		TypeSchema:     map[string]string{"name": "string", "count": "number", "items": "array", "metadata": "object", "active": "boolean", "deletable": "null"},
	}
	if err := ValidateArtifact(ac); err != nil {
		t.Fatalf("all-pass expected nil, got: %v", err)
	}
}

func TestValidateArtifact_NotJSON(t *testing.T) {
	tmpDir := t.TempDir()
	artPath := filepath.Join(tmpDir, "data.txt")
	os.WriteFile(artPath, []byte("just plain text, not json at all"), 0644)

	ac := schemas.ArtifactContract{
		Path:           artPath,
		RequiredFields: []string{"must_exist"},
	}
	err := ValidateArtifact(ac)
	if err == nil {
		t.Fatal("expected error for non-JSON content")
	}
	if !strings.Contains(err.Error(), string(schemas.FailureSchemaViolation)) {
		t.Errorf("expected schema_violation, got: %v", err)
	}
}

func TestInspectArtifact_ReportsEveryProblemAndValidateAgrees(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(path, []byte(`{"a":1,"c":"not an object"}`), 0644); err != nil {
		t.Fatal(err)
	}
	ac := schemas.ArtifactContract{
		Path:           path,
		RequiredFields: []string{"a", "b"},
		TypeSchema:     map[string]string{"c": "object"},
	}

	problems := InspectArtifact(ac)
	got := make(map[string]ArtifactProblemReason, len(problems))
	for _, p := range problems {
		got[p.Field] = p.Reason
	}
	if got["b"] != ProblemMissing {
		t.Errorf("field b reason = %q, want %q (problems: %#v)", got["b"], ProblemMissing, problems)
	}
	if got["c"] != ProblemWrongType {
		t.Errorf("field c reason = %q, want %q (problems: %#v)", got["c"], ProblemWrongType, problems)
	}
	if len(problems) != 2 {
		t.Errorf("problems = %d, want 2 (one per breach, not one per artifact)", len(problems))
	}

	if problems[0].Field != "b" {
		t.Errorf("first problem = %q, want the required field b", problems[0])
	}

	err := ValidateArtifact(ac)
	if err == nil {
		t.Fatal("gate must reject the same artifact")
	}
	if !strings.Contains(err.Error(), string(schemas.FailureSchemaViolation)) ||
		!strings.Contains(err.Error(), `"b"`) {
		t.Errorf("gate message = %v, want it to name the first breach (field b)", err)
	}

	onlyType := schemas.ArtifactContract{Path: path, TypeSchema: map[string]string{"zzz": "string"}}
	err = ValidateArtifact(onlyType)
	if err == nil || !strings.Contains(err.Error(), "declared in type_schema but absent") {
		t.Errorf("type-schema-only absence = %v, want the type_schema message", err)
	}
}

func TestInspectArtifact_OptionalFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(path, []byte(`{"count":1}`), 0644); err != nil {
		t.Fatal(err)
	}
	contract := schemas.ArtifactContract{
		Path: path, RequiredFields: []string{"count"}, OptionalFields: []string{"note"},
		TypeSchema: map[string]string{"count": "number", "note": "string"},
	}
	if problems := InspectArtifact(contract); len(problems) != 0 {
		t.Fatalf("absent optional field reported defects: %+v", problems)
	}
	if err := os.WriteFile(path, []byte(`{"count":1,"note":7}`), 0644); err != nil {
		t.Fatal(err)
	}
	problems := InspectArtifact(contract)
	if len(problems) != 1 || problems[0].Field != "note" || problems[0].Reason != ProblemWrongType {
		t.Fatalf("present optional field with wrong type = %+v, want one wrong-type defect", problems)
	}

	contract.RequiredFields = []string{"note"}
	contract.OptionalFields = []string{"note"}
	if err := os.WriteFile(path, []byte(`{"count":1}`), 0644); err != nil {
		t.Fatal(err)
	}
	problems = InspectArtifact(contract)
	if len(problems) != 1 || problems[0].Field != "note" || problems[0].Reason != ProblemMissing {
		t.Fatalf("required must win over optional overlap: %+v", problems)
	}
}
