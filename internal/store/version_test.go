package store

import (
	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/sqlite"
	"path/filepath"
	"testing"
	"time"
)

func TestLegacyAndFutureSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.InsertJob(JobRecord{Project: "sample", Kind: core.KindCustom, EnqueuedAt: time.Now(), State: core.StateSucceeded})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.Exec("PRAGMA user_version=0"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	j, found, err := s.GetJob(id)
	if err != nil || !found || j.Project != "sample" || j.State != core.StateSucceeded {
		t.Fatal(j, err)
	}
	rows, err := s.db.Query("PRAGMA user_version")
	if err != nil || len(rows) != 1 || sqlite.Int(rows[0][0]) != SchemaVersion {
		t.Fatal(rows, err)
	}
	if err = s.db.Exec("PRAGMA user_version=123"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if got, err := Open(path); err == nil {
		got.Close()
		t.Fatal("accepted unknown version")
	}
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err = db.Query("PRAGMA user_version")
	if err != nil || len(rows) != 1 || sqlite.Int(rows[0][0]) != 123 {
		t.Fatal("rewrote future schema")
	}
	rows, err = db.Query("SELECT project FROM jobs")
	if err != nil || len(rows) != 1 || sqlite.Str(rows[0][0]) != "sample" {
		t.Fatal("lost history")
	}
}

func TestSchemaTransactionRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.db")
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE TABLE jobs (incompatible INTEGER)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if s, err := Open(path); err == nil {
		s.Close()
		t.Fatal("invalid schema accepted")
	}
	db, err = sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("PRAGMA user_version")
	if err != nil || len(rows) != 1 || sqlite.Int(rows[0][0]) != 0 {
		t.Fatal("failed migration labeled successful")
	}
}
