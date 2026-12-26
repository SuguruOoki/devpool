// Package store は daemon の永続状態（SQLite: state.db）を扱う。
// 書き込むのは daemon だけ。秘密情報（環境変数など）は保存しない。
package store

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/sqlite"
)

// Store は state.db。
type Store struct {
	db *sqlite.DB
}

// SchemaVersion is the SQLite user_version. Zero denotes a legacy database.
const SchemaVersion = 1

const schema = `
CREATE TABLE IF NOT EXISTS jobs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  project TEXT, worktree TEXT, worktree_name TEXT, kind TEXT, scope TEXT,
  command TEXT, cwd TEXT, mode TEXT, cold INTEGER, snapshot_id TEXT,
  priority INTEGER, estimate_mb INTEGER, estimate_basis TEXT,
  state TEXT, exit_code INTEGER, peak_mb INTEGER,
  enqueued_at INTEGER, started_at INTEGER, finished_at INTEGER,
  agent TEXT, session TEXT, parent_job INTEGER, message TEXT, log_path TEXT,
  superseded_by INTEGER, source TEXT, exclusive INTEGER, attached INTEGER
);
CREATE INDEX IF NOT EXISTS jobs_kind ON jobs(project, kind, mode, cold, state);
CREATE TABLE IF NOT EXISTS owned (
  ref TEXT PRIMARY KEY, pid INTEGER, pgid INTEGER, start_ms INTEGER, token TEXT,
  role TEXT, created_at INTEGER
);
CREATE TABLE IF NOT EXISTS events (
  id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER, level TEXT, kind TEXT, message TEXT
);
CREATE TABLE IF NOT EXISTS browser_history (
  id INTEGER PRIMARY KEY AUTOINCREMENT, started_at INTEGER, stopped_at INTEGER,
  engine TEXT, mode TEXT, reason TEXT, reuse_count INTEGER, peak_mb INTEGER, detail TEXT
);
CREATE TABLE IF NOT EXISTS memory_samples (at INTEGER PRIMARY KEY, data TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT);
`

// Open はデータベースを開き、スキーマを作る。
func Open(path string) (*Store, error) {
	if path != ":memory:" {
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return nil, err
		}
		err = f.Chmod(0o600)
		f.Close()
		if err != nil {
			return nil, err
		}
	}
	db, err := sqlite.Open(path)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query("PRAGMA user_version")
	if err != nil || len(rows) != 1 || len(rows[0]) != 1 {
		db.Close()
		return nil, fmt.Errorf("state database version unavailable")
	}
	version := sqlite.Int(rows[0][0])
	if version < 0 || version > SchemaVersion {
		db.Close()
		return nil, fmt.Errorf("unsupported state database version %d", version)
	}
	var stmts []sqlite.Statement
	for _, stmt := range strings.Split(schema, ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		stmts = append(stmts, sqlite.Statement{Query: stmt})
	}
	if version == 0 {
		stmts = append(stmts, sqlite.Statement{Query: fmt.Sprintf("PRAGMA user_version=%d", SchemaVersion)})
	}
	if err := db.Batch(stmts); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// Close は閉じる。
func (s *Store) Close() error { return s.db.Close() }

// JobRecord は jobs テーブルの 1 行。
type JobRecord struct {
	ID            int64         `json:"id"`
	Project       string        `json:"project"`
	Worktree      string        `json:"worktree"`
	WorktreeName  string        `json:"worktree_name"`
	Kind          core.JobKind  `json:"kind"`
	Scope         string        `json:"scope"`
	Command       string        `json:"command"` // redact 済み
	Cwd           string        `json:"cwd"`
	Mode          core.ExecMode `json:"mode"`
	Cold          bool          `json:"cold"`
	SnapshotID    string        `json:"snapshot_id,omitempty"`
	Priority      int           `json:"priority"`
	EstimateMB    int64         `json:"estimate_mb"`
	EstimateBasis string        `json:"estimate_basis"`
	State         core.JobState `json:"state"`
	ExitCode      int           `json:"exit_code"`
	PeakMB        int64         `json:"peak_mb"`
	EnqueuedAt    time.Time     `json:"enqueued_at"`
	StartedAt     time.Time     `json:"started_at,omitempty"`
	FinishedAt    time.Time     `json:"finished_at,omitempty"`
	Agent         string        `json:"agent,omitempty"`
	Session       string        `json:"session,omitempty"`
	ParentJob     int64         `json:"parent_job,omitempty"`
	Message       string        `json:"message,omitempty"`
	LogPath       string        `json:"log_path,omitempty"`
	SupersededBy  int64         `json:"superseded_by,omitempty"`
	Source        string        `json:"source,omitempty"`
	Exclusive     bool          `json:"exclusive"`
	Attached      int           `json:"attached"`
}

