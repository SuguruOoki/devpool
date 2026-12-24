package browser

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/procmgr"
)

// RecoverStale は前回の daemon が永続化した所有権の記録を確かめ、残っている所有ブラウザだけを停止し、
// dataDir 直下に残った devpool のプロファイル（profile-*）を削除する。daemon の起動時に呼ぶ。
//
// 所有権の確認は procmgr（PID・開始時刻・UID・DEVPOOL_OWNER_TOKEN の一致）に任せる。
// トークンや開始時刻が欠けた記録は、別のプロセスを誤って止めないよう何もしない。
// Role が browser 以外の記録も対象外とする。
func (m *Manager) RecoverStale(records []core.Ownership) RecoverReport {
	var rep RecoverReport
	for _, o := range records {
		if o.Role != "" && o.Role != RoleBrowser {
			rep.Skipped = append(rep.Skipped, fmt.Sprintf("pid %d: role %q is not %s", o.PID, o.Role, RoleBrowser))
			continue
		}
		if o.Token == "" || o.StartTime.IsZero() || o.PID <= 0 {
			rep.Skipped = append(rep.Skipped, fmt.Sprintf("pid %d: incomplete ownership record (token/start time missing)", o.PID))
			continue
		}
		if cur, ok := m.Ownership(); ok && cur.Token == o.Token {
			rep.Skipped = append(rep.Skipped, fmt.Sprintf("pid %d: current instance", o.PID))
			continue
		}
		alive := procmgr.Verify(o)
		members := procmgr.Members(o)
		if !alive && len(members) == 0 {
			rep.Gone++
			continue
		}
		res := procmgr.Terminate(o, m.opts.TerminateGrace)
		rep.Terminated = append(rep.Terminated, o.PID)
		rep.Remaining = append(rep.Remaining, res.Remaining...)
	}

	m.mu.Lock()
	live := map[string]bool{}
	for d := range m.liveProfiles {
		live[d] = true
	}
	m.mu.Unlock()
	if entries, err := os.ReadDir(m.dataDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() || !strings.HasPrefix(e.Name(), profilePrefix) {
				continue
			}
			dir := filepath.Join(m.dataDir, e.Name())
			if live[dir] {
				continue
			}
			if err := m.removeProfile(dir); err == nil {
				rep.RemovedProfiles = append(rep.RemovedProfiles, dir)
			} else {
				rep.Skipped = append(rep.Skipped, err.Error())
			}
		}
	}
	m.emit(Event{Kind: "recover-stale", Level: "info",
		Message: fmt.Sprintf("recovered stale browsers: terminated=%d gone=%d removed_profiles=%d", len(rep.Terminated), rep.Gone, len(rep.RemovedProfiles)),
		Data:    map[string]any{"terminated": rep.Terminated, "remaining": rep.Remaining}})
	return rep
}
