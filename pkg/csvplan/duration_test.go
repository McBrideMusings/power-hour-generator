package csvplan

import "testing"

func TestParseAndFormatDuration(t *testing.T) {
	for raw, want := range map[string]string{"5": "5", "5.0": "5", "4.5": "4.5", " 4.44 ": "4.4"} {
		got, err := ParseDuration(raw)
		if err != nil || FormatDuration(got) != want {
			t.Errorf("ParseDuration(%q) = %v, %v; want %s", raw, got, err, want)
		}
	}
	for _, raw := range []string{"", "0", "-1", "0.04", "NaN", "Inf", "five"} {
		if _, err := ParseDuration(raw); err == nil {
			t.Errorf("ParseDuration(%q) accepted", raw)
		}
	}
}

func TestHeaderlessImportTakesTenths(t *testing.T) {
	if !isShortDuration("4.5") || isShortDuration("900") {
		t.Fatal("a length up to 600 seconds, tenths included, names the duration column")
	}
}
