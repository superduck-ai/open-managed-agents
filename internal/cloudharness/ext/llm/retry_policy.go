package llm

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"time"
)

const (
	DefaultMaxRetries   = 5
	DefaultInitialDelay = 500 * time.Millisecond
	DefaultMaxDelay     = 10 * time.Second
	DefaultJitterRatio  = 0.1
)

type RetryMode string

const (
	RetryModeNormal RetryMode = "normal"
	RetryModeAlways RetryMode = "always"
)

func DefaultRetryableCodes() []Code {
	return []Code{
		CodeEmptyResponse,
		CodeInvalidToolArguments,
		CodeRateLimit,
		CodeServer,
		CodeStreamClosed,
		CodeTimeout,
		CodeTransport,
	}
}

type BackoffConfig struct {
	InitialDelay time.Duration
	MaxDelay     time.Duration
	JitterRatio  *float64
}

type RetryPolicyConfig struct {
	Mode           RetryMode
	MaxRetries     *int
	RetryableCodes []Code
	Backoff        BackoffConfig
}

type RetryPolicy struct {
	Mode           RetryMode
	MaxRetries     int
	RetryableCodes []Code
	InitialDelay   time.Duration
	MaxDelay       time.Duration
	JitterRatio    float64
}

func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		Mode:           RetryModeNormal,
		MaxRetries:     DefaultMaxRetries,
		RetryableCodes: DefaultRetryableCodes(),
		InitialDelay:   DefaultInitialDelay,
		MaxDelay:       DefaultMaxDelay,
		JitterRatio:    DefaultJitterRatio,
	}
}

func ResolveRetryPolicy(cfg *RetryPolicyConfig) (RetryPolicy, error) {
	if cfg == nil {
		return DefaultRetryPolicy(), nil
	}
	mode := cfg.Mode
	if mode == "" {
		mode = RetryModeNormal
	}
	if mode != RetryModeNormal && mode != RetryModeAlways {
		return RetryPolicy{}, fmt.Errorf("invalid retry policy mode %q", mode)
	}
	initialDelay, maxDelay, jitterRatio, err := resolveBackoffConfig(cfg.Backoff)
	if err != nil {
		return RetryPolicy{}, err
	}
	if mode == RetryModeAlways {
		return RetryPolicy{
			Mode:         RetryModeAlways,
			InitialDelay: initialDelay,
			MaxDelay:     maxDelay,
			JitterRatio:  jitterRatio,
		}, nil
	}
	maxRetries := DefaultMaxRetries
	if cfg.MaxRetries != nil {
		if *cfg.MaxRetries < 0 {
			return RetryPolicy{}, fmt.Errorf("retry policy maxRetries must be non-negative")
		}
		maxRetries = *cfg.MaxRetries
	}
	codes, err := resolveRetryableCodes(cfg.RetryableCodes)
	if err != nil {
		return RetryPolicy{}, err
	}
	return RetryPolicy{
		Mode:           RetryModeNormal,
		MaxRetries:     maxRetries,
		RetryableCodes: codes,
		InitialDelay:   initialDelay,
		MaxDelay:       maxDelay,
		JitterRatio:    jitterRatio,
	}, nil
}

func resolveBackoffConfig(cfg BackoffConfig) (time.Duration, time.Duration, float64, error) {
	initialDelay := cfg.InitialDelay
	if initialDelay == 0 {
		initialDelay = DefaultInitialDelay
	}
	if initialDelay < 0 {
		return 0, 0, 0, fmt.Errorf("retry policy initialDelay must be positive")
	}
	maxDelay := cfg.MaxDelay
	if maxDelay == 0 {
		maxDelay = DefaultMaxDelay
	}
	if maxDelay < 0 || initialDelay > maxDelay {
		return 0, 0, 0, fmt.Errorf("retry policy maxDelay must be greater than or equal to initialDelay")
	}
	jitterRatio := DefaultJitterRatio
	if cfg.JitterRatio != nil {
		jitterRatio = *cfg.JitterRatio
		if math.IsNaN(jitterRatio) || math.IsInf(jitterRatio, 0) || jitterRatio < 0 || jitterRatio > 1 {
			return 0, 0, 0, fmt.Errorf("retry policy jitterRatio must be between 0 and 1")
		}
	}
	return initialDelay, maxDelay, jitterRatio, nil
}

