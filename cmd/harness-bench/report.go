package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

var faults = []string{"F01", "F02", "F03", "F04", "F05", "F07", "during-handoff", "after-lease"}

var v3Cases = []string{"F12-before", "F12-after", "F13", "failback-corrupt", stickyRecovery, "nats-election", "pg-disconnect", "scale", "rolling"}

var v2Cases = []string{"F08", "F08-deny", "F09", "F09-idempotent", "F10", "F11", "F11-completed", "failback-l1", "failback-l2", "rate-limit", "exhausted", "F06"}

func known(name string) bool {
	return claimWindowCase(name) || drainCase(name) || slices.Contains(faults, name) || slices.Contains(v2Cases, name) || slices.Contains(v3Cases, name) || name == "baseline"
}
func v2Task(id, name string) plan {
	turns := 1
	switch name {
	case stickyRecovery:
		turns = 3
	case "failback-corrupt", "failback-l1", "failback-l2":
		turns = 4
	case "F12-before", "F12-after", "F11", "F11-completed", drainDirect, drainDirectTimeout, repeatDirect:
		turns = 2
	}
	p := task(id, name, turns)
	if name == "F11" {
		p.Expected[0] = ""
		p.Expected[1] = fmt.Sprintf("OK-%.8x", sha256.Sum256([]byte(p.Inputs[1])))
	}
	if name == "exhausted" {
		p.Expected = nil
	}
	return p
}

type suite struct {
	Sessions               int
	Locality               *localityReport
	StormPressure          bool
	StormSnapshotInBarrier bool
	Rate                   int
	Traffic                *trafficReport
	KVCache                *kvCacheSummary
	Rounds                 int
	RecoveryOnly           bool
	Strategy               string
	ConvergedAt            *time.Time
	Duration, Interval     time.Duration
	Samples                []resources
	MCPPreflight           bool
	Profile                string
	Seed                   uint64
	Shards                 int
	ShardIndex             int
	PrebuiltDir            string
	ShardRuns              []shardSummary
	Tasks                  []plan
	Results                []outcome
}
type outcome struct {
	Withheld                string              `json:"withheld,omitempty"`
	Writer                  *commitWriter       `json:"-"`
	Storm                   *stormProof         `json:"storm,omitempty"`
	Accepted                *acceptedProof      `json:"accepted,omitempty"`
	Webhook                 *hookProof          `json:"webhook,omitempty"`
	Compact                 *compactProof       `json:"compaction,omitempty"`
	Batch                   *batchProof         `json:"batch,omitempty"`
	Sandbox                 *sandboxProof       `json:"sandbox,omitempty"`
	ToolLoss                *toolLossProof      `json:"tool_loss,omitempty"`
	Loss                    *lossProof          `json:"loss,omitempty"`
	Outage                  *outageStats        `json:"outage,omitempty"`
	Infra                   *infraProof         `json:"infra,omitempty"`
	Partition               *partitionProof     `json:"partition,omitempty"`
	APIFailover             *apiFailoverProof   `json:"api_failover,omitempty"`
	OOM                     *oomProof           `json:"oom,omitempty"`
	NetChaos                *netChaosProof      `json:"net_chaos,omitempty"`
	LongCompaction          *longCompactProof   `json:"long_compaction,omitempty"`
	RealSandbox             *realSandboxProof   `json:"real_sandbox,omitempty"`
	ProviderChaos           *providerChaosProof `json:"provider_chaos,omitempty"`
	ChaosLoad               *chaosLoadProof     `json:"chaos_load,omitempty"`
	Publications            publications        `json:"-"`
	VerifiedAt              time.Time           `json:"-"`
	Handoffs                int                 `json:"-"`
	SubmittedAt, AcceptedAt time.Time           `json:"-"`
	Crashes                 []crashStep         `json:"crashes,omitempty"`
	Replacements            []replacement       `json:"replacements,omitempty"`
	Phases                  *phases             `json:"phases,omitempty"`
	CanaryMS                []int64             `json:"canary_ms,omitempty"`
	Parallel                *parallelProof      `json:"parallel,omitempty"`
	ID                      string              `json:"ID"`
	Fault                   string              `json:"Fault"`
	Failure                 string              `json:"Failure"`
	FirstClaimRedelivered   int                 `json:"FirstClaimRedelivered"`
	Hit                     bool                `json:"Hit"`
	DurationMS              int64               `json:"DurationMS"`
	RecoveryMS              int64               `json:"RecoveryMS"`
}
type ledger struct {
	dir string
	mu  sync.Mutex
	err error
}