// WaitDuration は待機時間。
func (r JobRecord) WaitDuration() time.Duration {
	if r.StartedAt.IsZero() {
		if r.FinishedAt.IsZero() {
			return time.Since(r.EnqueuedAt)
		}
		return r.FinishedAt.Sub(r.EnqueuedAt)
	}
	return r.StartedAt.Sub(r.EnqueuedAt)
}

// RunDuration は実行時間。
func (r JobRecord) RunDuration() time.Duration {
	if r.StartedAt.IsZero() {
		return 0
	}
	if r.FinishedAt.IsZero() {
		return time.Since(r.StartedAt)
	}
	return r.FinishedAt.Sub(r.StartedAt)
}

const jobCols = `id, project, worktree, worktree_name, kind, scope, command, cwd, mode, cold, snapshot_id,
 priority, estimate_mb, estimate_basis, state, exit_code, peak_mb, enqueued_at, started_at, finished_at,
 agent, session, parent_job, message, log_path, superseded_by, source, exclusive, attached`

// InsertJob は新しいジョブを追加して ID を返す。
func (s *Store) InsertJob(r JobRecord) (int64, error) {
	return s.db.ExecReturningID(`INSERT INTO jobs (project, worktree, worktree_name, kind, scope, command, cwd, mode, cold, snapshot_id,
 priority, estimate_mb, estimate_basis, state, exit_code, peak_mb, enqueued_at, started_at, finished_at,
 agent, session, parent_job, message, log_path, superseded_by, source, exclusive, attached)
 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.Project, r.Worktree, r.WorktreeName, string(r.Kind), r.Scope, r.Command, r.Cwd, string(r.Mode), r.Cold, r.SnapshotID,
		r.Priority, r.EstimateMB, r.EstimateBasis, string(r.State), r.ExitCode, r.PeakMB, r.EnqueuedAt, r.StartedAt, r.FinishedAt,
		r.Agent, r.Session, r.ParentJob, r.Message, r.LogPath, r.SupersededBy, r.Source, r.Exclusive, r.Attached)
}

// UpdateJob は行全体を更新する。
func (s *Store) UpdateJob(r JobRecord) error {
	return s.db.Exec(`UPDATE jobs SET project=?, worktree=?, worktree_name=?, kind=?, scope=?, command=?, cwd=?, mode=?, cold=?, snapshot_id=?,
 priority=?, estimate_mb=?, estimate_basis=?, state=?, exit_code=?, peak_mb=?, enqueued_at=?, started_at=?, finished_at=?,
 agent=?, session=?, parent_job=?, message=?, log_path=?, superseded_by=?, source=?, exclusive=?, attached=? WHERE id=?`,
		r.Project, r.Worktree, r.WorktreeName, string(r.Kind), r.Scope, r.Command, r.Cwd, string(r.Mode), r.Cold, r.SnapshotID,
		r.Priority, r.EstimateMB, r.EstimateBasis, string(r.State), r.ExitCode, r.PeakMB, r.EnqueuedAt, r.StartedAt, r.FinishedAt,
		r.Agent, r.Session, r.ParentJob, r.Message, r.LogPath, r.SupersededBy, r.Source, r.Exclusive, r.Attached, r.ID)
}

func scanJob(row sqlite.Row) JobRecord {
	return JobRecord{
		ID: sqlite.Int(row[0]), Project: sqlite.Str(row[1]), Worktree: sqlite.Str(row[2]), WorktreeName: sqlite.Str(row[3]),
		Kind: core.JobKind(sqlite.Str(row[4])), Scope: sqlite.Str(row[5]), Command: sqlite.Str(row[6]), Cwd: sqlite.Str(row[7]),
		Mode: core.ExecMode(sqlite.Str(row[8])), Cold: sqlite.Int(row[9]) != 0, SnapshotID: sqlite.Str(row[10]),
		Priority: int(sqlite.Int(row[11])), EstimateMB: sqlite.Int(row[12]), EstimateBasis: sqlite.Str(row[13]),
		State: core.JobState(sqlite.Str(row[14])), ExitCode: int(sqlite.Int(row[15])), PeakMB: sqlite.Int(row[16]),
		EnqueuedAt: sqlite.Time(row[17]), StartedAt: sqlite.Time(row[18]), FinishedAt: sqlite.Time(row[19]),
		Agent: sqlite.Str(row[20]), Session: sqlite.Str(row[21]), ParentJob: sqlite.Int(row[22]), Message: sqlite.Str(row[23]),
		LogPath: sqlite.Str(row[24]), SupersededBy: sqlite.Int(row[25]), Source: sqlite.Str(row[26]),
		Exclusive: sqlite.Int(row[27]) != 0, Attached: int(sqlite.Int(row[28])),
	}
}

// GetJob は 1 件を返す。
func (s *Store) GetJob(id int64) (JobRecord, bool, error) {
	rows, err := s.db.Query(`SELECT `+jobCols+` FROM jobs WHERE id = ?`, id)
	if err != nil || len(rows) == 0 {
		return JobRecord{}, false, err
	}
	return scanJob(rows[0]), true, nil
}

// HistoryFilter は履歴の絞り込み。
type HistoryFilter struct {
	Project  string
	Kind     string
	Worktree string
	Limit    int
}

// History は新しい順に返す。
func (s *Store) History(f HistoryFilter) ([]JobRecord, error) {
	q := `SELECT ` + jobCols + ` FROM jobs WHERE 1=1`
	var args []any
	if f.Project != "" {
		q += ` AND project = ?`
		args = append(args, f.Project)
	}
	if f.Kind != "" {
		q += ` AND kind = ?`
		args = append(args, f.Kind)
	}
	if f.Worktree != "" {
		q += ` AND worktree = ?`
		args = append(args, f.Worktree)
	}
	if f.Limit <= 0 {
		f.Limit = 50
	}
	q += fmt.Sprintf(` ORDER BY id DESC LIMIT %d`, f.Limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	out := make([]JobRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, scanJob(r))
	}
	return out, nil
}

// PeakSamples はメモリ予測に使う実測ピーク（同一プロジェクト・種別・条件、正常に完了したもの）。
func (s *Store) PeakSamples(project string, kind core.JobKind, mode core.ExecMode, cold bool, limit int) ([]int64, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(fmt.Sprintf(`SELECT peak_mb FROM jobs WHERE project=? AND kind=? AND mode=? AND cold=? AND state IN ('succeeded','failed') AND peak_mb > 0 ORDER BY id DESC LIMIT %d`, limit),
		project, string(kind), string(mode), cold)
	if err != nil {
		return nil, err
	}
	out := make([]int64, 0, len(rows))
	for _, r := range rows {
		out = append(out, sqlite.Int(r[0]))
	}
	return out, nil
}

// UnitPeak is local estimation input only. Legacy scopes may contain raw
// arguments and must never be logged, copied into a new row or sent over IPC.
type UnitPeak struct {
	Scope  string
	PeakMB int64
	State  core.JobState
}

// Compare the same package across worktrees. dirSuffix is "" at the root,
// or starts with "/" for a subdirectory. Never use a path as a LIKE pattern.
func (s *Store) RecentUnitPeaks(project, dirSuffix string) ([]UnitPeak, error) {
	rows, err := s.db.Query(`SELECT scope, peak_mb, state FROM jobs
	  WHERE project=? AND kind='unit-test' AND mode='inplace' AND cold=0 AND source='shim'
	    AND worktree<>'' AND cwd=worktree||?
	    AND (state='resource_exhausted' OR (state IN ('succeeded','failed') AND peak_mb>0))
	  ORDER BY id DESC LIMIT 50`, project, dirSuffix)
	if err != nil {
		return nil, err
	}
	out := make([]UnitPeak, 0, len(rows))
	for _, r := range rows {
		out = append(out, UnitPeak{Scope: sqlite.Str(r[0]), PeakMB: sqlite.Int(r[1]), State: core.JobState(sqlite.Str(r[2]))})
	}
	return out, nil
}

// RecentLintPeaks は lint の範囲ごとの予測に使う実測。anyDir ならプロジェクト内のすべてのディレクトリを対象にする。
func (s *Store) RecentLintPeaks(project, dirSuffix string, anyDir bool) ([]UnitPeak, error) {
	rows, err := s.db.Query(`SELECT scope, peak_mb, state FROM jobs
	  WHERE project=? AND kind='lint' AND mode='inplace' AND cold=0 AND worktree<>''
	    AND (source='shim' OR scope LIKE 'lint-commit-v1:%') AND (? OR cwd=worktree||?)
	    AND (state='resource_exhausted' OR (state IN ('succeeded','failed') AND peak_mb>0))
	  ORDER BY id DESC LIMIT 200`, project, anyDir, dirSuffix)
	if err != nil {
		return nil, err
	}
	out := make([]UnitPeak, 0, len(rows))
	for _, r := range rows {
		out = append(out, UnitPeak{Scope: sqlite.Str(r[0]), PeakMB: sqlite.Int(r[1]), State: core.JobState(sqlite.Str(r[2]))})
	}
	return out, nil
}

// UnfinishedJobs は終了状態でないジョブ（daemon 再起動時の回収用）。
func (s *Store) UnfinishedJobs() ([]JobRecord, error) {
	rows, err := s.db.Query(`SELECT ` + jobCols + ` FROM jobs WHERE state IN ('queued','preparing','running')`)
	if err != nil {
		return nil, err
	}
	out := make([]JobRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, scanJob(r))
	}
	return out, nil
}

// PutOwned は所有権の記録を保存する。
func (s *Store) PutOwned(ref string, o core.Ownership) error {
	return s.db.Exec(`INSERT OR REPLACE INTO owned (ref, pid, pgid, start_ms, token, role, created_at) VALUES (?,?,?,?,?,?,?)`,
		ref, o.PID, o.PGID, o.StartTime.UnixMicro(), o.Token, o.Role, time.Now())
}

// DeleteOwned は記録を消す。
func (s *Store) DeleteOwned(ref string) error {
	return s.db.Exec(`DELETE FROM owned WHERE ref = ?`, ref)
}

// ForgetJobTree only removes records for a fully reaped job. The colon
// boundary prevents deleting the records of jobs 10, 11, ... for job 1.
func (s *Store) ForgetJobTree(id int64) error {
	ref := fmt.Sprintf("job:%d", id)
	return s.db.Exec(`DELETE FROM owned WHERE ref=? OR (role='job-child' AND ref GLOB ?)`, ref, ref+":pid:*")
}

// OwnedRecord は保存済みの所有権。
type OwnedRecord struct {
	Ref   string
	Owner core.Ownership
}

// ListOwned は保存済みの所有権を返す。
func (s *Store) ListOwned() ([]OwnedRecord, error) {
	rows, err := s.db.Query(`SELECT ref, pid, pgid, start_ms, token, role FROM owned`)
	if err != nil {
		return nil, err
	}
	var out []OwnedRecord
	for _, r := range rows {
		out = append(out, OwnedRecord{Ref: sqlite.Str(r[0]), Owner: core.Ownership{
			PID: int(sqlite.Int(r[1])), PGID: int(sqlite.Int(r[2])), StartTime: time.UnixMicro(sqlite.Int(r[3])),
			Token: sqlite.Str(r[4]), Role: sqlite.Str(r[5]), RefID: sqlite.Str(r[0]),
		}})
	}
	return out, nil
}

// Event はイベントログの 1 行。
type Event struct {
	ID      int64     `json:"id"`
	At      time.Time `json:"at"`
	Level   string    `json:"level"`
	Kind    string    `json:"kind"`
	Message string    `json:"message"`
}

// AddEvent はイベントを記録する（Message は呼び出し側で redact 済みであること）。
func (s *Store) AddEvent(level, kind, message string) error {
	return s.db.Exec(`INSERT INTO events (at, level, kind, message) VALUES (?,?,?,?)`, time.Now(), level, kind, message)
}

// Events は新しい順にイベントを返す。
func (s *Store) Events(kindPrefix string, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(fmt.Sprintf(`SELECT id, at, level, kind, message FROM events WHERE kind LIKE ? ORDER BY id DESC LIMIT %d`, limit), kindPrefix+"%")
	if err != nil {
		return nil, err
	}
	var out []Event
	for _, r := range rows {
		out = append(out, Event{ID: sqlite.Int(r[0]), At: sqlite.Time(r[1]), Level: sqlite.Str(r[2]), Kind: sqlite.Str(r[3]), Message: sqlite.Str(r[4])})
	}
	return out, nil
}

// BrowserRecord はブラウザインスタンスの履歴。
type BrowserRecord struct {
	ID         int64     `json:"id"`
	StartedAt  time.Time `json:"started_at"`
	StoppedAt  time.Time `json:"stopped_at"`
	Engine     string    `json:"engine"`
	Mode       string    `json:"mode"`
	Reason     string    `json:"reason"`
	ReuseCount int       `json:"reuse_count"`
	PeakMB     int64     `json:"peak_mb"`
	Detail     string    `json:"detail"`
}

// AddBrowserRecord はブラウザの履歴を追加する。
func (s *Store) AddBrowserRecord(r BrowserRecord) error {
	_, err := s.db.ExecReturningID(`INSERT INTO browser_history (started_at, stopped_at, engine, mode, reason, reuse_count, peak_mb, detail) VALUES (?,?,?,?,?,?,?,?)`,
		r.StartedAt, r.StoppedAt, r.Engine, r.Mode, r.Reason, r.ReuseCount, r.PeakMB, r.Detail)
	return err
}

// BrowserHistory は新しい順に返す。
func (s *Store) BrowserHistory(limit int) ([]BrowserRecord, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(fmt.Sprintf(`SELECT id, started_at, stopped_at, engine, mode, reason, reuse_count, peak_mb, detail FROM browser_history ORDER BY id DESC LIMIT %d`, limit))
	if err != nil {
		return nil, err
	}
	var out []BrowserRecord
	for _, r := range rows {
		out = append(out, BrowserRecord{ID: sqlite.Int(r[0]), StartedAt: sqlite.Time(r[1]), StoppedAt: sqlite.Time(r[2]), Engine: sqlite.Str(r[3]),
			Mode: sqlite.Str(r[4]), Reason: sqlite.Str(r[5]), ReuseCount: int(sqlite.Int(r[6])), PeakMB: sqlite.Int(r[7]), Detail: sqlite.Str(r[8])})
	}
	return out, nil
}

// Meta は meta テーブルの値。
func (s *Store) Meta(key string) (string, error) {
	rows, err := s.db.Query(`SELECT value FROM meta WHERE key = ?`, key)
	if err != nil || len(rows) == 0 {
		return "", err
	}
	return sqlite.Str(rows[0][0]), nil
}

// SetMeta は meta テーブルに書く。
func (s *Store) SetMeta(key, value string) error {
	return s.db.Exec(`INSERT OR REPLACE INTO meta (key, value) VALUES (?, ?)`, key, value)
}
