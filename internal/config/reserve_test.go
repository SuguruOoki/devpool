package config

import (
	"fmt"
	"strings"
	"testing"

	"github.com/SuguruOoki/devpool/internal/yamlite"
)

func TestParseReserveMB(t *testing.T) {
	const m = 24 * 1024
	for _, tc := range []struct {
		arg  string
		want int64
	}{
		{"4", 4096}, {"4GB", 4096}, {"4 GiB", 4096}, {"0", 0}, {"512MiB", 512},
		{"1536mb", 1536}, {"2.5g", 2560}, {".5Gb", 512}, {"0.2MiB", 1},
		{"12.5%", 3072}, {"15%", 3687}, {"0 %", 0}, {"23GiB", 23552},
	} {
		if n, err := ParseReserveMB(tc.arg, m); err != nil || n != tc.want {
			t.Errorf("%q -> %d (%v), want %d", tc.arg, n, err, tc.want)
		}
	}
	for _, arg := range []string{"", " ", "NaN", "Inf", "-2GB", "1e9", "0x8", "1,234", "2TB", "true", "5 % gb", "1.2.3", "23.0001GiB", "100%", "101%", strings.Repeat("9", 400)} {
		if _, err := ParseReserveMB(arg, m); err == nil {
			t.Errorf("accepted %q", arg)
		}
	}
	for _, m := range []int64{0, -1, 1023} {
		if _, err := ParseReserveMB("0", m); err == nil {
			t.Errorf("accepted invalid %d MiB", m)
		}
	}
}

func TestReserveAcrossCapacities(t *testing.T) {
	c := DefaultsFor(24 * 1024)
	for _, physical := range []int64{1024, 4096, 8192, 12 * 1024, 16 * 1024, 18 * 1024, 24 * 1024, 32 * 1024, 36 * 1024, 48 * 1024, 64 * 1024, 96 * 1024, 128 * 1024, 512 * 1024, 1024 * 1024, 18765} {
		for _, n := range []int64{0, (physical - MinBudgetMB) / 2, physical - MinBudgetMB} {
			got, err := ParseReserveMB(fmt.Sprintf("%dMiB", n), physical)
			if err != nil || got != n {
				t.Fatalf("physical %d reserve %d: got %d %v", physical, n, got, err)
			}
			c.Resources.EmergencyReserveGB = float64(got) / 1024
			if ex, normal := c.ExclusiveBudgetMB(physical), c.BudgetMB(physical); ex != physical-n || normal != max(0, physical-n-6*1024) || normal > ex {
				t.Errorf("physical %d reserve %d: normal %d exclusive %d", physical, n, normal, ex)
			}
		}
		if _, err := ParseReserveMB(fmt.Sprintf("%dMiB", physical-MinBudgetMB+1), physical); err == nil {
			t.Errorf("failed to reject excess at %d", physical)
		}
	}
}

func TestReserveRoundTrip(t *testing.T) {
	b, err := yamlite.Marshal(Default())
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int64{0, 1, 512, 1025, 3687, 8192} {
		edited, err := EditReserve(b, n)
		if err != nil {
			t.Fatal(err)
		}
		var c Config
		if err := yamlite.Unmarshal(edited, &c); err != nil || c.ReserveMB() != n {
			t.Fatalf("round trip %d: %v, got %d", n, err, c.ReserveMB())
		}
	}
	for _, invalid := range []string{"resources: []", "resources:\n  emergency_reserve_gb: 2\n  emergency_reserve_gb: 1\n", "resources:\n  monitor_interval_seconds: 0"} {
		if _, err := EditReserve([]byte(invalid), 1234); err == nil {
			t.Errorf("edited invalid config %q", invalid)
		}
	}
}
