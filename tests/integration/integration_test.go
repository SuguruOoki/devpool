package integration

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// sandboxProject はダミーのリポジトリ用のプロジェクト設定。
// typecheck-full は sandbox で動き、作業ツリーの内容と開始・終了の時刻を出力する。
const sandboxProject = `name: {{NAME}}
match:
  git_common_dirs: [{{GITDIR}}]
default_mode: sandbox
kinds:
  typecheck-full:
    command: [sh, -c, 'echo "START $(date +%s.%N 2>/dev/null || date +%s)"; echo "A=$(cat a.txt | tr "\n" "|")"; echo "CODE=$(cat src/code.txt 2>/dev/null)"; echo "DEPS=$(cat .installed 2>/dev/null)"; ls; sleep ${SLEEP:-0.3}; echo "END"']
  unit-test:
    command: [sh, -c, 'test ! -e out/generated.txt || { echo STALE; exit 1; }; mkdir -p out; touch out/generated.txt; echo OK']
  lint:
    command: [sh, -c, 'test -e c.txt && echo HAS_C; test -e a.txt && echo HAS_A; test -e x.txt && echo HAS_X; test -e deleted.txt && echo HAS_DELETED; true']
sandbox:
  enabled: true
  deps_files: [deps.txt]
  prepare:
    - name: install
      when: deps
      command: [sh, -c, 'cp deps.txt .installed']
  preserve: [.installed]
  env_passthrough: [PATH, HOME, SLEEP]
  rewrite_output: false
`

// 5 つの Worktree から同時に型検査を要求しても重い処理は 1 本ずつ動き、
// それぞれの依頼元に自分の Worktree（未コミットの変更を含む）の結果が返る。
func TestFiveWorktreesConcurrentTypecheck(t *testing.T) {
	e := newEnv(t)
	r := e.newRepo("demo", 5, sandboxProject)
	for i, wt := range r.wts {
		write(t, filepath.Join(wt, "a.txt"), fmt.Sprintf("uncommitted-%d\n", i+1))
	}
	e.run("", "up")
	type res struct {
		out  string
		code int
	}
	results := make([]res, len(r.wts))
	var wg sync.WaitGroup
	for i, wt := range r.wts {
		wg.Add(1)
		go func(i int, wt string) {
			defer wg.Done()
			out, code := e.run(wt, "typecheck")
			results[i] = res{out, code}
		}(i, wt)
	}
	wg.Wait()
	type span struct{ start, end time.Time }
	var spans []span
	for i, rr := range results {
		if rr.code != 0 {
			t.Fatalf("wt%d exit %d:\n%s", i+1, rr.code, rr.out)
		}
		want := fmt.Sprintf("A=uncommitted-%d|", i+1)
		if !strings.Contains(rr.out, want) {
			t.Errorf("wt%d: 自分の Worktree の内容が返っていない（%s が無い）:\n%s", i+1, want, rr.out)
		}
		for j := range results {
			if j != i && strings.Contains(rr.out, fmt.Sprintf("A=uncommitted-%d|", j+1)) {
				t.Errorf("wt%d の結果に wt%d の内容が混入:\n%s", i+1, j+1, rr.out)
			}
		}
	}
	// 実行区間が重ならない（history の開始・終了時刻で確認）
	out, _ := e.run("", "history", "--json", "--limit", "20")
	re := regexp.MustCompile(`"started_at":\s*"([^"]+)",\s*"finished_at":\s*"([^"]+)"`)
	for _, m := range re.FindAllStringSubmatch(out, -1) {
		s, err1 := time.Parse(time.RFC3339Nano, m[1])
		f, err2 := time.Parse(time.RFC3339Nano, m[2])
		if err1 == nil && err2 == nil {
			spans = append(spans, span{s, f})
		}
	}
	if len(spans) < 5 {
		t.Fatalf("spans: %d\n%s", len(spans), out)
	}
	for i := range spans {
		for j := range spans {
			if i != j && spans[i].start.Before(spans[j].end) && spans[j].start.Before(spans[i].end) {
				t.Errorf("重い処理が同時に動いた: %v と %v", spans[i], spans[j])
			}
		}
	}
}

