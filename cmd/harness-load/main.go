package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type RunConfig struct {
	Profile      string
	Mode         string
	Lane         string
	Workers      int
	Slots        int
	Sources      int
	Share        int
	Warmup       time.Duration
	Duration     time.Duration
	Drain        time.Duration
	RollStart    time.Duration
	RollStep     time.Duration
	ShortDur     time.Duration
	MediumDur    time.Duration
	LongDur      time.Duration
	RedisAddr    string
	OutDir       string
	BaselinePath string
	CheckGate    bool
}

func defaultProfileConfig(profile string) (RunConfig, error) {
	switch profile {
	case "quick":
		return RunConfig{
			Profile:   "quick",
			Workers:   4,
			Slots:     64,
			Sources:   260,
			Share:     95,
			Warmup:    2 * time.Second,
			Duration:  16 * time.Second,
			Drain:     1 * time.Second,
			RollStart: 1 * time.Second,
			RollStep:  4 * time.Second,
			ShortDur:  100 * time.Millisecond,
			MediumDur: 1200 * time.Millisecond,
			LongDur:   2500 * time.Millisecond,
		}, nil
	case "full":
		return RunConfig{
			Profile:   "full",
			Workers:   4,
			Slots:     64,
			Sources:   520,
			Share:     95,
			Warmup:    6 * time.Second,
			Duration:  60 * time.Second,
			Drain:     1 * time.Second,
			RollStart: 7 * time.Second,
			RollStep:  11 * time.Second,
			ShortDur:  250 * time.Millisecond,
			MediumDur: 5 * time.Second,
			LongDur:   30 * time.Second,
		}, nil
	default:
		return RunConfig{}, fmt.Errorf("unknown profile %q (want quick or full)", profile)
	}
}

func main() {
	workerMode := flag.Bool("worker", false, "run worker child process")
	workerNATS := flag.String("worker-nats", "", "NATS URL for worker child")
	workerHTTP := flag.String("worker-http", "", "HTTP affinity server URL for worker child")
	workerID := flag.String("worker-id", "", "worker ID")
	workerInc := flag.String("worker-inc", "", "worker incarnation")

	profile := flag.String("profile", "quick", "load profile: quick or full")
	mode := flag.String("mode", "all", "load mode: steady, roll, or all")
	lane := flag.String("lane", "mixed", "resume lane mode: mixed, same, or legacy")
	workers := flag.Int("workers", 0, "worker process count override")
	slots := flag.Int("slots", 0, "per-worker concurrency slot limit override")
	sources := flag.Int("sources", 0, "concurrent source count override")
	share := flag.Int("share", -1, "resume percentage share override (0-100)")
	warmup := flag.Duration("warmup", 0, "warmup duration override")
	duration := flag.Duration("duration", 0, "measurement window duration override")
	drain := flag.Duration("drain", 0, "worker drain timeout override")
	rollStart := flag.Duration("roll-start", 0, "rolling restart initial delay override")
	rollStep := flag.Duration("roll-step", 0, "rolling restart step override")
	shortDur := flag.Duration("short-dur", 0, "short turn/resume service duration override")
	mediumDur := flag.Duration("medium-dur", 0, "medium recovery service duration override")
	longDur := flag.Duration("long-dur", 0, "long recovery service duration override")
	redisAddr := flag.String("redis", "", "optional redis host:port (uses local HTTP affinity store when empty)")
	outDir := flag.String("out", "", "optional directory to save CSV and JSON outputs")
	baselinePath := flag.String("baseline", "", "optional baseline JSON path overriding embedded baselines.json")
	checkGate := flag.Bool("check-baseline", false, "fail non-zero if metrics violate baseline thresholds")
	analyzeOnly := flag.String("analyze", "", "analyze existing CSV file instead of running load")
	flag.Parse()

	if *workerMode {
		cfg, err := defaultProfileConfig(*profile)
		if err != nil {
			fatal(err)
		}
		applyDurationOverrides(&cfg, *slots, *drain, *shortDur, *mediumDur, *longDur)
		if err := runWorkerChild(workerChildConfig{
			natsURL:   *workerNATS,
			redisAddr: *redisAddr,
			httpAddr:  *workerHTTP,
			workerID:  *workerID,
			inc:       *workerInc,
			slots:     cfg.Slots,
			drain:     cfg.Drain,
			shortDur:  cfg.ShortDur,
			mediumDur: cfg.MediumDur,
			longDur:   cfg.LongDur,
		}); err != nil {
			fatal(err)
		}
		return
	}

	catalog, err := loadBaselineCatalog(*baselinePath)
	if err != nil {
		fatal(err)
	}

	if *analyzeOnly != "" {
		summary, err := AnalyzeCSV(*analyzeOnly)
		if err != nil {
			fatal(err)
		}
		if err := printAndCheckSummary(*analyzeOnly, summary, catalog, *checkGate); err != nil {
			fatal(err)
		}
		return
	}

	cfg, err := defaultProfileConfig(*profile)
	if err != nil {
		fatal(err)
	}
	applyAllOverrides(&cfg, *mode, *lane, *workers, *slots, *sources, *share, *warmup, *duration, *drain, *rollStart, *rollStep, *shortDur, *mediumDur, *longDur, *redisAddr, *outDir, *baselinePath, *checkGate)

	modes, err := expandModes(cfg.Mode)
	if err != nil {
		fatal(err)
	}

	workOut := cfg.OutDir
	if workOut == "" {
		tmp, err := os.MkdirTemp("", "harness-load-out-*")
		if err != nil {
			fatal(err)
		}
		defer os.RemoveAll(tmp)
		workOut = tmp
	} else if err := os.MkdirAll(workOut, 0o755); err != nil {
		fatal(err)
	}

	for _, m := range modes {
		runCfg := cfg
		runCfg.Mode = m
		tag := fmt.Sprintf("%s-%s%d-%s-%d", runCfg.Profile, runCfg.Mode, runCfg.Share, runCfg.Lane, runCfg.Slots)
		csvPath := filepath.Join(workOut, tag+".csv")
		jsonPath := filepath.Join(workOut, tag+".json")

		timeout := runCfg.Warmup + runCfg.Duration + runCfg.LongDur*3 + 30*time.Second
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		runErr := runLoadCase(ctx, runCfg, csvPath)
		cancel()
		if runErr != nil {
			fatal(runErr)
		}

		summary, err := AnalyzeCSV(csvPath)
		if err != nil {
			fatal(err)
		}
		if err := validateBaselineCheckable(summary); err != nil {
			fatal(err)
		}
		rawJSON, err := json.MarshalIndent(summary, "", "  ")
		if err != nil {
			fatal(err)
		}
		if err := os.WriteFile(jsonPath, append(rawJSON, '\n'), 0o644); err != nil {
			fatal(err)
		}
		if err := printAndCheckSummary(csvPath, summary, catalog, cfg.CheckGate); err != nil {
			fatal(err)
		}
	}
}

