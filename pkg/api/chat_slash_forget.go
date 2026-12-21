package api

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/daybeam/vortex/core"
)

// "/forget" — irreversible session-memory deletion, from chat.
//
// Split out of chat_slash.go (file size ratchet). This family is the only chat
// command that destroys data, so it carries its own two-step confirmation, its
// own preview text and its own audit line; keeping it apart makes the blast
// radius of an edit obvious.
// See docs/completed/2026-10-21/SESSION_MEMORY_DELETION_DESIGN.md.

// DeleteTaskArtifacts removes the entire outputs/<taskID>/ directory tree.
// Rejects if taskID contains path separators or traversal sequences (safety).
// See docs/completed/2026-10-21/SESSION_MEMORY_DELETION_DESIGN.md §Storage Layer Changes.
func DeleteTaskArtifacts(root, taskID string) error {
	if taskID == "" || strings.ContainsAny(taskID, "/\\") || strings.Contains(taskID, "..") {
		return fmt.Errorf("invalid taskID: %q", taskID)
	}
	return os.RemoveAll(filepath.Join(root, taskID))
}

// forgetChallengeKey builds the confirmation map key for /forget.
// Includes scope + args so independent challenges can coexist.
func forgetChallengeKey(sessionID, scope, args string) string {
	return sessionID + "|forget|" + scope + "|" + args
}

// handleForget implements the /forget slash command.
// Two-step confirmation with 60s window (2× /clear).
//
// Scopes:
//
//	/forget task <taskID> confirm  — delete ContextArchive entries + artifacts, mark ledger row aborted
//	/forget user confirm           — delete MemoryBank user-scoped entries
//	/forget memory <query> confirm — search-and-delete MemoryBank entries
//
// See docs/completed/2026-10-21/SESSION_MEMORY_DELETION_DESIGN.md.
func (h *ChatHandler) handleForget(arg, sessionID string) (bool, string) {
	const forgetWindow = 60 // seconds — 2× /clear because irreversible

	fields := strings.Fields(arg)
	if len(fields) == 0 {
		return true, forgetUsageText()
	}
	scope := fields[0]

	// Parse scope-specific args.
	var scopeArgs string
	switch scope {
	case "task":
		if len(fields) < 2 {
			return true, "Usage: /forget task <taskID> confirm\nExample: /forget task abc123 confirm"
		}
		scopeArgs = fields[1]
	case "user":
		scopeArgs = ""
	case "memory":
		if len(fields) < 2 {
			return true, "Usage: /forget memory <query> confirm\nExample: /forget memory \"old project\" confirm"
		}
		scopeArgs = strings.Join(fields[1:], " ")
	default:
		return true, forgetUsageText()
	}

	// Check if this is the confirm step.
	isConfirm := len(fields) > 0 && fields[len(fields)-1] == "confirm"
	// For task/memory, confirm is the LAST field after scope+args.
	// Re-parse: if the last field is "confirm", strip it.
	if isConfirm {
		if scope == "task" && len(fields) >= 3 && fields[2] == "confirm" {
			// /forget task <taskID> confirm
		} else if scope == "user" && len(fields) == 2 && fields[1] == "confirm" {
			// /forget user confirm
		} else if scope == "memory" && fields[len(fields)-1] == "confirm" {
			scopeArgs = strings.Join(fields[1:len(fields)-1], " ")
		} else {
			isConfirm = false
		}
	}

	key := forgetChallengeKey(sessionID, scope, scopeArgs)
	now := time.Now().Unix()

	if !isConfirm {
		// Step 1: issue confirmation challenge with live counts.
		h.forgetConfirmations.Store(key, now+forgetWindow)
		preview := h.forgetPreview(scope, scopeArgs)
		return true, fmt.Sprintf(
			"⚠️ /forget %s %s will delete:\n%s\n"+
				"Type: /forget %s %s confirm\n"+
				"Expires in %d seconds.",
			scope, scopeArgs, preview, scope, scopeArgs, forgetWindow)
	}

	// Step 2: verify confirmation.
	val, ok := h.forgetConfirmations.LoadAndDelete(key)
	if !ok {
		return true, "❌ No pending confirmation. Start with /forget first."
	}
	deadline := val.(int64)
	if now > deadline {
		return true, "❌ Confirmation expired. Start with /forget again."
	}

	// Execute deletion.
	result := h.forgetExecute(scope, scopeArgs)
	log.Printf("[AUDIT] /forget scope=%s args=%q session=%s result=%s", scope, scopeArgs, sessionID, result)
	return true, result
}

