package main

import (
	"errors"
	"fmt"
	"time"
)

const wireActivity = `SELECT json_build_object('stamp',(extract(epoch from clock_timestamp())*1000000)::bigint,
 'backends',coalesce(json_object_agg(pid,
 CASE WHEN state like 'idle in transaction%' THEN 'idle-tx'
 ELSE CASE WHEN lower(query)='commit' THEN 'commit/' ELSE 'sql/' END ||
 coalesce(wait_event_type||'/'||wait_event,'active') END),'{}'::json))` + clients + `
 AND (state='active' OR state like 'idle in transaction%')`

func wireScript(p *localityReport) string {
	return fmt.Sprintf("%s\n\\watch i=0.01 c=%d\n", wireActivity, 400+100*p.Sessions*p.Rounds/p.Rate)
}

func (b *bench) recordWireActivity(m *waitProbe, p *localityReport) error {
	<-m.done
	if m.err != nil {
		return m.err
	}
	if len(m.points) < 2 || m.points[0].At.After(p.Start) || m.points[len(m.points)-1].At.Before(p.Start.Add(time.Second*time.Duration(p.Sessions*p.Rounds)/time.Duration(p.Rate))) {
		return errors.New("incomplete backend sampling window")
	}
	for _, sample := range m.points {
		b.sim.log.add("pg-backends", "cluster", sample)
	}
	return nil
}
