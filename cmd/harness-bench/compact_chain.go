package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
)

func boundary(round int) int { return compactPrefix + 2*(round-1) }

func chainTask(id, fault string) plan {
	p := task(id, fault, boundary(4))
	for i := range p.Inputs {
		p.Inputs[i] += "-end"
		if i < boundary(3) {
			p.Expected[i] += strings.Repeat(fmt.Sprintf("-history%02d", i), 180)
		}
	}
	return p
}

func (p plan) rounds() int {
	if p.Turns == boundary(4) {
		return 3
	}
	return 1
}

func (p plan) roundSummary(round int) string {
	if round == 1 {
		return p.checkpoint()
	}
	return fmt.Sprintf("ROUND-%d-%s-write-confirmed-prev-%s-tail-%s", round, p.Inputs[0], p.digest(round-1), p.Inputs[boundary(round)-1])
}

func summarySHA256(summary string) string {
	sum := sha256.Sum256([]byte(summary))
	return hex.EncodeToString(sum[:])
}

func (p plan) digest(round int) string {
	return summarySHA256(compaction.FrameSummary(p.roundSummary(round)))
}

func (p plan) validSummaryRequest(text string, round int) bool {
	if round == 1 {
		return p.validPrefix(text) == nil
	}
	return p.validWindow(text, round-1, boundary(round)-1, true)
}

func (p plan) validWindow(text string, round, last int, complete bool) bool {
	summary := p.roundSummary(round)
	if strings.Count(text, summary) != 1 || strings.Contains(text, p.batchID(0)) || strings.Contains(text, "applied-"+p.ID) {
		return false
	}
	pos := strings.Index(text, summary)
	text = strings.Replace(text, summary, "", 1)
	for i := range p.Inputs {
		for j, key := range []string{p.Inputs[i], p.Expected[i]} {
			want := i >= boundary(round) && (i < last || i == last && (complete || j == 0))
			if !want {
				if strings.Contains(text, key) {
					return false
				}
				continue
			}
			next := strings.Index(text, key)
			if next < pos || strings.Count(text, key) != 1 {
				return false
			}
			pos = next + len(key)
		}
	}
	return true
}

func (p *compactProof) validRounds(t plan) bool {
	n := t.rounds()
	if len(p.Prior) != n-1 || p.Saves != int32(n) || p.Resumed != int32(2*n) || !slices.Equal(p.Events, []int{n, n}) {
		return false
	}
	prev := int64(2*compactPrefix - 1)
	for _, seq := range p.Prior {
		if seq <= prev {
			return false
		}
		prev = seq
	}
	return p.Prefix > prev
}
