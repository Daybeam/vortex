package cost

import (
	"sync"
)

type CacheSentinel struct {
	mu              sync.Mutex
	consecutiveZero map[string]int
	threshold       int
	minPromptTokens int
}

func NewCacheSentinel() *CacheSentinel {
	return &CacheSentinel{
		consecutiveZero: make(map[string]int),
		threshold:       3,
		minPromptTokens: 5000,
	}
}

func (c *CacheSentinel) Observe(taskID, stepID string, promptTokens, cacheRead int) (bool, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := taskID + ":" + stepID
	if promptTokens > c.minPromptTokens && cacheRead == 0 {
		c.consecutiveZero[key]++
	} else {
		c.consecutiveZero[key] = 0
	}
	n := c.consecutiveZero[key]
	return n >= c.threshold, n
}

func (c *CacheSentinel) ResetTask(taskID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prefix := taskID + ":"
	for k := range c.consecutiveZero {
		if len(k) > len(prefix) && k[:len(prefix)] == prefix {
			delete(c.consecutiveZero, k)
		}
	}
}

func (c *CacheSentinel) Reset(taskID, stepID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.consecutiveZero, taskID+":"+stepID)
}

type BudgetSentinel struct {
	mu    sync.Mutex
	fired map[string]map[int]bool
	tiers []int
}

func NewBudgetSentinel() *BudgetSentinel {
	return &BudgetSentinel{
		fired: make(map[string]map[int]bool),
		tiers: []int{60, 80, 90},
	}
}

func (b *BudgetSentinel) Observe(taskID string, pct, predictedPct int) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fired[taskID] == nil {
		b.fired[taskID] = make(map[int]bool)
	}
	highest := 0
	for _, tier := range b.tiers {
		if pct >= tier && !b.fired[taskID][tier] {
			b.fired[taskID][tier] = true
			if tier > highest {
				highest = tier
			}
		}
	}
	if highest == 0 && predictedPct >= 80 {
		for _, tier := range b.tiers {
			if predictedPct >= tier && !b.fired[taskID][tier] {
				b.fired[taskID][tier] = true
				if tier > highest {
					highest = tier
				}
			}
		}
	}
	return highest
}

func (b *BudgetSentinel) Reset(taskID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.fired, taskID)
}
