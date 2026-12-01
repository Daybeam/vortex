// fixes audit T-H19: removed //go:build test tag so these tests run by
// default with `go test ./...` instead of requiring `-tags test`.

package config

import (
	"testing"
)

func TestProviderConfig_ResolveAPIKey(t *testing.T) {
	pc := &ProviderConfig{
		APIKeyEnv: "TEST_SECRET_KEY",
	}
	mock := &EnvSecretProvider{}
	t.Setenv("TEST_SECRET_KEY", "secret_val")

	val := pc.ResolveAPIKey(mock)
	if val != "secret_val" {
		t.Errorf("expected secret_val, got %s", val)
	}
}
