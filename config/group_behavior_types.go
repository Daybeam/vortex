package config

// Group chat behavior: when the bot answers in a group, how it observes the
// conversation, and the personality filter used to decide whether a message is
// even its business.
//
// Split out of types.go (file size ratchet). These types are read by the chat
// channel adapters, not by the engine, so they belong together rather than
// trailing the system settings block.

// GroupBehaviorConfig configures group chat behavior for a specific chat.
// Keyed by platform name (e.g. "telegram") then chatID string in Config.GroupBehavior.
type GroupBehaviorConfig struct {
	Trigger     GroupTriggerConfig  `json:"trigger"`
	Observe     *GroupObserveConfig `json:"observe,omitempty"`
	Personality *PersonalityConfig  `json:"personality,omitempty"`
}

type GroupTriggerConfig struct {
	SlashCommand bool                   `json:"slash_command"`
	MentionBot   bool                   `json:"mention_bot"`
	ReplyToBot   bool                   `json:"reply_to_bot"`
	Consider     *ConsiderRespondConfig `json:"consider_respond,omitempty"`
}

type ConsiderRespondConfig struct {
	PersonalityFilter bool    `json:"personality_filter"`
	LLMJudge          bool    `json:"llm_judge"`
	MaxRecentMessages int     `json:"max_recent_messages"`
	ReplyProbability  float64 `json:"reply_probability"`
}

type GroupObserveConfig struct {
	Enabled      bool   `json:"enabled"`
	BaseInterval string `json:"base_interval"`
	BiasRange    string `json:"bias_range"`
}

type PersonalityConfig struct {
	Topics        []string `json:"topics"`
	ExcludeTopics []string `json:"exclude_topics"`
}
