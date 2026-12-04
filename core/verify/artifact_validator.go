package verify

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"

	"github.com/daybeam/vortex/schemas"
)

// ArtifactProblemReason classifies one way an artifact can fail its contract.
type ArtifactProblemReason string

const (
	ProblemUnreadable      ArtifactProblemReason = "unreadable"
	ProblemNotJSON         ArtifactProblemReason = "not-json"
	ProblemMissing         ArtifactProblemReason = "missing-field"
	ProblemTypeSchemaAbsent ArtifactProblemReason = "type-schema-absent"
	ProblemWrongType       ArtifactProblemReason = "wrong-type"
)

// ArtifactProblem is a single, addressable breach of an artifact contract.
type ArtifactProblem struct {
	Field  string
	Reason ArtifactProblemReason
	Detail string
}

// InspectArtifact returns every problem with the artifact described by ac, in a
// deterministic order: file-level first, then RequiredFields in declaration
// order, then TypeSchema by sorted field name.
func InspectArtifact(ac schemas.ArtifactContract) []ArtifactProblem {
	if len(ac.RequiredFields) == 0 && len(ac.TypeSchema) == 0 {
		return nil
	}

	raw, err := os.ReadFile(ac.Path)
	if err != nil {
		return []ArtifactProblem{{Reason: ProblemUnreadable, Detail: err.Error()}}
	}

	var doc map[string]interface{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return []ArtifactProblem{{Reason: ProblemNotJSON, Detail: err.Error()}}
	}

	var problems []ArtifactProblem
	seen := make(map[string]struct{}, len(ac.RequiredFields))
	for _, field := range ac.RequiredFields {
		seen[field] = struct{}{}
		if _, ok := doc[field]; !ok {
			problems = append(problems, ArtifactProblem{Field: field, Reason: ProblemMissing})
		}
	}
	optional := make(map[string]struct{}, len(ac.OptionalFields))
	for _, field := range ac.OptionalFields {
		if _, required := seen[field]; !required {
			optional[field] = struct{}{}
		}
	}

	fields := make([]string, 0, len(ac.TypeSchema))
	for field := range ac.TypeSchema {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	for _, field := range fields {
		expectedType := ac.TypeSchema[field]
		val, ok := doc[field]
		if !ok {
			if _, declared := seen[field]; declared {
				continue
			}
			if _, declared := optional[field]; declared {
				continue
			}
			problems = append(problems, ArtifactProblem{Field: field, Reason: ProblemTypeSchemaAbsent})
			continue
		}
		if actualType := jsonGoType(val); actualType != expectedType {
			problems = append(problems, ArtifactProblem{
				Field:  field,
				Reason: ProblemWrongType,
				Detail: actualType,
			})
		}
	}

	return problems
}

// ValidateArtifact checks the on-disk file at ac.Path against the constraints
// declared in ac.RequiredFields and ac.TypeSchema.
func ValidateArtifact(ac schemas.ArtifactContract) error {
	problems := InspectArtifact(ac)
	if len(problems) == 0 {
		return nil
	}

	first := problems[0]
	switch first.Reason {
	case ProblemUnreadable:
		return fmt.Errorf("artifact %s: cannot read file for validation: %s", ac.Path, first.Detail)
	case ProblemNotJSON:
		return fmt.Errorf("artifact %s: %s: content is not valid JSON: %s",
			ac.Path, schemas.FailureSchemaViolation, first.Detail)
	case ProblemWrongType:
		return fmt.Errorf("artifact %s: %s: field %q expected type %q, got %q",
			ac.Path, schemas.FailureSchemaViolation, first.Field, ac.TypeSchema[first.Field], first.Detail)
	case ProblemTypeSchemaAbsent:
		return fmt.Errorf("artifact %s: %s: field %q declared in type_schema but absent",
			ac.Path, schemas.FailureSchemaViolation, first.Field)
	default:
		return fmt.Errorf("artifact %s: %s: missing required field %q",
			ac.Path, schemas.FailureSchemaViolation, first.Field)
	}
}

func jsonGoType(v interface{}) string {
	if v == nil {
		return "null"
	}
	switch v.(type) {
	case string:
		return "string"
	case float64, float32, int, int64, int32:
		return "number"
	case bool:
		return "boolean"
	case []interface{}:
		return "array"
	case map[string]interface{}:
		return "object"
	default:
		return fmt.Sprintf("%T", v)
	}
}
