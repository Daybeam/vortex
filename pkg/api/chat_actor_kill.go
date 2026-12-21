package api

import (
	"fmt"
	"strings"

	"github.com/daybeam/vortex/pkg/chat"
)

// cmdKillActor handles the /kill slash command for stopping actors.
// /kill <actorID>  — stop a specific actor
// /kill all         — stop all actors in the session
// /kill list        — list registered actors (does not stop anything)
func (h *ChatHandler) cmdKillActor(arg string, session *chat.ChatSession, sessionID, userTier string) (bool, string) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return true, "Usage: /kill <actorID|all|list>\n" +
			"  /kill <actorID>  — stop a specific actor\n" +
			"  /kill all         — stop all actors in this session\n" +
			"  /kill list        — list registered actors"
	}

	registry := session.Actors()

	if arg == "list" {
		ids := registry.IDs()
		if len(ids) == 0 {
			return true, "No actors registered in this session."
		}
		return true, "Registered actors:\n" + strings.Join(ids, "\n")
	}

	if arg == "all" {
		if err := session.StopActors(); err != nil {
			return true, "⚠️ Error stopping actors: " + err.Error()
		}
		return true, "🛑 All actors stopped."
	}

	actor, ok := registry.Get(arg)
	if !ok {
		return true, "❌ Actor not found: " + arg + "\nUse /kill list to see registered actors."
	}
	killSwitch := chat.NewKillSwitch(registry)
	if err := killSwitch.Kill(actor.ID()); err != nil {
		return true, "⚠️ Error stopping actor " + arg + ": " + err.Error()
	}
	registry.Unregister(actor.ID())
	return true, fmt.Sprintf("🛑 Actor %s stopped.", arg)
}
