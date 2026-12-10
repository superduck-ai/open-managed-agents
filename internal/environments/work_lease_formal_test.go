package environments

import (
	"fmt"
	"math/rand"
	"testing"
)

type formalKeyState struct {
	id         string
	envID      string
	active     bool
	envDeleted bool
	envArchive bool
}

type formalWorkState struct {
	state           string
	claimedBy       string
	claimExpiresAt  int
	ackedAt         int
	startedAt       int
	lastHeartbeatAt int
	heartbeatTTL    int
	secretEpoch     int
	stopRequested   bool
	stoppedAt       int
}

type formalToolCallState struct {
	state           string
	attempt         int
	started         bool
	sideEffectCount int
	ledgerSaved     bool
	reported        bool
}

type formalJointModel struct {
	now         int
	envArchived bool
	envDeleted  bool
	keys        map[string]formalKeyState
	work        formalWorkState
	toolCall    formalToolCallState
	workers     map[string]formalWorkerView
}

type formalWorkerView struct {
	holdingWork   bool
	secretEpoch   int
	lastHeartbeat int
}

func newFormalJointModel() formalJointModel {
	return formalJointModel{
		now: 1,
		keys: map[string]formalKeyState{
			"key_env_a": {id: "key_env_a", envID: "env_a", active: true},
			"key_env_b": {id: "key_env_b", envID: "env_b", active: true},
		},
		work: formalWorkState{
			state:       "queued",
			secretEpoch: 1,
		},
		toolCall: formalToolCallState{
			state: "queued",
		},
		workers: map[string]formalWorkerView{
			"w1": {},
			"w2": {},
			"w3": {},
		},
	}
}

func (m *formalJointModel) canAuthEnvKey(keyID, targetEnv string) bool {
	key, ok := m.keys[keyID]
	if !ok || !key.active || key.envID != targetEnv {
		return false
	}
	if targetEnv == "env_a" && (m.envArchived || m.envDeleted) {
		return false
	}
	return !key.envDeleted && !key.envArchive
}

func (m *formalJointModel) canAuthWorkToken(workerID string) bool {
	view, ok := m.workers[workerID]
	if !ok || !view.holdingWork || view.secretEpoch != m.work.secretEpoch {
		return false
	}
	if m.work.stopRequested || m.work.stoppedAt > 0 {
		return false
	}
	if m.work.state != "starting" && m.work.state != "active" {
		return false
	}
	if m.work.lastHeartbeatAt > 0 && m.work.heartbeatTTL > 0 {
		return m.now < m.work.lastHeartbeatAt+m.work.heartbeatTTL
	}
	if m.work.ackedAt > 0 {
		return m.now < m.work.ackedAt+60
	}
	return m.work.claimExpiresAt > 0 && m.now < m.work.claimExpiresAt
}

func (m *formalJointModel) poll(workerID, keyID string, claimFor int) bool {
	if !m.canAuthEnvKey(keyID, "env_a") {
		return false
	}
	if claimFor <= 0 {
		claimFor = 5
	}
	if m.work.state == "queued" && (m.work.claimExpiresAt == 0 || m.work.claimExpiresAt <= m.now) {
		m.work.claimedBy = workerID
		m.work.claimExpiresAt = m.now + claimFor
		m.work.secretEpoch++
		m.workers[workerID] = formalWorkerView{
			holdingWork:   true,
			secretEpoch:   m.work.secretEpoch,
			lastHeartbeat: m.work.lastHeartbeatAt,
		}
		return true
	}
	reclaimStarting := m.work.state == "starting" && m.work.lastHeartbeatAt == 0 && m.work.ackedAt > 0 && m.work.ackedAt+60 <= m.now
	reclaimActive := m.work.state == "active" && m.work.lastHeartbeatAt > 0 && m.work.lastHeartbeatAt+m.work.heartbeatTTL <= m.now
	if reclaimStarting || reclaimActive {
		m.work.state = "queued"
		m.work.claimedBy = workerID
		m.work.claimExpiresAt = m.now + claimFor
		m.work.ackedAt = 0
		m.work.lastHeartbeatAt = 0
		m.work.heartbeatTTL = 0
		m.work.secretEpoch++
		m.workers[workerID] = formalWorkerView{
			holdingWork:   true,
			secretEpoch:   m.work.secretEpoch,
			lastHeartbeat: 0,
		}
		return true
	}
	return false
}

