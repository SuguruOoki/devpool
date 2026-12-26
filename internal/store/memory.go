package store

import (
	"fmt"
	"time"

	"github.com/SuguruOoki/devpool/internal/sqlite"
)

// PutMemorySample は JSON 化した 1 回分の記録を保存する。
func (s *Store) PutMemorySample(at time.Time, data string) error {
	return s.db.Exec(`INSERT OR REPLACE INTO memory_samples (at, data) VALUES (?,?)`, at, data)
}

// MemorySamples は期間内の記録を古い順に返す。
func (s *Store) MemorySamples(since, until time.Time) ([]string, error) {
	rows, err := s.db.Query(`SELECT data FROM memory_samples WHERE at >= ? AND at <= ? ORDER BY at`, since, until)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, sqlite.Str(r[0]))
	}
	return out, nil
}

// PruneMemorySamples は古い記録を消す。
func (s *Store) PruneMemorySamples(before time.Time) error {
	return s.db.Exec(`DELETE FROM memory_samples WHERE at < ?`, before)
}

// JobsBetween は期間内に受け付けたジョブを新しい順に返す。
func (s *Store) JobsBetween(since, until time.Time, limit int) ([]JobRecord, error) {
	rows, err := s.db.Query(fmt.Sprintf(`SELECT `+jobCols+` FROM jobs WHERE enqueued_at >= ? AND enqueued_at <= ? ORDER BY id DESC LIMIT %d`, limit), since, until)
	if err != nil {
		return nil, err
	}
	out := make([]JobRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, scanJob(r))
	}
	return out, nil
}

// EventsBetween は種別が一致する期間内のイベントを古い順に返す。
func (s *Store) EventsBetween(kind string, since, until time.Time) ([]Event, error) {
	rows, err := s.db.Query(`SELECT id, at, level, kind, message FROM events WHERE kind = ? AND at >= ? AND at <= ? ORDER BY id`, kind, since, until)
	if err != nil {
		return nil, err
	}
	var out []Event
	for _, r := range rows {
		out = append(out, Event{ID: sqlite.Int(r[0]), At: sqlite.Time(r[1]), Level: sqlite.Str(r[2]), Kind: sqlite.Str(r[3]), Message: sqlite.Str(r[4])})
	}
	return out, nil
}
