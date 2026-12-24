package scan

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
)

// Observation intentionally omits argv, paths, URL, process environment, and
// browser history. Unknown memory readings are never reported as zero.
type Observation struct {
	PID           int       `json:"pid"`
	PPID          int       `json:"ppid"`
	Start         time.Time `json:"start_time"`
	Product       string    `json:"product"`
	Origin        string    `json:"origin"`
	Profile       string    `json:"profile_id,omitempty"`
	Descendants   int       `json:"descendants"`
	MemoryMiB     *float64  `json:"memory_mib"`
	FootprintOnly bool      `json:"footprint_only"`
	Warning       bool      `json:"warning"`
}

// Only walk children in the same executable family. Orca's helpers must
// never absorb the memory of Claude, Codex or external Chrome instances.
func Observe(table []core.ProcInfo) []Observation {
	byID := map[int]core.ProcInfo{}
	families := map[int]string{}
	for _, p := range table {
		byID[p.PID] = p
		switch {
		case strings.Contains(p.Path, "/Orca.app/Contents/"):
			families[p.PID] = "Orca"
		case browserProduct(p.Path) != "":
			families[p.PID] = browserProduct(p.Path)
		case filepath.Base(p.Path) == "node":
			args := strings.Join(p.Args, " ")
			switch {
			case strings.Contains(args, "chrome-devtools-mcp"):
				families[p.PID] = "Chrome DevTools MCP"
			case strings.Contains(args, "playwright"):
				families[p.PID] = "Playwright"
			}
		}
	}
	ret := []Observation{}
	index := map[int]int{}
	var totals []float64
	var unknown []bool
	for _, p := range table {
		product := families[p.PID]
		if product == "" {
			continue
		}
		root := p
		for hops := 0; hops < 64 && root.PPID > 1 && families[root.PPID] == product; hops++ {
			parent := byID[root.PPID]
			if parent.StartTime.After(root.StartTime) || parent.PID == root.PID {
				break
			}
			root = parent
		}
		i, ok := index[root.PID]
		if !ok {
			o := Observation{PID: root.PID, PPID: root.PPID, Start: root.StartTime, Product: product, Origin: "unknown", FootprintOnly: true}
			if v := argValue(root.Args, "--user-data-dir"); v != "" {
				o.Profile = fmt.Sprintf("%x", sha256.Sum256([]byte(v)))[:12]
			}
			cur := root
			for hops := 0; hops < 12 && cur.PPID > 1; hops++ {
				parent, found := byID[cur.PPID]
				if !found || parent.StartTime.IsZero() || parent.StartTime.After(cur.StartTime) {
					break
				}
				if f := families[parent.PID]; f != "" {
					o.Origin = f
					break
				}
				switch filepath.Base(parent.Path) {
				case "claude", "codex", "devpool":
					o.Origin = filepath.Base(parent.Path)
				}
				if o.Origin != "unknown" {
					break
				}
				cur = parent
			}
			i = len(ret)
			index[root.PID] = i
			ret = append(ret, o)
			totals = append(totals, 0)
			unknown = append(unknown, false)
		}
		if root.PID != p.PID {
			ret[i].Descendants++
		}
		if p.FootprintMB >= 0 {
			totals[i] += p.FootprintMB
		} else if p.RSSMB >= 0 {
			totals[i] += p.RSSMB
			ret[i].FootprintOnly = false
		} else {
			unknown[i] = true
		}
	}
	for i := range ret {
		if !unknown[i] {
			ret[i].MemoryMiB = &totals[i]
		}
		ret[i].Warning = totals[i] >= 2048
	}
	return ret
}
