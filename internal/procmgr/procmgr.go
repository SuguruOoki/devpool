// Package procmgr は devpool が起動するプロセスの生成・所有権確認・停止を扱う。
//
// 安全のための原則:
//   - 停止してよいのは、devpool が起動し所有権を確認できたプロセスだけ。
//   - 所有権は PID と開始時刻の一致で確かめる。子孫は、リーダーの生存中は親子関係と PGID、
//     リーダーの終了直後は PGID（AdoptGroup）、以後は記録（Tracker）とその子孫で追う。
//     PID が再利用された別プロセスは開始時刻が一致しないため停止しない。
//   - 環境変数 DEVPOOL_OWNER_TOKEN も設定するが、macOS 26 以降は同じユーザーでも他プロセスの
//     環境変数を読めないため、照合は読める場合の補助にとどまる。
//   - 名前による一括停止（killall / pkill）は行わない。
package procmgr

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/sysinfo"
)

// NewToken は所有権トークンを作る。
func NewToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// Spec は起動するプロセスの指定。
type Spec struct {
	Argv       []string
	Dir        string
	Env        []string // 完全な環境（呼び出し側で組み立てる）。トークン等はここに追加される
	Stdout     io.Writer
	Stderr     io.Writer
	Stdin      io.Reader
	ExtraFiles []*os.File
	Role       string
	RefID      string
}

// Proc は起動したプロセス。
type Proc struct {
	Cmd     *exec.Cmd
	Owner   core.Ownership
	Tracker *Tracker
	done    chan struct{}
	err     error
	state   *os.ProcessState
	once    sync.Once
	// copying は出力のコピー（自前のパイプ）の完了を待つ。readers は打ち切り用。
	copying sync.WaitGroup
	readers []*os.File
}

// pipeTo は w が *os.File でなければ自前のパイプを作り、読み取り側を w へコピーする
// ゴルーチンを起こす。exec.Cmd にコピーを任せると、パイプを継承した子孫が残っている間
// Wait が戻らない（リーダーの終了を検知できない）ため。
func (p *Proc) pipeTo(w io.Writer) (io.Writer, *os.File, error) {
	if w == nil {
		return nil, nil, nil
	}
	if f, ok := w.(*os.File); ok {
		return f, nil, nil
	}
	r, wf, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	p.readers = append(p.readers, r)
	p.copying.Add(1)
	go func() {
		defer p.copying.Done()
		_, _ = io.Copy(w, r)
		r.Close()
	}()
	return wf, wf, nil
}

// WaitOutput は出力のコピーが終わる（全ての書き手がパイプを閉じる）まで最大 timeout 待つ。
// 時間内に終わらなければ読み取り側を閉じて打ち切る。false は打ち切ったことを表す。
func (p *Proc) WaitOutput(timeout time.Duration) bool {
	ch := make(chan struct{})
	go func() { p.copying.Wait(); close(ch) }()
	select {
	case <-ch:
		return true
	case <-time.After(timeout):
		for _, r := range p.readers {
			_ = r.Close()
		}
		<-ch
		return false
	}
}

// Start はプロセスを新しいプロセスグループで起動し、所有権を記録する。
func Start(s Spec) (*Proc, error) {
	if len(s.Argv) == 0 {
		return nil, errors.New("empty argv")
	}
	token := NewToken()
	cmd := exec.Command(s.Argv[0], s.Argv[1:]...)
	cmd.Dir = s.Dir
	cmd.Env = append(append([]string{}, s.Env...), core.EnvOwnerToken+"="+token)
	p := &Proc{Cmd: cmd, Tracker: NewTracker(), done: make(chan struct{})}
	var childEnds []*os.File
	closeAll := func() {
		for _, f := range childEnds {
			_ = f.Close()
		}
		for _, r := range p.readers {
			_ = r.Close()
		}
	}
	var sameWriter bool
	if s.Stdout != nil && s.Stderr != nil {
		sameWriter = s.Stdout == s.Stderr
	}
	out, wo, err := p.pipeTo(s.Stdout)
	if err != nil {
		closeAll()
		return nil, err
	}
	if wo != nil {
		childEnds = append(childEnds, wo)
	}
	cmd.Stdout = out
	if sameWriter {
		// 同じ書き込み先なら 1 本のパイプを共有し、出力の順序を保つ。
		cmd.Stderr = out
	} else {
		errw, we, err := p.pipeTo(s.Stderr)
		if err != nil {
			closeAll()
			return nil, err
		}
		if we != nil {
			childEnds = append(childEnds, we)
		}
		cmd.Stderr = errw
	}
	cmd.Stdin = s.Stdin
	cmd.ExtraFiles = s.ExtraFiles
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		closeAll()
		return nil, err
	}
	// 子に渡した書き込み側は親では閉じる（子孫が全員閉じたらコピーが EOF で終わる）。
	for _, f := range childEnds {
		_ = f.Close()
	}
	pid := cmd.Process.Pid
	owner := core.Ownership{PID: pid, PGID: pid, Token: token, Role: s.Role, RefID: s.RefID}
	if b, err := sysinfo.GetBasic(pid); err == nil {
		owner.StartTime = b.StartTime
		owner.PGID = b.PGID
	} else {
		owner.StartTime = time.Now()
	}
	p.Owner = owner
	go func() {
		err := cmd.Wait()
		p.err = err
		p.state = cmd.ProcessState
		close(p.done)
	}()
	return p, nil
}