func (m *formalJointModel) ack(workerID, keyID string) bool {
	if !m.canAuthEnvKey(keyID, "env_a") {
		return false
	}
	view := m.workers[workerID]
	if !view.holdingWork || view.secretEpoch != m.work.secretEpoch {
		return false
	}
	if m.work.state != "queued" && m.work.state != "starting" && m.work.state != "active" {
		return false
	}
	if m.work.state == "queued" {
		m.work.state = "starting"
	}
	if m.work.ackedAt == 0 {
		m.work.ackedAt = m.now
	}
	if m.work.startedAt == 0 {
		m.work.startedAt = m.now
	}
	m.work.claimExpiresAt = 0
	return true
}

func (m *formalJointModel) heartbeat(workerID string, useWorkToken bool, keyID string, ttl int) (bool, bool) {
	if ttl < 5 {
		ttl = 5
	}
	if ttl > 300 {
		ttl = 300
	}
	if useWorkToken {
		if !m.canAuthWorkToken(workerID) {
			return false, false
		}
	} else if !m.canAuthEnvKey(keyID, "env_a") {
		return false, false
	}
	view := m.workers[workerID]
	if view.lastHeartbeat != m.work.lastHeartbeatAt {
		return false, false
	}
	if m.work.state == "stopped" || m.work.state == "stopping" {
		return true, false
	}
	if m.work.state == "queued" || m.work.state == "starting" {
		m.work.state = "active"
	}
	if m.work.ackedAt == 0 {
		m.work.ackedAt = m.now
	}
	if m.work.startedAt == 0 {
		m.work.startedAt = m.now
	}
	m.work.claimExpiresAt = 0
	m.work.lastHeartbeatAt = m.now
	m.work.heartbeatTTL = ttl
	view.lastHeartbeat = m.now
	m.workers[workerID] = view
	return true, true
}

func (m *formalJointModel) stop(force bool) {
	m.work.stopRequested = true
	if m.work.state == "stopped" {
		return
	}
	if force {
		m.work.state = "stopped"
		if m.work.stoppedAt == 0 {
			m.work.stoppedAt = m.now
		}
		return
	}
	m.work.state = "stopping"
}

func (m *formalJointModel) executeTool(workerID string) bool {
	if !m.canAuthWorkToken(workerID) {
		return false
	}
	if m.toolCall.reported {
		return true
	}
	if !m.toolCall.ledgerSaved {
		if !m.toolCall.started {
			m.toolCall.attempt++
			m.toolCall.started = true
			m.toolCall.state = "running"
			m.toolCall.sideEffectCount++
		}
		m.toolCall.ledgerSaved = true
	}
	m.toolCall.state = "completed"
	m.toolCall.reported = true
	return true
}

func (m *formalJointModel) checkInvariants() error {
	if m.work.state == "active" && (m.work.ackedAt == 0 || m.work.startedAt == 0) {
		return fmt.Errorf("active work missing acknowledged_at/started_at: %+v", m.work)
	}
	if m.work.state == "stopped" && m.work.stoppedAt == 0 {
		return fmt.Errorf("stopped work missing stopped_at: %+v", m.work)
	}
	if m.work.stoppedAt > 0 && m.work.state != "stopped" {
		return fmt.Errorf("terminal state regressed from stopped to %q", m.work.state)
	}
	activeWorkTokenHolders := 0
	for id := range m.workers {
		if m.canAuthWorkToken(id) {
			activeWorkTokenHolders++
		}
	}
	if activeWorkTokenHolders > 1 {
		return fmt.Errorf("split-brain: %d workers hold valid work tokens concurrently", activeWorkTokenHolders)
	}
	if m.toolCall.sideEffectCount > 1 {
		return fmt.Errorf("idempotency violated: tool executed %d times", m.toolCall.sideEffectCount)
	}
	if m.canAuthEnvKey("key_env_b", "env_a") {
		return fmt.Errorf("cross-environment key authorization succeeded")
	}
	if (m.envArchived || m.envDeleted) && m.canAuthEnvKey("key_env_a", "env_a") {
		return fmt.Errorf("archived or deleted environment still accepts key")
	}
	return nil
}