func (l *ledger) fail(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.err = errors.Join(l.err, err)
}
func (l *ledger) add(name, id string, data any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.OpenFile(filepath.Join(l.dir, name+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err == nil {
		err = json.NewEncoder(f).Encode(struct {
			At   time.Time `json:"At"`
			ID   string    `json:"ID"`
			Data any       `json:"Data"`
		}{time.Now(), id, data})
		err = errors.Join(err, f.Close())
	}
	l.err = errors.Join(l.err, err)
}

func (s *suite) checkParseFlags(flags *flag.FlagSet, command, timing, scenario string) error {
	if s.StormSnapshotInBarrier && s.Profile != stormProfile {
		return errors.New("--storm-snapshot-in-barrier requires storm")
	}
	if s.StormPressure && (s.Profile != stormLoadProfile || s.Rate == 0 || s.Rate > 20) {
		return errors.New("--storm-pressure requires storm-load and --rps 1..20")
	}
	if s.Profile != localityProfile && s.Profile != perfMatrixProfile && s.Sessions != 0 {
		return errors.New("--sessions requires locality")
	}
	if err := s.checkRounds(flags, command, scenario); err != nil {
		return err
	}
	if err := s.checkShards(command, scenario); err != nil {
		return err
	}
	if timing != "prod-timing" || flags.NArg() != 0 {
		return errors.New("unsupported timing or arguments")
	}
	if s.Profile != "soak" || command != "run" {
		invalid := false
		flags.Visit(func(f *flag.Flag) {
			if f.Name == "duration" || f.Name == "interval" {
				invalid = true
			}
		})
		if invalid {
			return errors.New("duration and interval require run --profile soak")
		}
		s.Duration, s.Interval = 0, 0
	}
	if command != "run" && (s.Strategy != "production" || s.RecoveryOnly) {
		return errors.New("experimental strategies require run --case")
	}
	return nil
}

func parse(args []string) (*suite, error) {
	s := &suite{Duration: 24 * time.Hour, Interval: 10 * time.Second, Shards: 1, ShardIndex: -1}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.BoolVar(&s.RecoveryOnly, "recovery-only", false, "targeted F12 without independent sessions")
	flags.StringVar(&s.Strategy, "strategy", "production", "production, combined, quorum, jetstream-full or pg-failover (infra-load), direct (settlement or ledger), global-only, rotate, scale-migration, redis-outage, redis-slow, redis-blackhole, redis-crash, redis-cold-start, sticky-trace, sticky-pg, sticky-ack, sticky-stall, runtime-base, runtime-cpu, runtime-gc, runtime-queue, wire-base, wire-cpu, wire-long, wire-lock or wire-lock-long (locality), quota-loss or quota-pair (storm), coalesce or api-only (rolling load or fixed-rate storm-load), fixed shutdown delay, release-timeout, lease-tail, immediate or confirmed-exit (sticky-recovery, storm, storm-load, rolling)")
	flags.StringVar(&s.Profile, "profile", "smoke", "smoke, locality, storm, storm-load, accepted, standard, release, v2, v3, rolling, crash, partition, infra, infra-load, api-failover, oom, net-chaos, chaos-load, long-compaction, real-sandbox, provider-chaos, ledger, ledger-priced, settlement, response-loss, tool-loss, sandbox-loss, sandbox-cancel, sandbox-batch, compaction, compact-chain, compact-commit, sse-recovery, webhook or soak")
	flags.BoolVar(&s.StormSnapshotInBarrier, "storm-snapshot-in-barrier", false, "storm control run: sample PG before releasing new turns instead of after their ACKs")
	flags.BoolVar(&s.StormPressure, "storm-pressure", false, "ten-minute fixed-rate storm-load with alternating Worker query delay and pool contention")
	flags.IntVar(&s.Rate, "rps", 0, "turns per second for locality, sessions per second during rolling, crash, infra-load or one 60s storm-load stage")
	flags.IntVar(&s.Sessions, "sessions", 0, "locality session count (default 9000 divided by rounds)")
	flags.IntVar(&s.Rounds, "rounds", 10, "turns per session for locality, rotations for rolling or four-case cycles for crash")
	flags.Uint64Var(&s.Seed, "seed", 42, "plan seed")
	flags.IntVar(&s.Shards, "shards", 1, "parallel isolated stacks for release")
	flags.IntVar(&s.ShardIndex, "shard-index", -1, "zero-based shard index")
	flags.StringVar(&s.PrebuiltDir, "prebuilt-dir", "", "directory containing prebuilt overlay binaries")
	flags.DurationVar(&s.Duration, "duration", s.Duration, "soak duration (default 24h)")
	flags.DurationVar(&s.Interval, "interval", s.Interval, "soak start interval (default 10s)")
	timing := flags.String("timing", "prod-timing", "prod-timing")
	scenario := flags.String("case", "", "case ID for replay or comma-separated fault windows")
	rest := args[1:]
	if args[0] == "replay" && len(rest) > 0 {
		rest = rest[1:]
	}
	if err := flags.Parse(rest); err != nil {
		return nil, err
	}
	if err := s.checkParseFlags(flags, args[0], *timing, *scenario); err != nil {
		return nil, err
	}
	switch args[0] {
	case "doctor":
		s.Profile = "doctor"
		return s, nil
	case "replay":
		if len(args) < 3 || !regexp.MustCompile("^[0-9a-f]{32}$").MatchString(args[1]) {
			return nil, errors.New("expected replay RUN --case ID")
		}
		p, err := replay(filepath.Join(root, args[1], "tasks.jsonl"), *scenario)
		s.Profile = "replay"
		s.Tasks = []plan{p}
		return s, err
	case "run":
	default:
		return nil, errors.New("unknown command")
	}
	if s.Profile == perfMatrixProfile {
		return s.perfMatrixPlan()
	}
	if s.Profile == localityProfile {
		return s.localityPlan()
	}
	return s.buildPlan(*scenario)
}

func (s *suite) fixedCases() []string {
	switch s.Profile {
	case stormProfile, stormLoadProfile:
		return []string{s.Profile}
	case acceptedProfile:
		return acceptedCases
	case hookProfile:
		return hookCases
	case "compaction", "compact-chain":
		return compactCases
	case compactCommit, sseProfile:
		return []string{compactCommit}
	case "sandbox-batch":
		return batchCases
	case "sandbox-cancel":
		return sandboxCancelCases
	case "sandbox-loss":
		return sandboxCases
	case "tool-loss":
		return toolLossCases
	case ledgerProfile, pricedProfile:
		return ledgerCases
	case settlementProfile:
		return settlementCases
	case "response-loss":
		return lossCases
	case "infra-load":
		if s.quorum() {
			return []string{quorumFault}
		}
		if s.streamFull() {
			return []string{streamFullFault}
		}
		if s.pgFailover() {
			return []string{pgFailoverFault}
		}
		if s.combined() {
			return combinedCases
		}
		return outageCases
	case apiFailoverProfile:
		return []string{apiFailoverProfile}
	case oomProfile:
		return []string{oomProfile}
	case netChaosProfile:
		return []string{netChaosProfile}
	case chaosLoadProfile:
		return []string{chaosLoadProfile}
	case longCompactionProfile:
		return []string{longCompactionProfile}
	case realSandboxProfile:
		return []string{realSandboxProfile}
	case providerChaosProfile:
		return []string{providerChaosProfile}
	case "infra":
		return infraCases
	case "partition":
		return partitionCases
	}
	return nil
}

func (s *suite) planSize(scenario string) (int, int, error) {
	if cases := s.fixedCases(); cases != nil {
		if scenario != "" || !s.fixedStrategy() || s.RecoveryOnly {
			return 0, 0, fmt.Errorf("%s requires a supported strategy without --case or --recovery-only", s.Profile)
		}
		return len(cases), 1, nil
	}
	count, n := 12, 1
	switch s.Profile {
	case "soak":
		if scenario != "" || s.Duration > 72*time.Hour || s.Duration < time.Second || s.Interval < time.Second || s.Interval > s.Duration {
			return 0, 0, errors.New("invalid soak schedule")
		}
		count = int((s.Duration-1)/s.Interval) + 1
	case "crash":
		count = s.Rounds * len(crashCases)
	case "rolling":
		count = s.Rounds
	case "v3":
		count = len(v3Cases)
	case "v2":
		count = len(v2Cases)
	case "standard":
		count, n = 200, 16
	case "release":
		count, n = 10000, 300
	case "smoke":
	default:
		return 0, 0, errors.New("invalid profile")
	}
	return count, n, nil
}

func (s *suite) buildPlan(scenario string) (*suite, error) {
	rng := rand.New(rand.NewPCG(s.Seed, 17))
	count, n, err := s.planSize(scenario)
	if err != nil {
		return nil, err
	}
	selected := strings.Split(scenario, ",")
	if scenario != "" {
		if slices.ContainsFunc(selected, func(name string) bool { return !known(name) }) {
			return nil, errors.New("unknown case")
		}
		s.Profile = "targeted"
		count = len(selected)
	}
	fixed := s.fixedCases()
	for i := 0; i < count; i++ {
		fault, turns := "baseline", 1+2*(i%2)
		switch {
		case s.Profile == "soak":
			turns = 1
		case fixed != nil:
			fault, turns = fixed[i], 1
			if s.Profile == acceptedProfile {
				turns = 2
			}
		case s.Profile == "crash":
			fault, turns = crashCases[i%len(crashCases)], 1
		case s.Profile == "rolling":
			fault = "rolling"
		case s.Profile == "v3":
			fault = v3Cases[i]
		case s.Profile == "v2":
			fault = v2Cases[i]
		case scenario != "":
			fault, turns = selected[i], 3
		case i == 0 && n == 1:
			fault, turns = "F05", 3
		case i < n:
			fault = faults[(i/2)%len(faults)]
		}
		id := fmt.Sprintf("%016x", rng.Uint64())
		p := task(id, fault, turns)
		if s.chainProfile() {
			p = chainTask(id, fault)
		} else if s.Profile == "compaction" {
			p = compactTask(id, fault)
		}
		if claimWindowCase(fault) || drainCase(fault) || slices.Contains(v2Cases, fault) || slices.Contains(v3Cases, fault) {
			p = v2Task(id, fault)
		}
		s.Tasks = append(s.Tasks, p)
	}
	if err := s.checkStrategy(); err != nil {
		return nil, err
	}
	if s.Shards > 1 && s.ShardIndex >= 0 {
		s.Tasks = shardTasks(s.Tasks, s.ShardIndex, s.Shards)
	}
	return s, nil
}

func (s *suite) checkConfirmedExit() error {
	if !s.RecoveryOnly && (s.stormProfileEnabled() || s.Profile == "rolling") {
		return nil
	}
	if s.Profile != "targeted" || len(s.Tasks) != 1 || s.Tasks[0].Fault != stickyRecovery || s.RecoveryOnly {
		return errors.New("confirmed-exit requires one targeted sticky-recovery case")
	}
	return nil
}

func (s *suite) checkStrategy() error {
	if s.Profile == stormProfile && quotaFault(s.Strategy) && !s.RecoveryOnly {
		return nil
	}
	if s.Strategy == confirmedExit {
		return s.checkConfirmedExit()
	}
	if (s.Profile == "rolling" || s.Profile == stormLoadProfile) && s.rollingStrategy() {
		return nil
	}
	if s.RecoveryOnly && slices.ContainsFunc(s.Tasks, func(p plan) bool { return !strings.HasPrefix(p.Fault, "F12-") }) {
		return errors.New("recovery-only requires targeted F12 cases")
	}
	if err := s.validateTaskStrategies(); err != nil {
		return err
	}
	if (s.Profile == apiFailoverProfile || s.Profile == oomProfile || s.Profile == netChaosProfile || s.Profile == chaosLoadProfile || s.Profile == longCompactionProfile || s.Profile == realSandboxProfile || s.Profile == providerChaosProfile) && s.Strategy != "production" {
		return fmt.Errorf("%s requires production strategy", s.Profile)
	}
	if s.fixedStrategy() || s.Strategy == "fixed" {
		return nil
	}
	for _, p := range s.Tasks {
		if s.Strategy == "lease-tail" && (p.Fault == "F12-before" || p.Fault == "F12-after") || (s.Strategy == "immediate" || s.Strategy == "release-timeout") && p.Fault == "graceful" {
			continue
		}
		return errors.New("use lease-tail with F12 cases or immediate/release-timeout with graceful")
	}
	return nil
}

func (s *suite) validateTaskStrategies() error {
	for _, p := range s.Tasks {
		if p.Fault != s.Tasks[0].Fault && (claimWindowCase(p.Fault) || claimWindowCase(s.Tasks[0].Fault)) {
			return errors.New("claim windows require separate runs")
		}
		if p.Fault == "claim-committed" && s.Strategy != "production" {
			return errors.New("claim-committed requires production")
		}
	}
	return nil
}

func replay(path, id string) (plan, error) {
	f, err := os.Open(path)
	if err != nil {
		return plan{}, err
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		var p plan
		if err = json.Unmarshal(scan.Bytes(), &p); err != nil {
			return p, err
		}
		if p.ID != id {
			continue
		}
		if !known(p.Fault) || p.Turns < 1 || p.Turns > 4 {
			return p, errors.New("invalid case")
		}
		want := task(id, p.Fault, p.Turns)
		if claimWindowCase(p.Fault) || drainCase(p.Fault) || slices.Contains(v2Cases, p.Fault) || slices.Contains(v3Cases, p.Fault) {
			want = v2Task(id, p.Fault)
		} else if p.Turns != 1 && p.Turns != 3 {
			return p, errors.New("invalid turns")
		}
		if !regexp.MustCompile("^[0-9a-f]{16}$").MatchString(id) || !reflect.DeepEqual(p, want) {
			return p, errors.New("invalid plan")
		}
		return p, nil
	}
	return plan{}, errors.Join(scan.Err(), errors.New("case not found"))
}

func (s *suite) validateProfile() error {
	switch s.Profile {
	case acceptedProfile:
		return s.checkAccepted()
	case hookProfile:
		return s.checkHooks()
	case "sandbox-loss":
		return s.checkSandbox()
	case "sandbox-cancel":
		return s.checkSandboxCancel()
	case "sandbox-batch":
		return s.checkBatches()
	case "compaction", "compact-chain", compactCommit, sseProfile:
		return s.checkCompact()
	case "tool-loss":
		return s.checkToolLoss()
	case ledgerProfile, pricedProfile, settlementProfile:
		return s.checkSettlement()
	case "response-loss":
		return s.checkLoss()
	case "infra-load":
		return s.checkOutages()
	case "infra":
		return s.checkInfra()
	case "partition":
		return s.checkPartitions()
	case "crash":
		return s.validateCrashes()
	case "rolling":
		return s.validateRotations()
	case apiFailoverProfile:
		return s.checkAPIFailover()
	case oomProfile:
		return s.checkOOM()
	case netChaosProfile:
		return s.checkNetChaos()
	case chaosLoadProfile:
		return s.checkChaosLoad()
	case longCompactionProfile:
		return s.checkLongCompaction()
	case realSandboxProfile:
		return s.checkRealSandbox()
	case providerChaosProfile:
		return s.checkProviderChaos()
	}
	return nil
}

func (p phases) validStickyRoutes() bool {
	return p.DirectClaims == 2 && p.GlobalClaims == 2 && p.RecoveryClaims == 1 && p.RecoveryReceived != nil
}

func (s *suite) validate() error {
	if err := s.validateProfile(); err != nil {
		return err
	}
	if len(s.Tasks) != len(s.Results) {
		return fmt.Errorf("incomplete suite: %d/%d", len(s.Results), len(s.Tasks))
	}
	for i, r := range s.Results {
		p := s.Tasks[i]
		if slices.Contains(v3Cases, p.Fault) {
			want := 1
			if s.RecoveryOnly {
				want = 0
			}
			if p.Fault == "rolling" {
				if !r.validRolling() {
					return fmt.Errorf("%s incomplete rolling evidence", p.ID)
				}
				want = 3
			}
			if len(r.CanaryMS) != want {
				return fmt.Errorf("%s missing independent sessions", p.ID)
			}
		}
		if p.Fault == stickyRecovery || claimWindowCase(p.Fault) || p.Fault == "graceful" || p.Fault == drainDirectTimeout || strings.HasPrefix(p.Fault, "F12-") {
			if !r.Phases.validTakeover() {
				return fmt.Errorf("%s missing ordered takeover evidence", p.ID)
			}
			if s.Strategy == "lease-tail" && r.Phases.TailApplied == 0 {
				return fmt.Errorf("%s no shortened retry observed", p.ID)
			}
		}
		if p.Fault == stickyRecovery && !r.Phases.validStickyRoutes() {
			return fmt.Errorf("%s invalid sticky recovery routes", p.ID)
		}
		if p.Fault == "F10" && !r.Parallel.valid() {
			return fmt.Errorf("%s missing F10 concurrency evidence", p.ID)
		}
		if (p.Fault == stormProfile || p.Fault == stormLoadProfile) && !r.Storm.validProfile(p.Fault, s.Rate, s.StormPressure) {
			return errors.New("missing storm evidence")
		}
		if p.ID != r.ID || p.Fault != r.Fault || r.Failure != "" || r.Hit != (p.Fault != "baseline") {
			return fmt.Errorf("missing or inconsistent evidence for %s", p.ID)
		}
	}
	return nil
}

type sample struct {
	Count                      int
	P50MS, P95MS, P99MS, MaxMS int64
}

func summarize(values []int64) sample {
	slices.Sort(values)
	n := len(values)
	return sample{n, values[(n*50-1)/100], values[(n*95-1)/100], values[(n*99-1)/100], values[n-1]}
}

func report(dir string, s *suite, d time.Duration, runErr, cleanup error) error {
	status, reason := "passed", ""
	if runErr != nil {
		status = "failed"
		reason = runErr.Error()
	}
	hits, passed := 0, 0
	groups := map[string][]int64{}
	for _, r := range s.Results {
		if r.Hit {
			hits++
		}
		if r.Failure != "" {
			continue
		}
		passed++
		if r.Hit {
			groups[r.Fault] = append(groups[r.Fault], r.RecoveryMS)
		}
	}
	if s.Locality != nil && s.Locality.Redis != nil && s.Locality.Redis.validWindow() {
		hits++
	}
	body := fmt.Sprintf("# Harness benchmark · %s\n\n%s / %s / 3 NATS / 3 Harness Workers\n\n%d of %d cases passed, %d confirmed faults, elapsed %s.\n", status, s.Profile, s.benchTiming(), passed, len(s.Tasks), hits, d.Round(time.Millisecond))
	if s.Profile == "soak" {
		body += fmt.Sprintf("\nScheduled %s at one session per %s. Completed 24–72h soak: %t.\n", s.Duration, s.Interval, runErr == nil && s.Duration >= 24*time.Hour)
	}
	body += s.rollingReport() + s.apiFailoverReport() + s.oomReport() + s.netChaosReport() + s.chaosLoadReport() + s.longCompactionReport() + s.realSandboxReport() + s.providerChaosReport() + s.releaseShardsReport() + s.crashReport() + s.partitionReport() + s.infraReport() + s.outageReport() + s.lossReport() + s.settlementReport() + s.ledgerReport() + s.toolLossReport() + s.sandboxReport() + s.cancelReport() + s.batchReport() + s.compactReport() + s.hookReport() + s.acceptedReport() + s.stormReport()
	if s.Traffic != nil {
		body += s.Traffic.markdown()
		body += s.capacityMarkdown()
	}
	body += s.KVCache.markdown()
	if s.Locality != nil {
		body += s.Locality.markdown()
	}
	if len(s.Samples) > 1 {
		first, last := s.Samples[0], s.Samples[len(s.Samples)-1]
		body += fmt.Sprintf("\nWorker RSS (KiB) %d → %d, PG connections %d → %d, final queue bytes %d.\n", first.WorkerRSSKiB, last.WorkerRSSKiB, first.PGConnections, last.PGConnections, last.QueueBytes)
	}
	if len(s.Samples) > 0 {
		body += fmt.Sprintf("\nResource samples: %d (resources.jsonl).\n", len(s.Samples))
	}
	if s.MCPPreflight {
		body += "\nMCP preflight passed with a real Tool Worker.\n"
	}
	stats := map[string]sample{}
	for _, point := range slices.Concat(faults, v2Cases, v3Cases, []string{"graceful", drainGlobal, drainDirect, drainDirectTimeout, repeatDirect, repeatGlobal, "claim-cancel", "claim-committed", "pg-restart", "redis-unavailable"}) {
		values := groups[point]
		if len(values) == 0 {
			continue
		}
		stats[point] = summarize(values)
		if len(values) > 20 {
			st := stats[point]
			body += fmt.Sprintf("\n- %s · %d samples · P50=%dms P95=%dms P99=%dms Max=%dms", point, st.Count, st.P50MS, st.P95MS, st.P99MS, st.MaxMS)
		} else {
			body += fmt.Sprintf("\n- %s · successful recovery times in ms %v", point, values)
		}
	}
	for _, r := range s.Results {
		if len(r.CanaryMS) > 0 {
			body += fmt.Sprintf("\n- %s · independent sessions in ms %v", r.Fault, r.CanaryMS)
		}
		if r.Parallel.valid() {
			body += fmt.Sprintf("\n- F10 · %s · both lookups in flight before A returned, B held through worker stop", r.ID)
		}
		if r.FirstClaimRedelivered > 0 {
			body += fmt.Sprintf("\n- %s · %d rounds first claimed on redelivery", r.Fault, r.FirstClaimRedelivered)
		}
	}
	body += s.phaseReport()
	if reason != "" {
		body += "\n\n" + reason
	}
	body += "\n"
	fmt.Print(body)
	return errors.Join(writeJSON(filepath.Join(dir, "report.json"), map[string]any{"locality": s.Locality, "traffic": s.Traffic, "kv_cache": s.KVCache, "shards": s.ShardRuns, "mcp_preflight_passed": s.MCPPreflight, "status": status, "strategy": s.Strategy, "recovery_only": s.RecoveryOnly, "converged_at": s.ConvergedAt, "profile": s.Profile, "duration_target_ms": s.Duration.Milliseconds(), "interval_ms": s.Interval.Milliseconds(), "resource_samples": len(s.Samples), "planned": len(s.Tasks), "passed": passed, "hits": hits, "results": s.Results, "recovery": stats, "cleanup_ok": cleanup == nil, "error": reason, "duration_ms": d.Milliseconds()}), os.WriteFile(filepath.Join(dir, "report.md"), []byte(body), 0600))
}
