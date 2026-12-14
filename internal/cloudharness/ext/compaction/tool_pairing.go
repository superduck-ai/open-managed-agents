package compaction

import (
	"errors"
	"fmt"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

var (
	ErrOrphanToolResult = errors.New("tool-pairing balance: tool result has no matching tool-call")
	ErrSurfaceNotFound  = errors.New("tool-pairing balance: surface index not found")
)

type ToolPairingCache struct {
	initialized         bool
	generation          uint64
	cutBalanced         []bool
	inProgressToolCalls int
}

func NewToolPairingCache() *ToolPairingCache {
	return &ToolPairingCache{}
}

func (c *ToolPairingCache) Sync(generation uint64, history []harness.Message) error {
	if !c.initialized || c.generation != generation || len(c.cutBalanced)-1 > len(history) {
		cuts, openCalls, err := computeToolPairingCuts(history, 0, 0)
		if err != nil {
			return err
		}
		c.initialized = true
		c.generation = generation
		c.cutBalanced = append([]bool{true}, cuts...)
		c.inProgressToolCalls = openCalls
		return nil
	}
	processed := len(c.cutBalanced) - 1
	if processed == len(history) {
		return nil
	}
	pending, openCalls, err := computeToolPairingCuts(history[processed:], processed, c.inProgressToolCalls)
	if err != nil {
		return err
	}
	c.cutBalanced = append(c.cutBalanced, pending...)
	c.inProgressToolCalls = openCalls
	return nil
}

func (c *ToolPairingCache) BalancedBefore(generation uint64, history []harness.Message, index int) (bool, error) {
	return c.cutBalance(generation, history, index, 0)
}

func (c *ToolPairingCache) BalancedAfter(generation uint64, history []harness.Message, index int) (bool, error) {
	return c.cutBalance(generation, history, index, 1)
}

func (c *ToolPairingCache) cutBalance(generation uint64, history []harness.Message, index int, offset int) (bool, error) {
	if err := c.Sync(generation, history); err != nil {
		return false, err
	}
	if index < 0 || index >= len(history) {
		return false, fmt.Errorf("%w: %d", ErrSurfaceNotFound, index)
	}
	return c.cutBalanced[index+offset], nil
}

func ToolPairingCuts(history []harness.Message) ([]bool, error) {
	cuts, _, err := computeToolPairingCuts(history, 0, 0)
	if err != nil {
		return nil, err
	}
	result := make([]bool, 1+len(cuts))
	result[0] = true
	copy(result[1:], cuts)
	return result, nil
}

func ToolPairingBalancedBefore(history []harness.Message, index int) (bool, error) {
	cuts, err := ToolPairingCuts(history)
	if err != nil {
		return false, err
	}
	if index < 0 || index >= len(history) {
		return false, fmt.Errorf("%w: %d", ErrSurfaceNotFound, index)
	}
	return cuts[index], nil
}

func ToolPairingBalancedAfter(history []harness.Message, index int) (bool, error) {
	cuts, err := ToolPairingCuts(history)
	if err != nil {
		return false, err
	}
	if index < 0 || index >= len(history) {
		return false, fmt.Errorf("%w: %d", ErrSurfaceNotFound, index)
	}
	return cuts[index+1], nil
}

func computeToolPairingCuts(tail []harness.Message, baseIndex int, initialOpen int) ([]bool, int, error) {
	pending := make([]bool, 0, len(tail))
	openCalls := initialOpen
	for offset, msg := range tail {
		openCalls += toolPairingDelta(msg)
		if openCalls < 0 {
			return nil, 0, fmt.Errorf("%w at index %d", ErrOrphanToolResult, baseIndex+offset)
		}
		pending = append(pending, openCalls == 0)
	}
	return pending, openCalls, nil
}

func toolPairingDelta(msg harness.Message) int {
	switch value := msg.(type) {
	case harness.AssistantMessage:
		return len(value.ToolCalls())
	case harness.ToolResult:
		return -1
	default:
		return 0
	}
}