// Done はプロセス（グループリーダー）の終了で閉じる。
func (p *Proc) Done() <-chan struct{} { return p.done }

// ExitCode は終了コード。シグナルで終了した場合は 128+signal。
func (p *Proc) ExitCode() int {
	<-p.done
	return ExitCodeOf(p.state, p.err)
}

// ExitCodeOf は ProcessState から終了コードを得る。
func ExitCodeOf(st *os.ProcessState, err error) int {
	if st == nil {
		if err != nil {
			return core.ExitInternal
		}
		return 0
	}
	if ws, ok := st.Sys().(syscall.WaitStatus); ok {
		if ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ws.ExitStatus()
	}
	return st.ExitCode()
}

// Wait はコンテキストが終わるかプロセスが終わるまで待つ。
func (p *Proc) Wait(ctx context.Context) error {
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// startTolerance は開始時刻の一致判定の許容差。libproc はマイクロ秒精度で返すため、
// 同じプロセスなら一致する。PID が再利用された別プロセスは開始時刻が必ず異なる。
const startTolerance = 50 * time.Millisecond

func sameStart(a, b time.Time) bool { return absDur(a.Sub(b)) <= startTolerance }

// Verify は所有権の記録と現在のプロセスが一致するかを確かめる。
// 一致しない（PID 再利用・別人のプロセス・既に終了）場合は false。
//
// 判定の根拠は「同一ユーザー」かつ「PID と開始時刻の一致」。開始時刻の一致は PID 再利用を
// 排除するのに十分な証拠になる。環境変数のトークンは読める場合だけ照合し（Apple の
// platform binary や Chrome など hardened runtime のアプリは環境変数が読めない）、
// 読めて値が異なる場合は不一致とする。
func Verify(o core.Ownership) bool {
	b, err := sysinfo.GetBasic(o.PID)
	if err != nil {
		return false
	}
	if b.UID != os.Getuid() || o.PGID > 0 && b.PGID != o.PGID {
		return false
	}
	if o.StartTime.IsZero() || !sameStart(b.StartTime, o.StartTime) {
		return false
	}
	if o.Token != "" {
		if v, ok := sysinfo.EnvValue(o.PID, core.EnvOwnerToken); ok && v != o.Token {
			return false
		}
	}
	if o.Role == "verification" {
		if o.RefID == "" || o.PGID != o.PID || o.Token == "" {
			return false
		}
		if id, ok := sysinfo.EnvValue(o.PID, core.EnvJobID); ok && id != o.RefID {
			return false
		}
	}
	return true
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// Identity は PID と開始時刻の組（PID 再利用に強いプロセスの識別子）。
type Identity struct {
	PID   int
	Start time.Time
}

// Tracker は所有プロセス群のメンバーを時系列で覚える。親が先に終了して
// launchd に付け替えられた子孫も、過去に観測していれば停止対象として追跡できる。
type Tracker struct {
	mu    sync.Mutex
	known map[int]time.Time
}

// NewTracker は Tracker を作る。
func NewTracker() *Tracker { return &Tracker{known: map[int]time.Time{}} }

// Add は観測したメンバーを記録する。
func (t *Tracker) Add(ps []core.ProcInfo) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, p := range ps {
		t.known[p.PID] = p.StartTime
	}
}

// Known は記録済みの識別子。
func (t *Tracker) Known() []Identity {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]Identity, 0, len(t.known))
	for pid, st := range t.known {
		out = append(out, Identity{PID: pid, Start: st})
	}
	return out
}