// 検証の待機中・実行中に Worktree が変更されても、投入時点の内容で検証する。
func TestSnapshotIsolationDuringRun(t *testing.T) {
	e := newEnv(t)
	r := e.newRepo("demo", 2, sandboxProject)
	write(t, filepath.Join(r.wts[0], "a.txt"), "wt1-at-submit\n")
	write(t, filepath.Join(r.wts[1], "a.txt"), "wt2-at-submit\n")
	e.run("", "up")
	c1, b1 := e.start(r.wts[0], []string{"SLEEP=1.5"}, "typecheck")
	waitFor(t, 20*time.Second, func() bool { return strings.Contains(readBuf(b1), "START") }, "job1 start")
	c2, b2 := e.start(r.wts[1], nil, "typecheck")
	waitFor(t, 20*time.Second, func() bool { return strings.Contains(readBuf(b2), "受け付けました") }, "job2 accepted")
	// 投入後に両方の Worktree を書き換える
	write(t, filepath.Join(r.wts[0], "a.txt"), "wt1-modified\n")
	write(t, filepath.Join(r.wts[1], "a.txt"), "wt2-modified\n")
	if code := exitCode(c1); code != 0 {
		t.Fatalf("job1: %d\n%s", code, readBuf(b1))
	}
	if code := exitCode(c2); code != 0 {
		t.Fatalf("job2: %d\n%s", code, readBuf(b2))
	}
	if o := readBuf(b1); !strings.Contains(o, "A=wt1-at-submit|") || strings.Contains(o, "modified") {
		t.Errorf("job1 に変更が混入:\n%s", o)
	}
	if o := readBuf(b2); !strings.Contains(o, "A=wt2-at-submit|") || strings.Contains(o, "modified") {
		t.Errorf("job2 に投入後の変更が混入:\n%s", o)
	}
}

// 削除・rename が反映され、スナップショットを切り替えたときに古いファイルが残らない。
func TestDeleteRenameAndSwitch(t *testing.T) {
	e := newEnv(t)
	r := e.newRepo("demo", 2, sandboxProject)
	// wt1: 未追跡の x.txt と、追跡済みの deleted.txt（コミット後に削除）
	write(t, filepath.Join(r.wts[0], "x.txt"), "untracked\n")
	write(t, filepath.Join(r.wts[1], "deleted.txt"), "tracked\n")
	e.git(r.wts[1], "add", "deleted.txt")
	e.git(r.wts[1], "commit", "-qm", "add deleted")
	e.run("", "up")
	out, code := e.run(r.wts[0], "lint")
	if code != 0 || !strings.Contains(out, "HAS_X") || !strings.Contains(out, "HAS_A") {
		t.Fatalf("wt1: %d\n%s", code, out)
	}
	// wt2: deleted.txt を削除、a.txt を c.txt に rename（未コミット）
	os.Remove(filepath.Join(r.wts[1], "deleted.txt"))
	e.git(r.wts[1], "mv", "a.txt", "c.txt")
	out, code = e.run(r.wts[1], "lint")
	if code != 0 {
		t.Fatalf("wt2: %d\n%s", code, out)
	}
	if !strings.Contains(out, "HAS_C") || strings.Contains(out, "HAS_A") {
		t.Errorf("rename が反映されていない:\n%s", out)
	}
	if strings.Contains(out, "HAS_DELETED") {
		t.Errorf("削除が反映されていない:\n%s", out)
	}
	if strings.Contains(out, "HAS_X") {
		t.Errorf("前のスナップショット（wt1）の未追跡ファイルが残っている:\n%s", out)
	}
}

// Worktree ごとに異なる依存関係が分離される（切り替えのたびに準備をやり直す）。
func TestDependenciesSeparated(t *testing.T) {
	e := newEnv(t)
	r := e.newRepo("demo", 2, sandboxProject)
	write(t, filepath.Join(r.wts[1], "deps.txt"), "deps-v2\n")
	e.run("", "up")
	for _, step := range []struct {
		wt   string
		want string
	}{{r.wts[0], "DEPS=deps-v1"}, {r.wts[1], "DEPS=deps-v2"}, {r.wts[0], "DEPS=deps-v1"}} {
		out, code := e.run(step.wt, "typecheck")
		if code != 0 || !strings.Contains(out, step.want) {
			t.Fatalf("%s: want %s (exit %d)\n%s", filepath.Base(step.wt), step.want, code, out)
		}
	}
}