func TestWorkLeaseAndAuthFormalModelChecking(t *testing.T) {
	t.Parallel()

	workerIDs := []string{"w1", "w2", "w3"}
	keyIDs := []string{"key_env_a", "key_env_b"}

	for seed := int64(1); seed <= 200; seed++ {
		rng := rand.New(rand.NewSource(seed))
		model := newFormalJointModel()
		for step := range 80 {
			workerID := workerIDs[rng.Intn(len(workerIDs))]
			keyID := keyIDs[rng.Intn(len(keyIDs))]
			switch rng.Intn(10) {
			case 0, 1:
				model.poll(workerID, keyID, 5)
			case 2:
				model.ack(workerID, keyID)
			case 3, 4:
				model.heartbeat(workerID, rng.Intn(2) == 0, keyID, 5+rng.Intn(15))
			case 5:
				model.executeTool(workerID)
			case 6:
				model.now += 1 + rng.Intn(25)
			case 7:
				if rng.Intn(5) == 0 {
					model.stop(rng.Intn(2) == 0)
				}
			case 8:
				if rng.Intn(10) == 0 {
					k := model.keys["key_env_a"]
					k.active = false
					model.keys["key_env_a"] = k
				}
			case 9:
				if rng.Intn(12) == 0 {
					model.envArchived = true
				}
			}
			if err := model.checkInvariants(); err != nil {
				t.Fatalf("seed=%d step=%d invariant violated: %v", seed, step, err)
			}
		}
	}
}

func TestWorkLeaseCounterexampleRegressions(t *testing.T) {
	t.Parallel()

	t.Run("stopped state cannot regress to stopping", func(t *testing.T) {
		m := newFormalJointModel()
		m.poll("w1", "key_env_a", 5)
		m.ack("w1", "key_env_a")
		m.stop(true)
		stoppedAt := m.work.stoppedAt
		m.now += 10
		m.stop(false)
		if m.work.state != "stopped" || m.work.stoppedAt != stoppedAt {
			t.Fatalf("stopped regressed: state=%q stoppedAt=%d want %d", m.work.state, m.work.stoppedAt, stoppedAt)
		}
		if err := m.checkInvariants(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("reclaim after kill-9 rotates secret and fences old worker", func(t *testing.T) {
		m := newFormalJointModel()
		if !m.poll("w1", "key_env_a", 5) || !m.ack("w1", "key_env_a") {
			t.Fatal("w1 claim/ack failed")
		}
		ok, extended := m.heartbeat("w1", true, "", 10)
		if !ok || !extended {
			t.Fatal("w1 heartbeat failed")
		}
		if m.poll("w2", "key_env_a", 5) {
			t.Fatal("w2 should not preempt live lease")
		}
		m.now += 12
		if !m.poll("w2", "key_env_a", 5) {
			t.Fatal("w2 failed to reclaim expired work")
		}
		if m.canAuthWorkToken("w1") {
			t.Fatal("old worker token was not fenced after reclaim")
		}
		if !m.ack("w2", "key_env_a") {
			t.Fatal("w2 ack after reclaim failed")
		}
		if ok, _ := m.heartbeat("w1", false, "key_env_a", 10); ok {
			t.Fatal("stale worker CAS heartbeat should fail")
		}
		if ok, extended := m.heartbeat("w2", true, "", 10); !ok || !extended {
			t.Fatal("w2 heartbeat after reclaim failed")
		}
		if err := m.checkInvariants(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("queued claim timeout reclaim rotates secret and prevents multi-worker split-brain", func(t *testing.T) {
		m := newFormalJointModel()
		if !m.poll("w1", "key_env_a", 5) {
			t.Fatal("w1 initial poll failed")
		}
		m.now += 6
		if !m.poll("w2", "key_env_a", 5) {
			t.Fatal("w2 reclaim after queued claim timeout failed")
		}
		if !m.ack("w2", "key_env_a") {
			t.Fatal("w2 ack failed")
		}
		if m.canAuthWorkToken("w1") {
			t.Fatal("stale w1 work token remained valid after w2 took over")
		}
		if !m.canAuthWorkToken("w2") {
			t.Fatal("w2 work token should be valid")
		}
		if err := m.checkInvariants(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("stopped work heartbeat returns lease_extended=false without mutating timestamp", func(t *testing.T) {
		m := newFormalJointModel()
		m.poll("w1", "key_env_a", 5)
		m.ack("w1", "key_env_a")
		m.heartbeat("w1", false, "key_env_a", 10)
		before := m.work.lastHeartbeatAt
		m.stop(true)
		m.now += 5
		ok, extended := m.heartbeat("w1", false, "key_env_a", 10)
		if !ok || extended {
			t.Fatalf("heartbeat on stopped work = (%v, %v), want (true, false)", ok, extended)
		}
		if m.work.lastHeartbeatAt != before {
			t.Fatalf("stopped work lastHeartbeatAt mutated from %d to %d", before, m.work.lastHeartbeatAt)
		}
	})
}
