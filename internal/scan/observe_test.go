package scan

import (
	"encoding/json"
	"github.com/SuguruOoki/devpool/internal/core"
	"strings"
	"testing"
	"time"
)

func TestBrowserPrivacy(t *testing.T) {
	t0 := time.Unix(100, 0)
	rows := Observe([]core.ProcInfo{
		{PID: 1, Path: "/sbin/launchd"},
		{PID: 2, PPID: 1, Path: "/Applications/Orca.app/Contents/MacOS/Orca", StartTime: t0, FootprintMB: 200},
		{PID: 3, PPID: 2, Path: "/bin/node", Args: []string{"chrome-devtools-mcp", "--header=sensitive"}, StartTime: t0, FootprintMB: 30},
		{PID: 4, PPID: 3, Path: "/Applications/Google Chrome Beta.app/Contents/MacOS/Google Chrome Beta", Args: []string{"--user-data-dir=/sensitive", "https://sensitive.invalid"}, StartTime: t0, FootprintMB: 57500},
		{PID: 5, PPID: 4, Path: "/Google Chrome Beta Helper", StartTime: t0, FootprintMB: 11},
		{PID: 6, PPID: 1, Path: "/Google Chrome.app/Contents/MacOS/Google Chrome", StartTime: t0, FootprintMB: 755},
	})
	b, _ := json.Marshal(rows)
	if len(rows) != 4 || strings.Contains(string(b), "sensitive") || rows[2].Origin != "Chrome DevTools MCP" || rows[2].Profile == "" || !rows[2].Warning || rows[2].Descendants != 1 || *rows[2].MemoryMiB != 57511 || rows[3].Warning || *rows[0].MemoryMiB != 200 {
		t.Fatalf("observations %s", b)
	}
}
