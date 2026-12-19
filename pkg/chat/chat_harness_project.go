package chat

func (h *ChatHarness) SetProjectResolver(r func(taskID string) string) {
	h.projectResolver = r
}

func (h *ChatHarness) ProjectOf(taskID string) string {
	if h.projectResolver == nil {
		return "default"
	}
	return h.projectResolver(taskID)
}