// 前回の実行が作った生成物で、次の検証が偽陽性・偽陰性にならない。
func TestNoStaleArtifacts(t *testing.T) {
	e := newEnv(t)
	r := e.newRepo("demo", 2, sandboxProject)
	e.run("", "up")
	for i := 0; i < 2; i++ {
		for _, wt := range r.wts {
			out, code := e.run(wt, "test")
			if code != 0 || strings.Contains(out, "STALE") {
				t.Fatalf("前回の生成物が残っている（%s, %d 回目）: %d\n%s", filepath.Base(wt), i+1, code, out)
			}
		}
	}
}

// Ctrl+C（SIGINT）で取り消され、子孫プロセスが残らない。
func TestCtrlCCancelsAndNoLeftovers(t *testing.T) {
	e := newEnv(t)
	e.run("", "up")
	marker := fmt.Sprintf("sleep 37.%d", os.Getpid()%1000)
	cmd, buf := e.start(e.root, nil, "run", "--", "sh", "-c", "("+marker+" &) ; "+marker+" & echo started; wait")
	waitFor(t, 20*time.Second, func() bool { return strings.Contains(readBuf(buf), "started") }, "job start")
	waitFor(t, 5*time.Second, func() bool { return len(processesMatching(marker)) >= 2 }, "children")
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	code := exitCode(cmd)
	if code != 130 {
		t.Errorf("exit code = %d, want 130\n%s", code, readBuf(buf))
	}
	waitFor(t, 15*time.Second, func() bool { return len(processesMatching(marker)) == 0 }, "children terminated")
	h := e.history()
	if len(h) == 0 || h[0].State != "canceled" {
		t.Errorf("history: %+v", h)
	}
}

// リーダーが正常終了した後に残った子孫（バックグラウンドに回したもの）も回収する。
func TestBackgroundChildrenReaped(t *testing.T) {
	e := newEnv(t)
	e.run("", "up")
	marker := fmt.Sprintf("sleep 39.%d", os.Getpid()%1000)
	out, code := e.run(e.root, "run", "--", "sh", "-c", "nohup "+marker+" >/dev/null 2>&1 & echo spawned")
	if code != 0 || !strings.Contains(out, "spawned") {
		t.Fatalf("%d %s", code, out)
	}
	waitFor(t, 15*time.Second, func() bool { return len(processesMatching(marker)) == 0 }, "background child reaped")
}