// forgetPreview returns a human-readable summary of what will be deleted.
func (h *ChatHandler) forgetPreview(scope, scopeArgs string) string {
	switch scope {
	case "task":
		var lines []string
		if h.Harness != nil && h.Harness.Archive != nil {
			count := h.countArchiveByTask(scopeArgs)
			lines = append(lines, fmt.Sprintf("  - %d ContextArchive entries for task %s", count, scopeArgs))
		}
		lines = append(lines, "  - Artifact outputs at outputs/"+scopeArgs+"/ (includes manifest.json, the only resume source)")
		lines = append(lines, "  - Ledger row for task "+scopeArgs+" → status 'aborted'")
		return strings.Join(lines, "\n")
	case "user":
		return "  - MemoryBank user-scoped entries (user_profile)"
	case "memory":
		return "  - MemoryBank entries matching \"" + scopeArgs + "\""
	}
	return ""
}

// countArchiveByTask counts ContextArchive items matching a taskID (read-only).
func (h *ChatHandler) countArchiveByTask(taskID string) int {
	if h.Harness == nil || h.Harness.Archive == nil {
		return 0
	}
	h.Harness.Archive.Load()
	// Use Search with empty query to get all, then filter — or just count
	// via the internal items. Since we can't access private fields from here,
	// use SearchRecentStepSummaries with a large N as a proxy count.
	items := h.Harness.Archive.SearchRecentStepSummaries(taskID, h.Harness.ProjectOf(taskID), 10000)
	return len(items)
}

// forgetExecute performs the actual deletion and returns a result message.
func (h *ChatHandler) forgetExecute(scope, scopeArgs string) string {
	switch scope {
	case "task":
		var parts []string
		if h.Harness != nil && h.Harness.Archive != nil {
			deleted, err := h.Harness.Archive.DeleteByScope(core.ArchiveScope{TaskID: scopeArgs})
			if err != nil {
				return fmt.Sprintf("❌ Archive deletion failed: %v", err)
			}
			parts = append(parts, fmt.Sprintf("%d archive entries", deleted))
		}
		if h.Harness != nil && h.Harness.OutputBase != "" {
			if err := DeleteTaskArtifacts(filepath.Join(h.Harness.OutputBase), scopeArgs); err != nil {
				parts = append(parts, fmt.Sprintf("artifact cleanup error: %v", err))
			} else {
				parts = append(parts, "artifact outputs")
			}
		}
		// The artifacts dir holds manifest.json, so the deletion above removed the
		// only resume source; without a terminal ledger row the task is reported
		// as running forever (O32).
		if h.App != nil && h.App.Scheduler != nil {
			if err := h.App.Scheduler.MarkTaskAborted(scopeArgs); err != nil {
				parts = append(parts, fmt.Sprintf("ledger error: %v", err))
			} else {
				parts = append(parts, "ledger row marked aborted")
			}
		}
		return "✅ Deleted: " + strings.Join(parts, " + ") + "."

	case "user":
		if h.Harness == nil || h.Harness.MemoryBank == nil {
			return "❌ MemoryBank not available in this session."
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		deleted, err := h.Harness.MemoryBank.DeleteUserScope(ctx)
		if err != nil {
			return fmt.Sprintf("❌ MemoryBank deletion failed: %v", err)
		}
		return fmt.Sprintf("✅ Deleted %d MemoryBank user-scoped entries.", deleted)

	case "memory":
		if h.Harness == nil || h.Harness.MemoryBank == nil {
			return "❌ MemoryBank not available in this session."
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		deleted, err := h.Harness.MemoryBank.SearchAndDelete(ctx, scopeArgs)
		if err != nil {
			return fmt.Sprintf("❌ MemoryBank search-and-delete failed: %v", err)
		}
		return fmt.Sprintf("✅ Deleted %d MemoryBank entries matching %q.", deleted, scopeArgs)
	}
	return "❌ Unknown scope."
}

// forgetUsageText returns the help text for /forget.
func forgetUsageText() string {
	return "Usage: /forget <scope> [args] confirm\n\n" +
		"Scopes:\n" +
		"  /forget task <taskID> confirm  — delete archive entries + artifacts, mark ledger row aborted\n" +
		"  /forget user confirm           — delete MemoryBank user-scoped entries\n" +
		"  /forget memory <query> confirm — delete MemoryBank entries matching query\n\n" +
		"⚠️ Irreversible. 60-second confirmation window.\n" +
		"Session memory persists across /clear. Use /forget for cross-session deletion."
}