// Members は所有プロセス群を列挙する。次のいずれかに当てはまる同一ユーザーのプロセス:
//   - リーダー本人（PID と開始時刻が一致）
//   - リーダーが生きている間のリーダーの子孫
//   - リーダーが生きている間の、同じプロセスグループでリーダー以降に開始したもの
//     （リーダーの死後は PGID が再利用されうるため、tracker の記録で追う）
//   - リーダー以降に開始し、環境変数に同じ所有権トークンを持つもの（setsid で抜けたものを拾う）
//   - tracker に記録済みで、PID と開始時刻が一致するもの（親を失った子孫）
func Members(o core.Ownership, trackers ...*Tracker) []core.ProcInfo {
	smp := sysinfo.NewSampler()
	table, err := smp.ProcessTable(sysinfo.Options{OnlyUID: os.Getuid()})
	if err != nil {
		return nil
	}
	return MembersFrom(table, o, trackers...)
}

// MembersFrom は取得済みのプロセス表から所有プロセス群を求める。
// 同じ表で複数のジョブを調べる場合は NewProcessTree の結果を共有する。
func MembersFrom(table []core.ProcInfo, o core.Ownership, trackers ...*Tracker) []core.ProcInfo {
	return NewProcessTree(table).Members(o, trackers...)
}

// Members は同じ観測の親子関係を複数のジョブで共有する。結果は元の一覧順。
func (tree *ProcessTree) Members(o core.Ownership, trackers ...*Tracker) []core.ProcInfo {
	table := tree.table
	known := map[int]time.Time{}
	for _, t := range trackers {
		if t == nil {
			continue
		}
		for _, id := range t.Known() {
			known[id.PID] = id.Start
		}
	}
	if o.StartTime.IsZero() || o.PID <= 1 {
		// 開始時刻の無い記録では PID 再利用を排除できないため、何も所有物とみなさない
		return nil
	}
	leaderAlive := false
	for _, p := range table {
		if p.PID == o.PID && (o.PGID == 0 || p.PGID == o.PGID) && sameStart(p.StartTime, o.StartTime) {
			leaderAlive = true
			break
		}
	}
	// リーダー直系と記録済みプロセスの子孫では開始時刻の条件が異なる。
	// 同じ PGID やトークンだけで一致したプロセスは新たな起点にしない。
	var family map[int]bool
	if leaderAlive {
		family = tree.descendants(o.PID)
	}
	tracked := tree.tracked(known)
	notBefore := o.StartTime.Add(-startTolerance)
	var out []core.ProcInfo
	for _, p := range table {
		if p.PID == os.Getpid() {
			continue
		}
		switch {
		case family[p.PID]:
		case leaderAlive && p.PGID == o.PGID && !p.StartTime.Before(notBefore):
		case knownMatch(known, p):
		case !p.StartTime.Before(notBefore) && tracked[p.PID]:
			// 記録済みのメンバー（PID と開始時刻が一致）の子孫。setsid でグループを抜けた孫も拾う。
		case o.Token != "" && !p.StartTime.Before(notBefore) && sysinfo.HasEnv(p.PID, core.EnvOwnerToken, o.Token):
			// macOS 26 では他プロセスの環境変数を読めないため、通常はここに当たらない。
		default:
			continue
		}
		out = append(out, p)
	}
	return out
}

func knownMatch(known map[int]time.Time, p core.ProcInfo) bool {
	st, ok := known[p.PID]
	return ok && sameStart(st, p.StartTime)
}

// AdoptGroup はリーダーの終了直後に呼び、同じプロセスグループに残ったプロセス
// （リーダー以降に開始したもの）とその子孫を tracker に記録する。
// XNU は生存中のプロセスグループ ID と同じ PID を新しいプロセスに割り当てないため、
// グループに生存者がいる間は PGID が別のグループに再利用されることはない。
// リーダーの死後は MembersFrom が PGID を使わないので、直後にここで取り込む。
func (p *Proc) AdoptGroup() []core.ProcInfo {
	smp := sysinfo.NewSampler()
	table, err := smp.ProcessTable(sysinfo.Options{OnlyUID: os.Getuid()})
	if err != nil || p.Owner.StartTime.IsZero() || p.Owner.PGID <= 1 {
		return nil
	}
	notBefore := p.Owner.StartTime.Add(-startTolerance)
	known := map[int]time.Time{}
	for _, id := range p.Tracker.Known() {
		known[id.PID] = id.Start
	}
	for _, q := range table {
		if q.PID == os.Getpid() || q.PID == p.Owner.PID || q.StartTime.Before(notBefore) {
			continue
		}
		if q.PGID == p.Owner.PGID {
			known[q.PID] = q.StartTime
		}
	}
	// 戻り値は取り込み後に生きている記録済みのメンバー全員（以前の呼び出しで記録したものも含む）。
	tracked := NewProcessTree(table).tracked(known)
	var adopted []core.ProcInfo
	for _, q := range table {
		if q.PID == os.Getpid() || q.PID == p.Owner.PID || q.StartTime.Before(notBefore) {
			continue
		}
		if tracked[q.PID] {
			adopted = append(adopted, q)
		}
	}
	p.Tracker.Add(adopted)
	return adopted
}

