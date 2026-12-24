package pressure

import (
	"github.com/SuguruOoki/devpool/internal/core"
	"time"
)

// Gate is independent of the legacy, smoothed display. Escalate immediately
// for automatic validation and require uninterrupted normal samples to resume.
type Gate struct {
	State           string    `json:"state"`
	Since           time.Time `json:"since"`
	WarningSeconds  float64   `json:"warning_seconds"`
	CriticalSeconds float64   `json:"critical_seconds"`
	sample          time.Time
}

func (g *Gate) Sample(now time.Time, known bool, p core.Pressure, stable time.Duration) {
	// A suspended laptop or a missed series of samples is not evidence of
	// stability. Start the hold again after the monitoring gap.
	if g.sample.IsZero() || now.Before(g.sample) || now.Sub(g.sample) > 6*time.Second {
		g.State = "unknown"
		g.Since = now
	}
	if !g.sample.IsZero() && now.After(g.sample) {
		switch g.State {
		case "warning":
			g.WarningSeconds += now.Sub(g.sample).Seconds()
		case "critical":
			g.CriticalSeconds += now.Sub(g.sample).Seconds()
		}
	}
	g.sample = now
	next := "normal"
	switch {
	case !known:
		next = "unknown"
	case p == core.PressureCritical:
		next = "critical"
	case p != core.PressureNormal:
		next = "warning"
	case g.State == "recovery" && now.Sub(g.Since) < stable:
		next = "recovery"
	case g.State != "normal" && g.State != "recovery" && stable > 0:
		next = "recovery"
	}
	if g.State != next {
		g.State = next
		g.Since = now
	}
}

func (g Gate) Current(now time.Time, maxAge time.Duration) string {
	if g.sample.IsZero() || now.Sub(g.sample) > maxAge || now.Before(g.sample) {
		return "unknown"
	}
	return g.State
}
