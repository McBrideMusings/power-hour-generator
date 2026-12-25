package csvplan

import (
	"errors"
	"math"
	"strconv"
	"strings"
)

// ParseDuration reads a clip length in seconds, kept to tenths.
func ParseDuration(raw string) (float64, error) {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, errors.New("duration must be a number of seconds")
	}
	v = math.Round(v*10) / 10
	if v <= 0 {
		return 0, errors.New("duration must be greater than 0")
	}
	return v, nil
}

// FormatDuration writes a length without a trailing ".0": segment hashes and
// plan files hold "5", not "5.0".
func FormatDuration(seconds float64) string {
	return strconv.FormatFloat(seconds, 'f', -1, 64)
}