// TerminateResult は停止処理の結果。
type TerminateResult struct {
	Signaled  []int // シグナルを送った PID（負の値はプロセスグループ）
	Remaining []int // 猶予後も残った PID
	Skipped   string
}

// Terminate は所有権を確認したうえで、グループと子孫に SIGTERM を送り、
// grace 経過後も残るものに SIGKILL を送る。所有権が確認できなければ何もしない。
func Terminate(o core.Ownership, grace time.Duration, trackers ...*Tracker) TerminateResult {
	var res TerminateResult
	// A readable, live leader with conflicting identity is a veto for
	// individual signals as well as process-group signals. After the leader
	// has exited we may still have previously identified children to reap.
	if _, err := sysinfo.GetBasic(o.PID); err == nil && !Verify(o) {
		if _, err = sysinfo.GetBasic(o.PID); err == nil {
			res.Skipped = "ownership mismatch"
			return res
		}
	}
	members := Members(o, trackers...)
	if len(members) == 0 {
		res.Skipped = "no owned process found (already exited or ownership mismatch)"
		return res
	}
	signal := func(sig syscall.Signal) {
		leaderAlive := Verify(o)
		groupSent := false
		if leaderAlive && o.PGID == o.PID {
			// リーダーを確認できた場合のみ、グループ全体へ送る
			if err := syscall.Kill(-o.PGID, sig); err == nil {
				res.Signaled = append(res.Signaled, -o.PGID)
				groupSent = true
			}
		}
		for _, m := range Members(o, trackers...) {
			if groupSent && m.PGID == o.PGID {
				continue
			}
			if m.PID == o.PID && !leaderAlive {
				continue
			}
			current, err := sysinfo.GetBasic(m.PID)
			if err != nil || current.UID != os.Getuid() || current.PGID != m.PGID || !sameStart(current.StartTime, m.StartTime) {
				continue
			}
			if err := syscall.Kill(m.PID, sig); err == nil {
				res.Signaled = append(res.Signaled, m.PID)
			}
		}
	}
	if t := firstTracker(trackers); t != nil {
		t.Add(members)
	}
	signal(syscall.SIGTERM)
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if len(Members(o, trackers...)) == 0 {
			return res
		}
		time.Sleep(100 * time.Millisecond)
	}
	signal(syscall.SIGKILL)
	time.Sleep(200 * time.Millisecond)
	for _, m := range Members(o, trackers...) {
		res.Remaining = append(res.Remaining, m.PID)
	}
	return res
}

func firstTracker(ts []*Tracker) *Tracker {
	for _, t := range ts {
		if t != nil {
			return t
		}
	}
	return nil
}

// Refresh は起動したプロセス群の現在のメンバーを tracker に記録する（定期的に呼ぶ）。
func (p *Proc) Refresh() []core.ProcInfo {
	ms := Members(p.Owner, p.Tracker)
	p.Tracker.Add(ms)
	return ms
}

// TerminateProc は自分で起動した Proc を停止する（リーダーが終了済みでも子孫を追う）。
func TerminateProc(p *Proc, grace time.Duration) TerminateResult {
	select {
	case <-p.done:
		// リーダーが終了済みなら、グループに残ったものを先に取り込む。
		p.AdoptGroup()
	default:
	}
	res := Terminate(p.Owner, grace, p.Tracker)
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
	}
	return res
}

// Footprint は所有プロセス群の物理フットプリント合計（MB）と内訳。
func Footprint(o core.Ownership, trackers ...*Tracker) (float64, []core.ProcInfo) {
	ms := Members(o, trackers...)
	total := 0.0
	for _, m := range ms {
		if m.FootprintMB > 0 {
			total += m.FootprintMB
		}
	}
	return total, ms
}

// Describe は所有権の短い表示。
func Describe(o core.Ownership) string {
	return fmt.Sprintf("%s:%s pid=%d pgid=%d", o.Role, o.RefID, o.PID, o.PGID)
}
