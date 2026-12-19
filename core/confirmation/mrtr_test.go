package confirmation

import (
	"reflect"
	"testing"
)

func inputRequiredFixture() map[string]any {
	return map[string]any{
		"resultType": "input_required",
		"inputRequests": map[string]any{
			"github_login": map[string]any{
				"method": "elicitation/create",
				"params": map[string]any{
					"mode":    "form",
					"message": "Please provide your GitHub username",
					"requestedSchema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"name": map[string]any{"type": "string"},
						},
						"required": []any{"name"},
					},
				},
			},
		},
		"requestState": "opaque-state",
	}
}

func TestParseMCPInputRequired_Form(t *testing.T) {
	env, ok := ParseMCPInputRequired(inputRequiredFixture())
	if !ok {
		t.Fatal("input_required result was not recognized")
	}
	if env.RequestState != "opaque-state" {
		t.Fatalf("requestState = %q", env.RequestState)
	}
	if len(env.Requests) != 1 || env.Requests[0].Key != "github_login" {
		t.Fatalf("requests = %#v", env.Requests)
	}
	if !env.HasForm() || env.DecisionKind() != "form" {
		t.Fatalf("kind/form = %v/%v", env.HasForm(), env.DecisionKind())
	}
	assertStrings(t, env.Options(), []string{"submit", "cancel"})
	if env.Message() != "Please provide your GitHub username" {
		t.Fatalf("message = %q", env.Message())
	}
	responses, err := env.BuildResponses("submit", `{"name":"octocat"}`)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"github_login": map[string]any{
			"action":  "accept",
			"content": map[string]any{"name": "octocat"},
		},
	}
	if !reflect.DeepEqual(responses, want) {
		t.Fatalf("responses = %#v, want %#v", responses, want)
	}
}

func TestMCPInputEnvelope_MultipleFormsAreNamespaced(t *testing.T) {
	env := &MCPInputEnvelope{Requests: []MCPInputRequest{
		{
			Key: "account", Mode: "form",
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"id": map[string]any{"type": "string"}},
				"required":   []any{"id"},
			},
		},
		{
			Key: "project", Mode: "form",
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"id": map[string]any{"type": "string"}},
			},
		},
	}}
	schema := env.DecisionSchema()
	props, _ := schema["properties"].(map[string]any)
	if _, ok := props["account.id"]; !ok {
		t.Fatalf("missing account.id in %#v", props)
	}
	if _, ok := props["project.id"]; !ok {
		t.Fatalf("missing project.id in %#v", props)
	}
	responses, err := env.BuildResponses("submit", `{"account.id":"a1","project.id":"p1"}`)
	if err != nil {
		t.Fatal(err)
	}
	account := responses["account"].(map[string]any)["content"].(map[string]any)
	project := responses["project"].(map[string]any)["content"].(map[string]any)
	if account["id"] != "a1" || project["id"] != "p1" {
		t.Fatalf("grouped responses = %#v", responses)
	}
}

func TestMCPInputEnvelope_URLRequestIsChoice(t *testing.T) {
	env := &MCPInputEnvelope{Requests: []MCPInputRequest{{
		Key: "login", Method: "elicitation/create", Mode: "url",
		URL: "https://example.test/login",
	}}}
	if env.HasForm() {
		t.Fatal("url request is not a form")
	}
	if env.DecisionKind() != "choice" {
		t.Fatalf("kind = %s", env.DecisionKind())
	}
	assertStrings(t, env.Options(), []string{"accept", "cancel"})
	responses, err := env.BuildResponses("accept", "")
	if err != nil {
		t.Fatal(err)
	}
	if responses["login"].(map[string]any)["action"] != "accept" {
		t.Fatalf("responses = %#v", responses)
	}
}

func TestParseMCPInputRequired_OrdinaryResult(t *testing.T) {
	if _, ok := ParseMCPInputRequired(map[string]any{"content": []any{}}); ok {
		t.Fatal("ordinary result must not be recognized as input_required")
	}
}

func TestParseMCPInputRequired_UnsupportedMethod(t *testing.T) {
	env, ok := ParseMCPInputRequired(map[string]any{
		"resultType": "input_required",
		"inputRequests": map[string]any{
			"sample": map[string]any{"method": "sampling/createMessage", "params": map[string]any{}},
		},
	})
	if !ok || env.Unsupported == "" {
		t.Fatalf("ok=%v unsupported=%q", ok, env.Unsupported)
	}
}

func assertStrings(t *testing.T, got, want []string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}