func resolveRetryableCodes(configured []Code) ([]Code, error) {
	if configured == nil {
		return DefaultRetryableCodes(), nil
	}
	if len(configured) == 0 {
		return nil, fmt.Errorf("retry policy retryableCodes must not be empty")
	}
	seen := make(map[Code]struct{}, len(configured))
	out := make([]Code, 0, len(configured))
	for _, code := range configured {
		if code == "" {
			return nil, fmt.Errorf("retry policy retryableCodes must contain only non-empty codes")
		}
		if _, dup := seen[code]; dup {
			return nil, fmt.Errorf("retry policy retryableCodes contains duplicate code %q", code)
		}
		seen[code] = struct{}{}
		out = append(out, code)
	}
	return out, nil
}

func (p RetryPolicy) AllowsCode(code Code) bool {
	if code == "" {
		return false
	}
	if p.Mode == RetryModeAlways {
		return true
	}
	return slices.Contains(p.RetryableCodes, code)
}

func (p RetryPolicy) Key() string {
	if p.Mode == RetryModeAlways {
		raw, _ := json.Marshal([]any{p.Mode, p.InitialDelay, p.MaxDelay, p.JitterRatio})
		return string(raw)
	}
	codes := slices.Clone(p.RetryableCodes)
	slices.Sort(codes)
	raw, _ := json.Marshal([]any{p.Mode, p.MaxRetries, codes, p.InitialDelay, p.MaxDelay, p.JitterRatio})
	return string(raw)
}

func (p RetryPolicy) ResolveDelay(retry int, providerRetryAfter time.Duration, randFloat func() float64) (time.Duration, bool) {
	if providerRetryAfter > 0 {
		if p.MaxDelay > 0 && providerRetryAfter > p.MaxDelay {
			if p.Mode != RetryModeAlways {
				return 0, false
			}
			return p.computeLocalDelay(retry, randFloat), true
		}
		return providerRetryAfter, true
	}
	return p.computeLocalDelay(retry, randFloat), true
}

func (p RetryPolicy) ComputeDelay(retry int, providerRetryAfter time.Duration, randFloat func() float64) time.Duration {
	if providerRetryAfter > 0 && (p.MaxDelay <= 0 || providerRetryAfter <= p.MaxDelay) {
		return providerRetryAfter
	}
	return p.computeLocalDelay(retry, randFloat)
}

func (p RetryPolicy) computeLocalDelay(retry int, randFloat func() float64) time.Duration {
	if retry < 1 {
		retry = 1
	}
	delay := p.InitialDelay
	if delay <= 0 {
		delay = DefaultInitialDelay
	}
	maxDelay := p.MaxDelay
	if maxDelay <= 0 {
		maxDelay = DefaultMaxDelay
	}
	if delay > maxDelay {
		delay = maxDelay
	}
	for step := 1; step < retry && delay < maxDelay; step++ {
		if delay > maxDelay/2 {
			delay = maxDelay
			break
		}
		delay *= 2
	}
	if p.JitterRatio <= 0 {
		return delay
	}
	sample := 0.5
	if randFloat != nil {
		sample = randFloat()
		if math.IsNaN(sample) {
			sample = 0.5
		} else if sample < 0 {
			sample = 0
		} else if sample > 1 {
			sample = 1
		}
	}
	factor := 1 - p.JitterRatio + 2*p.JitterRatio*sample
	jittered := time.Duration(float64(delay) * factor)
	if jittered < 0 {
		return 0
	}
	if jittered > maxDelay {
		return maxDelay
	}
	return jittered
}
