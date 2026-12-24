package chat

const (
	DefaultWakeReserve      = 5
	DefaultWakeReserveRatio = 0.10
)

func (h *ChatHarness) CurrentTurn() int {
	if h == nil {
		return 0
	}
	return h.currentTurn
}

// SubAgentBudgetCap sizes a delegation's turn ceiling.
//
// Two scopes, one entry point. When the handler has reported how many provider
// requests this session already spent (RequestsUsedTotal > 0), the ceiling is
// computed in that unit — the one the shared pool actually charges — and the
// children stop being handed budget the pool no longer has
// (chat_budget_requests.go, WAKE_RESERVE_REQUEST_ACCOUNTING_PLAN §P1). With no
// reported usage the arithmetic below is exactly what it always was, so
// callers that have not adopted request accounting see no change.
func (h *ChatHarness) SubAgentBudgetCap() int {
	if h == nil {
		return 0
	}
	if h.RequestsUsedTotal > 0 {
		return h.SubAgentBudgetCapRequests()
	}
	maxTurns := h.MaxTurns
	if maxTurns <= 0 {
		maxTurns = DefaultMaxTurns
	}
	turnsUsed := h.CurrentTurn()
	if turnsUsed < 0 {
		turnsUsed = 0
	}
	if turnsUsed > maxTurns {
		turnsUsed = maxTurns
	}
	reserve := h.WakeReserve
	if reserve <= 0 {
		reserve = DefaultWakeReserve
	}
	ratio := h.WakeReserveRatio
	if ratio <= 0 {
		ratio = DefaultWakeReserveRatio
	}
	ratioReserve := int(float64(maxTurns) * ratio)
	if ratioReserve > reserve {
		reserve = ratioReserve
	}
	cap := maxTurns - turnsUsed - reserve
	if cap < 1 {
		cap = 1
	}
	if childMax := h.delegChildMaxTurns(); childMax > 0 && cap > childMax {
		cap = childMax
	}
	return cap
}
