package sqlite

import (
	"path/filepath"
	"testing"
	"time"
)

func TestRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Exec(`CREATE TABLE x (id INTEGER PRIMARY KEY, s TEXT, f REAL, t INTEGER, n TEXT)`); err != nil {
		t.Fatal(err)
	}
	now := time.UnixMilli(time.Now().UnixMilli())
	id, err := db.ExecReturningID(`INSERT INTO x (s, f, t, n) VALUES (?, ?, ?, ?)`, "héllo'\"", 1.5, now, nil)
	if err != nil || id != 1 {
		t.Fatalf("id=%d err=%v", id, err)
	}
	rows, err := db.Query(`SELECT id, s, f, t, n FROM x WHERE id = ?`, id)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	r := rows[0]
	if Int(r[0]) != 1 || Str(r[1]) != "héllo'\"" || Float(r[2]) != 1.5 || !Time(r[3]).Equal(now) || r[4] != nil {
		t.Fatalf("bad row %#v", r)
	}
}
