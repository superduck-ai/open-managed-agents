package tracecontext

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

const maxTraceStateLength = 512

var traceParentPattern = regexp.MustCompile(`^([0-9a-f]{2})-([0-9a-f]{32})-([0-9a-f]{16})-([0-9a-f]{2})(-.*)?$`)

var traceStatePattern = regexp.MustCompile(`^[\x20-\x7e]*$`)

type Context struct {
	TraceParent string
	TraceState  string
}

type Parts struct {
	Version    string
	TraceID    string
	SpanID     string
	Sampled    bool
	TraceState string
}

func Parse(traceParent, traceState string) (Context, bool) {
	parts, ok := ParseParts(traceParent, traceState)
	if !ok {
		return Context{}, false
	}
	flags := "00"
	if parts.Sampled {
		flags = "01"
	}
	return Context{
		TraceParent: parts.Version + "-" + parts.TraceID + "-" + parts.SpanID + "-" + flags,
		TraceState:  parts.TraceState,
	}, true
}

func ParseParts(traceParent, traceState string) (Parts, bool) {
	traceParent = strings.TrimSpace(traceParent)
	match := traceParentPattern.FindStringSubmatch(traceParent)
	if match == nil || match[1] == "ff" || (match[1] == "00" && match[5] != "") {
		return Parts{}, false
	}
	if strings.Trim(match[2], "0") == "" || strings.Trim(match[3], "0") == "" {
		return Parts{}, false
	}
	flags, err := strconv.ParseUint(match[4], 16, 8)
	if err != nil {
		return Parts{}, false
	}
	result := Parts{
		Version: match[1],
		TraceID: match[2],
		SpanID:  match[3],
		Sampled: (flags & 1) == 1,
	}
	traceState = strings.TrimSpace(traceState)
	if traceState != "" && len(traceState) <= maxTraceStateLength && traceStatePattern.MatchString(traceState) {
		result.TraceState = traceState
	}
	return result, true
}

func Format(traceID, spanID string, sampled bool) string {
	flags := "00"
	if sampled {
		flags = "01"
	}
	return "00-" + traceID + "-" + spanID + "-" + flags
}

func NewTraceID() string {
	return randomHex(16)
}

func NewSpanID() string {
	return randomHex(8)
}

func SpanIDFromUUID(raw string) string {
	cleaned := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(raw), "-", ""))
	if len(cleaned) == 32 {
		if decoded, err := hex.DecodeString(cleaned[:16]); err == nil && len(decoded) == 8 {
			candidate := hex.EncodeToString(decoded)
			if strings.Trim(candidate, "0") != "" {
				return candidate
			}
		}
	}
	return NewSpanID()
}

func randomHex(size int) string {
	buf := make([]byte, size)
	for {
		_, _ = rand.Read(buf)
		out := hex.EncodeToString(buf)
		if strings.Trim(out, "0") != "" {
			return out
		}
	}
}

func FromRequest(r *http.Request) (Context, bool) {
	values := r.Header.Values("traceparent")
	if len(values) != 1 {
		return Context{}, false
	}
	return Parse(values[0], strings.Join(r.Header.Values("tracestate"), ","))
}
