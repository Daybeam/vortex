//go:build !web && !dev && !desktop

package tools

import (
	"testing"

	"github.com/mark3labs/mcp-go/server"
)

// Regression for F9-V02: only the standard edition registers the promoter.
func TestSetupSubsystems_StandardInitializesPromoter(t *testing.T) {
	app := &App{}
	if err := app.SetupSubsystems(server.NewMCPServer("test", "1.0.0")); err != nil {
		t.Fatalf("SetupSubsystems failed: %v", err)
	}
	if app.Promoter == nil {
		t.Error("standard edition Promoter was not initialized")
	}
}
