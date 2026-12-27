package chat

import "strings"

// NoReplyMarker is the sentinel string the LLM outputs to indicate it chooses
// not to reply (group chat selective-reply flow). ChatHandler detects this and
// skips response generation.
//
// It lives in pkg/chat (not pkg/api, where it started) so the harness's single
// archival point — indexTurn — can apply the same gate: [NO_REPLY] is a decision
// not to speak, not knowledge to recall. pkg/api keeps an IsNoReply alias for
// its handlers and tests.
const NoReplyMarker = "[NO_REPLY]"

// IsNoReply checks if the LLM output indicates the bot should not reply.
func IsNoReply(output string) bool {
	return strings.TrimSpace(output) == NoReplyMarker
}
