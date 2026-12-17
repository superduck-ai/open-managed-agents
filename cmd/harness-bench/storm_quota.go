package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	quotaLoss = "quota-loss"
	quotaPair = "quota-pair"
)

func quotaFault(strategy string) bool {
	return strategy == quotaLoss || strategy == quotaPair
}

func checkStormFallbacks(turns []*stormTurn, strategy string) (bool, error) {
	fallback := 0
	for _, r := range turns {
		r.mu.Lock()
		published := false
		accepted := false
		for _, e := range r.eventsSeen {
			published = published || e.Point == "F02"
			accepted = accepted || e.Point == "accepted"
		}
		r.mu.Unlock()
		if !accepted && !published {
			return false, nil
		}
		if published {
			fallback++
		}
	}
	want := len(turns)
	if strategy == quotaPair {
		want = 2
	}
	if fallback != want {
		return false, fmt.Errorf("expected %d global fallbacks, got %d", want, fallback)
	}
	return true, nil
}

func stormSlotOverlay(src string, strategy string) (string, error) {
	const accepted = "respondDirectStatus(msg, directStatusAccepted)"
	if strings.Count(src, accepted) != 1 {
		return "", errors.New("missing storm direct response")
	}
	drop := "false"
	switch strategy {
	case quotaLoss:
		drop = "quota==nil"
	case quotaPair:
		const anchor = "sub, err := w.queue.conn.Subscribe(subject,"
		if strings.Count(src, anchor) != 1 {
			return "", errors.New("missing storm subscription")
		}
		src = strings.Replace(src, anchor, "var dropped atomic.Bool; "+anchor, 1)
		drop = "quota==nil && !dropped.Swap(true)"
	}
	src = strings.Replace(src, accepted, fmt.Sprintf("suppress:=%s; if !suppress{%s}", drop, accepted), 1)
	const start = "deliveryID := int(nextID.Add(1))\n\t\tdeliveries.Go(func() {\n\t\t\tdefer w.releaseDelivery(quota)"
	if strings.Count(src, start) != 2 {
		return "", errors.New("expected two storm slots")
	}
	for _, v := range []struct{ payload, message, suppress string }{
		{"payload", "nil", "suppress"}, {"message.Data()", "message", "false"},
	} {
		edit := fmt.Sprintf(`deliveryID := int(nextID.Add(1))
 input,_:=decodeDelivery(%s)
 done:=probe.TrackSlot(deliveryID,input.Turn.UUID,input.Turn.SessionUUID,%s,quota!=nil,%s,w.deliverySlots,w.resumesSlots)
 deliveries.Go(func(){
 defer done()
 defer w.releaseDelivery(quota)`, v.payload, v.message, v.suppress)
		src = strings.Replace(src, start, edit, 1)
	}
	return src, nil
}

func (b *bench) probeStormQuota(ctx context.Context, p *stormProof, old, fresh []*stormTurn) error {
	err := poll(ctx, 6*time.Second, func() (bool, error) { return stormHeld(fresh) == len(fresh), nil })
	p.Held = stormHeld(old)
	admitted := stormHeld(fresh)
	b.sim.log.add("quota", "capacity", struct {
		Old   int `json:"old_started"`
		Fresh int `json:"fresh_started"`
	}{p.Held, admitted})
	if err != nil || p.Held != stormLimit || admitted != stormFresh {
		return errors.Join(fmt.Errorf("storm quota: old=%d/%d new=%d/%d", p.Held, stormLimit, admitted, stormFresh), err)
	}
	return nil
}