func applyDurationOverrides(cfg *RunConfig, slots int, drain, shortDur, mediumDur, longDur time.Duration) {
	if slots > 0 {
		cfg.Slots = slots
	}
	if drain > 0 {
		cfg.Drain = drain
	}
	if shortDur > 0 {
		cfg.ShortDur = shortDur
	}
	if mediumDur > 0 {
		cfg.MediumDur = mediumDur
	}
	if longDur > 0 {
		cfg.LongDur = longDur
	}
}

func applyAllOverrides(
	cfg *RunConfig,
	mode, lane string,
	workers, slots, sources, share int,
	warmup, duration, drain, rollStart, rollStep, shortDur, mediumDur, longDur time.Duration,
	redisAddr, outDir, baselinePath string,
	checkGate bool,
) {
	cfg.Mode = mode
	cfg.Lane = lane
	if workers > 0 {
		cfg.Workers = workers
	}
	if sources > 0 {
		cfg.Sources = sources
	}
	if share >= 0 {
		cfg.Share = share
	}
	if warmup > 0 {
		cfg.Warmup = warmup
	}
	if duration > 0 {
		cfg.Duration = duration
	}
	if rollStart > 0 {
		cfg.RollStart = rollStart
	}
	if rollStep > 0 {
		cfg.RollStep = rollStep
	}
	applyDurationOverrides(cfg, slots, drain, shortDur, mediumDur, longDur)
	cfg.RedisAddr = redisAddr
	cfg.OutDir = outDir
	cfg.BaselinePath = baselinePath
	cfg.CheckGate = checkGate
}

func expandModes(mode string) ([]string, error) {
	switch mode {
	case "steady", "roll":
		return []string{mode}, nil
	case "all":
		return []string{"steady", "roll"}, nil
	default:
		return nil, fmt.Errorf("unknown mode %q (want steady, roll, or all)", mode)
	}
}

func printAndCheckSummary(label string, s RunSummary, catalog BaselineCatalog, enforce bool) error {
	fmt.Printf(
		"%s profile=%s mode=%s lane=%s n=%d util=%.2f%% perSec=%.2f peak=%d/%d resumePeak=%d/%d turnAtCap=%d turnZero=%d turnWaitP99=%.2fms shortZero=%d shortWaitP99=%.2fms shortDirect=%d recoveryN=%d cancels=%d repeat=%d racP99=%.2fms\n",
		filepath.Base(label),
		s.Meta.Profile, s.Meta.Mode, s.Meta.Lane,
		s.Measured, s.Util, s.PerSec,
		s.Capacity.MaxWorkerPeak, s.Meta.Slots,
		s.Capacity.MaxWorkerResume, s.Meta.ResumesCap,
		s.Capacity.TurnAtCap,
		s.Turn.ZeroWindows, s.TurnWaitP99Ms,
		s.Resume.ZeroWindows, s.ShortWaitP99Ms,
		s.ShortDirectHits, s.RecoveryCompleted,
		len(s.Cancels), s.Repeat, s.ResumeAfterCancel.P99,
	)
	if !enforce {
		return nil
	}
	failures := CheckBaseline(s, catalog)
	if len(failures) == 0 {
		fmt.Printf("BASELINE PASS [%s/%s/%s]\n", s.Meta.Profile, s.Meta.Mode, s.Meta.Lane)
		return nil
	}
	return fmt.Errorf("BASELINE FAIL [%s/%s/%s]: %s", s.Meta.Profile, s.Meta.Mode, s.Meta.Lane, strings.Join(failures, "; "))
}

func fatal(err error) {
	_, _ = fmt.Fprintf(os.Stderr, "harness-load: %v\n", err)
	os.Exit(1)
}
