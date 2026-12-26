package daemon

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/redact"
)

// skippedCommitMB は、重い検査を外したコミットのために確保するメモリ。
// フックに残る整形などの軽い処理を見込む。
const skippedCommitMB = 1024

type skipTarget int

const (
	skipUnknown  skipTarget = iota
	skipCheck               // ジョブ自体が検査。実行せずに終える
	skipInCommit            // git commit。コミットは実行し、フック内の検査だけを外す
)

// skipTargetOf は、省略で失われるのが検査だけだと言い切れるコマンドを見分ける。
// シェルなどは検査以外の処理を含みうるため対象にしない。
func skipTargetOf(argv []string) skipTarget {
	if len(argv) == 0 {
		return skipUnknown
	}
	switch filepath.Base(argv[0]) {
	case "git":
		for i := 1; i < len(argv); i++ {
			switch a := argv[i]; {
			case a == "-C" || a == "-c":
				i++
			case strings.HasPrefix(a, "-"):
			case a == "commit":
				return skipInCommit
			default:
				return skipUnknown
			}
		}
	case "pnpm", "oxlint", "eslint", "tsc", "tsgo", "tsrs", "vue-tsc":
		return skipCheck
	}
	return skipUnknown
}

// skipChoices は、待機中のジョブに対して利用者が選べる対応。省略できなければ空。
func (r *run) skipChoices() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finished || !r.rec.StartedAt.IsZero() || r.server != nil || r.skipKind != "" ||
		!r.rec.Kind.Skippable() || skipTargetOf(r.req.Argv) == skipUnknown {
		return nil
	}
	what := string(r.rec.Kind) + " を実行せずに先へ進む"
	if skipTargetOf(r.req.Argv) == skipInCommit {
		what = "コミットは行い、フック内の " + string(r.rec.Kind) + " だけを省略する"
	}
	return []string{
		"待つ: 何もしなければ、空きメモリができしだい開始する",
		fmt.Sprintf("省略: devpool skip %d --reason \"理由\"（%s。AI エージェントはユーザーの承認を得て --approved を付ける）", r.id, what),
		fmt.Sprintf("中止: devpool cancel %d", r.id),
	}
}

func (d *Daemon) handleSkip(cl *client, req ipc.Request) {
	fail := func(format string, a ...any) { cl.send(errEvent(core.ExitUsage, format, a...)) }
	reason := strings.Join(strings.Fields(redact.String(paramString(req.Params, "reason"))), " ")
	if reason == "" {
		fail("省略する理由を --reason で指定してください")
		return
	}
	agent := paramString(req.Params, "agent")
	if agent != "" && !paramBool(req.Params, "approved") {
		fail("検査の省略にはユーザーの承認が必要です。省略する検査と理由をユーザーに示し、承認を得てから --approved を付けてください")
		return
	}
	r := d.findRun(req.JobID)
	if r == nil {
		if rec, ok, _ := d.store.GetJob(req.JobID); ok {
			fail("job %d は既に終了しています（%s）", req.JobID, rec.State)
		} else {
			fail("job %d は見つかりません", req.JobID)
		}
		return
	}
	if len(r.skipChoices()) == 0 {
		fail("job %d は省略できません。対象は、待機中の lint・typecheck と、それを含む git commit だけです", req.JobID)
		return
	}
	r.mu.Lock()
	kind, target := r.rec.Kind, skipTargetOf(r.req.Argv)
	r.mu.Unlock()
	by := "ユーザー"
	if agent != "" {
		by = agent + "（ユーザー承認済みと申告）"
	}
	msg := fmt.Sprintf("%s は未実行です（省略。理由: %s / 操作: %s）。PR をレビューに出す前に実行してください", kind, reason, by)

	// 開始と競合しないよう、scheduler 上で待機中であることを確かめて状態を変える。
	d.mu.Lock()
	ok := false
	if j, found := d.sched.Get(r.id); found && j.Attached > 1 {
		d.mu.Unlock()
		fail("job %d は他の呼び出し元と結果を共有しているため省略できません。取り消してから個別に投入してください", req.JobID)
		return
	}
	if target == skipInCommit {
		if ok = d.sched.Relax(r.id, skippedCommitMB); ok {
			r.mu.Lock()
			r.skipKind = kind
			r.rec.Kind = core.KindLightweight // 検査の実績メモリの見積もりに混ぜない
			r.rec.EstimateMB, r.rec.EstimateBasis = skippedCommitMB, "skip"
			r.rec.Message = msg
			r.mu.Unlock()
		}
	} else {
		ok = d.sched.Cancel(r.id, time.Now())
	}
	d.mu.Unlock()
	if !ok {
		fail("job %d は待機中ではないため省略できません", req.JobID)
		return
	}
	_ = d.store.AddEvent("warn", "check.skipped", fmt.Sprintf("job %d %s %s: %s", r.id, r.rec.Project, r.rec.WorktreeName, msg))
	if target == skipInCommit {
		_ = d.store.UpdateJob(r.snapshotRecord())
		r.broadcast(ipc.Event{Type: ipc.EvNotice, JobID: r.id, Message: msg})
		d.poke()
	} else {
		d.finishRun(r, core.StateSkipped, core.ExitOK, msg, 0)
	}
	cl.send(ipc.Result(map[string]any{"job_id": r.id, "skipped": string(kind), "commit": target == skipInCommit, "message": msg}))
}