// daemon が異常終了しても、再起動時に所有プロセスを回収し、ロックが残らない。
func TestDaemonRestartRecovers(t *testing.T) {
	e := newEnv(t)
	e.run("", "up")
	marker := fmt.Sprintf("sleep 41.%d", os.Getpid()%1000)
	cmd, buf := e.start(e.root, nil, "run", "--kind", "typecheck-full", "--", "sh", "-c", "echo started; exec "+marker)
	waitFor(t, 20*time.Second, func() bool { return strings.Contains(readBuf(buf), "started") }, "job start")
	pidb, err := os.ReadFile(filepath.Join(e.home, "share", "run", "daemon.pid"))
	if err != nil {
		t.Fatal(err)
	}
	dpid, _ := strconv.Atoi(strings.TrimSpace(string(pidb)))
	// テストが起動した daemon だけを SIGKILL する（PID ファイルで特定）
	if err := syscall.Kill(dpid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = exitCode(cmd)
	if len(processesMatching(marker)) == 0 {
		t.Fatal("前提: daemon の異常終了後もジョブのプロセスが残っているはず")
	}
	out, code := e.run("", "up")
	if code != 0 {
		t.Fatalf("up: %s", out)
	}
	waitFor(t, 15*time.Second, func() bool { return len(processesMatching(marker)) == 0 }, "leftover terminated by recover")
	// Wait for fresh, stable observations after restart. The next request
	// must still pass --no-queue, without inheriting the old lock.
	waitFor(t, 10*time.Second, func() bool {
		out, rc := e.run("", "queue", "--json")
		var q struct {
			Machine struct {
				Admission string `json:"admission"`
			} `json:"machine"`
		}
		return rc == 0 && json.Unmarshal([]byte(out), &q) == nil && q.Machine.Admission == "normal"
	}, "post-restart admission gate")
	out, code = e.run(e.root, "run", "--kind", "typecheck-full", "--no-queue", "--", "echo", "ok")
	if code != 0 || !strings.Contains(out, "ok") {
		t.Fatalf("ロックが残っている: %d\n%s", code, out)
	}
	found := false
	for _, j := range e.history() {
		if j.State == "interrupted" {
			found = true
		}
	}
	if !found {
		t.Error("中断されたジョブが interrupted になっていない")
	}
}

// 管理対象外のプロセスは、daemon の停止・取り消し・cleanup のいずれでも停止しない。
func TestUnmanagedProcessUntouched(t *testing.T) {
	e := newEnv(t)
	marker := fmt.Sprintf("sleep 43.%d", os.Getpid()%1000)
	ext := startExternal(t, marker)
	e.run("", "up")
	out, code := e.run(e.root, "run", "--", "sh", "-c", "echo job")
	if code != 0 {
		t.Fatalf("%s", out)
	}
	e.run("", "cleanup")
	e.run("", "ps", "--all")
	e.run("", "down")
	if !alive(ext) {
		t.Fatal("管理対象外のプロセスが停止された")
	}
}

func startExternal(t *testing.T, marker string) int {
	t.Helper()
	parts := strings.Fields(marker)
	cmd := execCommand(parts[0], parts[1:]...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd.Process.Pid
}

// 失敗時に元のコマンドの終了コードを返す。タイムアウト・コマンド無しも区別する。
func TestExitCodes(t *testing.T) {
	e := newEnv(t)
	e.run("", "up")
	cases := []struct {
		args []string
		want int
	}{
		{[]string{"run", "--", "sh", "-c", "exit 0"}, 0},
		{[]string{"run", "--", "sh", "-c", "exit 3"}, 3},
		{[]string{"run", "--", "sh", "-c", "exit 255"}, 255},
		{[]string{"run", "--", "devpool-no-such-command-xyz"}, 127},
		{[]string{"run", "--timeout", "1", "--", "sleep", "10"}, 124},
		{[]string{"run", "--", "sh", "-c", "kill -TERM $$"}, 143},
	}
	for _, c := range cases {
		out, code := e.run(e.root, c.args...)
		if code != c.want {
			t.Errorf("%v: exit %d, want %d\n%s", c.args, code, c.want, out)
		}
	}
}

// 異なるプロジェクトを横断して重い処理を排他制御する。
func TestCrossProjectExclusion(t *testing.T) {
	e := newEnv(t)
	be := e.newRepo("demo-be", 1, sandboxProject)
	fe := e.newRepo("demo-fe", 1, sandboxProject)
	e.run("", "up")
	var wg sync.WaitGroup
	outs := make([]string, 2)
	for i, wt := range []string{be.wts[0], fe.wts[0]} {
		wg.Add(1)
		go func(i int, wt string) {
			defer wg.Done()
			outs[i], _ = e.runEnv(wt, []string{"SLEEP=1"}, "typecheck")
		}(i, wt)
	}
	wg.Wait()
	joined := outs[0] + outs[1]
	if !strings.Contains(joined, "実行中です") && !strings.Contains(joined, "待機") {
		// 待機理由が出ていなくても、実行区間の重なりが無いことを確かめる
		t.Logf("待機理由の表示なし:\n%s", joined)
	}
	re := regexp.MustCompile(`"started_at":\s*"([^"]+)",\s*"finished_at":\s*"([^"]+)"`)
	out, _ := e.run("", "history", "--json")
	ms := re.FindAllStringSubmatch(out, -1)
	if len(ms) < 2 {
		t.Fatalf("history:\n%s", out)
	}
	s0, _ := time.Parse(time.RFC3339Nano, ms[0][1])
	f0, _ := time.Parse(time.RFC3339Nano, ms[0][2])
	s1, _ := time.Parse(time.RFC3339Nano, ms[1][1])
	f1, _ := time.Parse(time.RFC3339Nano, ms[1][2])
	if s0.Before(f1) && s1.Before(f0) {
		t.Errorf("FE と BE の重い処理が同時に動いた")
	}
}

// 実行中の親ジョブの中から devpool を呼んでもデッドロックしない（親の資源で直接実行する）。
func TestParentChildNoDeadlock(t *testing.T) {
	e := newEnv(t)
	e.run("", "up")
	inner := fmt.Sprintf("%s run --kind typecheck-full -- echo child-ran", devpoolBin)
	done := make(chan struct{})
	var out string
	var code int
	go func() {
		out, code = e.run(e.root, "run", "--kind", "typecheck-full", "--", "sh", "-c", inner)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("親子のジョブがデッドロックした")
	}
	if code != 0 || !strings.Contains(out, "child-ran") {
		t.Fatalf("%d\n%s", code, out)
	}
}

// 一連の検証で、元のリポジトリ（.git を含む）に変更が生じない。
func TestRepositoryUnchanged(t *testing.T) {
	e := newEnv(t)
	r := e.newRepo("demo", 2, sandboxProject)
	write(t, filepath.Join(r.wts[0], "a.txt"), "dirty\n")
	write(t, filepath.Join(r.wts[0], ".env"), "SECRET=do-not-copy\n")
	before := treeHash(t, filepath.Join(e.root, "demo"))
	e.run("", "up")
	for _, wt := range r.wts {
		for _, args := range [][]string{{"typecheck"}, {"test"}, {"lint"}, {"typecheck", "--cold"}} {
			if out, code := e.run(wt, args...); code != 0 {
				t.Fatalf("%v in %s: %d\n%s", args, wt, code, out)
			}
		}
	}
	after := treeHash(t, filepath.Join(e.root, "demo"))
	if before != after {
		t.Fatal("元のリポジトリが変更された")
	}
	// .env は sandbox に持ち込まれない
	if _, err := os.Stat(filepath.Join(e.home, "share", "sandboxes", "demo", "0", "src", ".env")); err == nil {
		t.Error(".env が sandbox に複製された")
	}
}

// 13 補足 + Singleflight: 同じ内容・同じコマンドの同時要求は 1 回の実行にまとめ、両方に結果を返す。
func TestSingleflightSameSnapshot(t *testing.T) {
	e := newEnv(t)
	r := e.newRepo("demo", 1, sandboxProject)
	e.run("", "up")
	c1, b1 := e.start(r.wts[0], []string{"SLEEP=1.5"}, "typecheck")
	waitFor(t, 20*time.Second, func() bool { return strings.Contains(readBuf(b1), "受け付けました") }, "job1 accepted")
	out2, code2 := e.runEnv(r.wts[0], []string{"SLEEP=1.5"}, "typecheck")
	code1 := exitCode(c1)
	if code1 != 0 || code2 != 0 {
		t.Fatalf("%d %d\n%s\n%s", code1, code2, readBuf(b1), out2)
	}
	if !strings.Contains(out2, "相乗り") {
		t.Errorf("2 回目の要求が相乗りしていない:\n%s", out2)
	}
	if !strings.Contains(out2, "END") {
		t.Errorf("相乗りした依頼元に出力が届いていない:\n%s", out2)
	}
}

// Latest Wins: 同じ Worktree の待機中の検証は、新しいスナップショットの要求に置き換わる（exit 76）。
func TestLatestWinsSupersedes(t *testing.T) {
	e := newEnv(t)
	r := e.newRepo("demo", 2, sandboxProject)
	e.run("", "up")
	// wt2 のジョブで sandbox を占有しておき、wt1 の要求を待機させる
	c0, b0 := e.start(r.wts[1], []string{"SLEEP=2"}, "typecheck")
	waitFor(t, 20*time.Second, func() bool { return strings.Contains(readBuf(b0), "START") }, "blocker start")
	write(t, filepath.Join(r.wts[0], "a.txt"), "old\n")
	c1, b1 := e.start(r.wts[0], nil, "typecheck")
	waitFor(t, 10*time.Second, func() bool { return strings.Contains(readBuf(b1), "受け付けました") }, "old accepted")
	write(t, filepath.Join(r.wts[0], "a.txt"), "new\n")
	out2, code2 := e.run(r.wts[0], "typecheck")
	code1 := exitCode(c1)
	_ = exitCode(c0)
	if code1 != 76 {
		t.Errorf("古い要求の exit = %d, want 76\n%s", code1, readBuf(b1))
	}
	if code2 != 0 || !strings.Contains(out2, "A=new|") {
		t.Errorf("新しい要求: %d\n%s", code2, out2)
	}
	// Looking up an old ID after the replacement has finished must still
	// report the original outcome, even with --wait.
	match := regexp.MustCompile("job ([0-9]+) を受け付けました").FindStringSubmatch(readBuf(b1))
	if len(match) != 2 {
		t.Fatal(readBuf(b1))
	}
	for _, extra := range [][]string{nil, {"--wait"}, {"--wait", "--follow"}} {
		out, rc := e.run(r.wts[0], append([]string{"result", match[1], "--quiet", "--json"}, extra...)...)
		if rc != 76 || !strings.Contains(out, "superseded") || strings.Contains(out, "A=new|") {
			t.Errorf("stale result: %d %s", rc, out)
		}
	}
}

// Backpressure: --no-queue はすぐに開始できなければ理由付きで拒否する（exit 75）。
func TestNoQueueBackpressure(t *testing.T) {
	e := newEnv(t)
	e.run("", "up")
	c, b := e.start(e.root, nil, "run", "--kind", "typecheck-full", "--", "sh", "-c", "echo started; sleep 2")
	waitFor(t, 20*time.Second, func() bool { return strings.Contains(readBuf(b), "started") }, "blocker")
	out, code := e.run(e.root, "run", "--kind", "build", "--no-queue", "--", "echo", "x")
	_ = exitCode(c)
	if code != 75 {
		t.Errorf("exit = %d, want 75\n%s", code, out)
	}
}

// 依頼元の切断: --async でないジョブは、依頼元が切断して猶予が過ぎると取り消される。
func TestDetachGraceCancels(t *testing.T) {
	e := newEnv(t)
	e.run("", "up")
	marker := fmt.Sprintf("sleep 47.%d", os.Getpid()%1000)
	cmd, b := e.start(e.root, nil, "run", "--", "sh", "-c", "echo started; exec "+marker)
	waitFor(t, 20*time.Second, func() bool { return strings.Contains(readBuf(b), "started") }, "start")
	_ = cmd.Process.Kill() // CLI が強制終了された（取り消しを送れない）
	_ = cmd.Wait()
	waitFor(t, 20*time.Second, func() bool { return len(processesMatching(marker)) == 0 }, "detached job canceled after grace")
}

// --async のジョブは依頼元がいなくても続行し、devpool result --wait で結果と終了コードを受け取れる。
func TestAsyncResult(t *testing.T) {
	e := newEnv(t)
	e.run("", "up")
	out, code := e.run(e.root, "run", "--async", "--", "sh", "-c", "sleep 1; echo async-done; exit 5")
	if code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	id := strings.TrimSpace(strings.Split(out, "\n")[0])
	out, code = e.run(e.root, "result", id, "--wait", "--follow")
	if code != 5 || !strings.Contains(out, "async-done") {
		t.Fatalf("result: %d\n%s", code, out)
	}
}

// PWD が論理パスでも、Git が返す実パスに対する相対位置を維持する。
func TestSandboxLogicalWorkingDirectory(t *testing.T) {
	e := newEnv(t)
	r := e.newRepo("demo", 1, sandboxProject)
	alias := filepath.Join(e.root, "via-link")
	if err := os.Symlink(r.wts[0], alias); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(alias, "src")
	write(t, filepath.Join(dir, "source.txt"), "uncommitted")
	out, code := e.runEnv(dir, []string{"PWD=" + dir}, "run", "--kind", "unit-test", "--mode", "sandbox", "--", "sh", "-c", `test "$(cat source.txt)" = uncommitted && echo copy > source.txt && echo sandbox-ok`)
	if code != 0 || !strings.Contains(out, "sandbox-ok") {
		t.Fatalf("exit %d: %s", code, out)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "source.txt")); err != nil || string(data) != "uncommitted" {
		t.Fatal("source changed")
	}
}

// グローバル MCP 設定を登録外で使っても、元のコマンドに引数と終了状態をそのまま渡す。
func TestGlobalMCPProjectScope(t *testing.T) {
	e := newEnv(t)
	r := e.newRepo("demo", 1, sandboxProject)
	args := []string{"mcp", "chrome-devtools", "--registered-only", "--strict", "--", "/bin/sh", "-c", `echo "original $1";exit 17`, "sh", "two words"}
	out, code := e.runEnv(e.root, []string{"CLAUDE_PROJECT_DIR="}, args...)
	if code != 17 || !strings.Contains(out, "original two words") {
		t.Fatalf("outside: %d %s", code, out)
	}
	// 登録済みなら --strict が未対応のコマンドを拒否する。
	for _, pair := range [][2]string{{r.wts[0], ""}, {e.root, r.wts[0]}} {
		out, code = e.runEnv(pair[0], []string{"CLAUDE_PROJECT_DIR=" + pair[1]}, args...)
		if code != 69 || strings.Contains(out, "original two words") {
			t.Fatalf("inside: %d %s", code, out)
		}
	}
}
