package pressure

import (
	"github.com/SuguruOoki/devpool/internal/core"
	"testing"
	"time"
)

func TestGate(t *testing.T) {
	var g Gate
	start := time.Unix(1, 0)
	for _, step := range []struct {
		at   int
		ok   bool
		p    core.Pressure
		want string
	}{
		{0, true, 0, "recovery"}, {1, true, 1, "warning"}, {3, true, 2, "critical"}, {7, true, 0, "recovery"},
		{12, true, 0, "recovery"}, {17, true, 0, "recovery"}, {22, true, 0, "recovery"}, {27, true, 0, "recovery"}, {32, true, 0, "recovery"},
		{36, true, 0, "recovery"}, {37, true, 0, "normal"}, {40, false, 0, "unknown"}, {41, true, 0, "recovery"}, {42, true, 1, "warning"},
	} {
		now := start.Add(time.Duration(step.at) * time.Second)
		g.Sample(now, step.ok, step.p, 30*time.Second)
		if s := g.Current(now, 6*time.Second); s != step.want {
			t.Fatalf("%d: %s", step.at, s)
		}
	}
	if g.CriticalSeconds != 4 || g.WarningSeconds != 2 || g.Current(start.Add(time.Minute), 6*time.Second) != "unknown" {
		t.Fatal(g)
	}
	g.Sample(start.Add(3*time.Minute), true, core.PressureNormal, 30*time.Second)
	if g.State != "recovery" || g.WarningSeconds != 2 {
		t.Fatal("counted sleep as measured", g)
	}
}
