package timecontext

import (
	"errors"
	"fmt"
	"strings"
	"time"
	_ "time/tzdata"
)

var (
	ErrInvalidConfig   = errors.New("time-context: invalid configuration")
	ErrInvalidTimeZone = errors.New("time-context: invalid time zone")
)

func ValidateCanonicalTimeZone(value string) error {
	if value == "" || strings.TrimSpace(value) != value {
		return fmt.Errorf("%w: time zone must be canonical UTC or IANA Area/Location: %q", ErrInvalidTimeZone, value)
	}
	if value == "UTC" {
		return nil
	}
	if value == "Local" || !strings.Contains(value, "/") || strings.HasPrefix(value, "/") || strings.HasSuffix(value, "/") {
		return fmt.Errorf("%w: time zone must be canonical UTC or IANA Area/Location: %q", ErrInvalidTimeZone, value)
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("%w: time zone must be canonical UTC or IANA Area/Location: %q", ErrInvalidTimeZone, value)
		}
	}
	if _, err := time.LoadLocation(value); err != nil {
		return fmt.Errorf("%w: unsupported time zone %q: %w", ErrInvalidTimeZone, value, err)
	}
	return nil
}

func LoadTimeZone(name string) (*time.Location, string, error) {
	if name == "" {
		name = DefaultTimeZone
	}
	if err := ValidateCanonicalTimeZone(name); err != nil {
		return nil, "", err
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, "", fmt.Errorf("%w: invalid IANA timeZone %q: %w", ErrInvalidTimeZone, name, err)
	}
	return loc, name, nil
}

func FormatTimestamp(ts time.Time, loc *time.Location, zoneName string) string {
	if loc == nil {
		loc = time.UTC
	}
	if zoneName == "" {
		zoneName = loc.String()
	}
	in := ts.In(loc)
	_, offsetSec := in.Zone()
	return fmt.Sprintf("%s%s[%s]", in.Format("2006-01-02T15:04:05"), formatUTCOffset(offsetSec), zoneName)
}

func formatUTCOffset(offsetSec int) string {
	sign := "+"
	if offsetSec < 0 {
		sign = "-"
		offsetSec = -offsetSec
	}
	hours := offsetSec / 3600
	minutes := (offsetSec % 3600) / 60
	return fmt.Sprintf("%s%02d:%02d", sign, hours, minutes)
}

func FormatDuration(elapsed time.Duration) string {
	if elapsed < 0 {
		elapsed = 0
	}
	totalSeconds := int64(elapsed / time.Second)
	days := totalSeconds / 86400
	totalSeconds %= 86400
	hours := totalSeconds / 3600
	totalSeconds %= 3600
	minutes := totalSeconds / 60
	seconds := totalSeconds % 60
	parts := make([]string, 0, 4)
	if days > 0 {
		parts = append(parts, fmt.Sprintf("%dd", days))
	}
	if hours > 0 {
		parts = append(parts, fmt.Sprintf("%dh", hours))
	}
	if minutes > 0 {
		parts = append(parts, fmt.Sprintf("%dm", minutes))
	}
	parts = append(parts, fmt.Sprintf("%ds", seconds))
	return strings.Join(parts, " ")
}
