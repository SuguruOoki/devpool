//go:build darwin && cgo

// Package sqlite は macOS 同梱の libsqlite3 を cgo で呼ぶ最小のラッパー。
// 外部モジュールへの依存を避けるために自前で持つ。
package sqlite

/*
#cgo LDFLAGS: -lsqlite3
#include <sqlite3.h>
#include <stdlib.h>

static int dp_bind_text(sqlite3_stmt *s, int i, const char *v, int n) {
	return sqlite3_bind_text(s, i, v, n, SQLITE_TRANSIENT);
}
*/
import "C"

import (
	"errors"
	"fmt"
	"sync"
	"time"
	"unsafe"
)

// DB は 1 つの接続。daemon 内で直列に使う。
type DB struct {
	mu sync.Mutex
	db *C.sqlite3
}

// Open はデータベースを開き、WAL と busy timeout を設定する。
func Open(path string) (*DB, error) {
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	var db *C.sqlite3
	rc := C.sqlite3_open_v2(cpath, &db, C.SQLITE_OPEN_READWRITE|C.SQLITE_OPEN_CREATE|C.SQLITE_OPEN_FULLMUTEX, nil)
	if rc != C.SQLITE_OK {
		msg := "open failed"
		if db != nil {
			msg = C.GoString(C.sqlite3_errmsg(db))
			C.sqlite3_close(db)
		}
		return nil, fmt.Errorf("sqlite open %s: %s", path, msg)
	}
	d := &DB{db: db}
	C.sqlite3_busy_timeout(db, 5000)
	if err := d.Exec("PRAGMA journal_mode=WAL"); err != nil {
		d.Close()
		return nil, err
	}
	if err := d.Exec("PRAGMA synchronous=NORMAL"); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// Close は接続を閉じる。
func (d *DB) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.db == nil {
		return nil
	}
	rc := C.sqlite3_close_v2(d.db)
	d.db = nil
	if rc != C.SQLITE_OK {
		return fmt.Errorf("sqlite close: %d", int(rc))
	}
	return nil
}

func (d *DB) errmsg() error { return errors.New(C.GoString(C.sqlite3_errmsg(d.db))) }

// Exec は引数付きの文を実行する。
func (d *DB) Exec(query string, args ...any) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.exec(query, args...)
}

type Statement struct {
	Query string
	Args  []any
}

// Batch holds the one connection for the full transaction. No other goroutine
// can accidentally make an unrelated write part of the rollback.
func (d *DB) Batch(writes []Statement) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.exec("BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = d.exec("ROLLBACK")
		}
	}()
	for _, w := range writes {
		if err := d.exec(w.Query, w.Args...); err != nil {
			return err
		}
	}
	if err := d.exec("COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

func (d *DB) exec(query string, args ...any) error {
	st, err := d.prepare(query, args)
	if err != nil {
		return err
	}
	defer C.sqlite3_finalize(st)
	for {
		rc := C.sqlite3_step(st)
		if rc == C.SQLITE_DONE {
			return nil
		}
		if rc != C.SQLITE_ROW {
			return fmt.Errorf("sqlite exec %q: %w", short(query), d.errmsg())
		}
	}
}

// ExecReturningID は INSERT を実行して rowid を返す。
func (d *DB) ExecReturningID(query string, args ...any) (int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, err := d.prepare(query, args)
	if err != nil {
		return 0, err
	}
	defer C.sqlite3_finalize(st)
	rc := C.sqlite3_step(st)
	if rc != C.SQLITE_DONE && rc != C.SQLITE_ROW {
		return 0, fmt.Errorf("sqlite exec %q: %w", short(query), d.errmsg())
	}
	return int64(C.sqlite3_last_insert_rowid(d.db)), nil
}

// Row は 1 行分の値。
type Row []any

// Query は SELECT を実行して全行を返す。値は int64 / float64 / string / nil。
func (d *DB) Query(query string, args ...any) ([]Row, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, err := d.prepare(query, args)
	if err != nil {
		return nil, err
	}
	defer C.sqlite3_finalize(st)
	var rows []Row
	n := int(C.sqlite3_column_count(st))
	for {
		rc := C.sqlite3_step(st)
		if rc == C.SQLITE_DONE {
			return rows, nil
		}
		if rc != C.SQLITE_ROW {
			return nil, fmt.Errorf("sqlite query %q: %w", short(query), d.errmsg())
		}
		row := make(Row, n)
		for i := 0; i < n; i++ {
			switch C.sqlite3_column_type(st, C.int(i)) {
			case C.SQLITE_INTEGER:
				row[i] = int64(C.sqlite3_column_int64(st, C.int(i)))
			case C.SQLITE_FLOAT:
				row[i] = float64(C.sqlite3_column_double(st, C.int(i)))
			case C.SQLITE_NULL:
				row[i] = nil
			default:
				p := C.sqlite3_column_text(st, C.int(i))
				l := C.sqlite3_column_bytes(st, C.int(i))
				row[i] = C.GoStringN((*C.char)(unsafe.Pointer(p)), l)
			}
		}
		rows = append(rows, row)
	}
}

func (d *DB) prepare(query string, args []any) (*C.sqlite3_stmt, error) {
	if d.db == nil {
		return nil, errors.New("sqlite: closed")
	}
	cq := C.CString(query)
	defer C.free(unsafe.Pointer(cq))
	var st *C.sqlite3_stmt
	if rc := C.sqlite3_prepare_v2(d.db, cq, -1, &st, nil); rc != C.SQLITE_OK {
		return nil, fmt.Errorf("sqlite prepare %q: %w", short(query), d.errmsg())
	}
	for i, a := range args {
		idx := C.int(i + 1)
		var rc C.int
		switch v := a.(type) {
		case nil:
			rc = C.sqlite3_bind_null(st, idx)
		case int:
			rc = C.sqlite3_bind_int64(st, idx, C.sqlite3_int64(v))
		case int64:
			rc = C.sqlite3_bind_int64(st, idx, C.sqlite3_int64(v))
		case bool:
			b := 0
			if v {
				b = 1
			}
			rc = C.sqlite3_bind_int64(st, idx, C.sqlite3_int64(b))
		case float64:
			rc = C.sqlite3_bind_double(st, idx, C.double(v))
		case time.Time:
			if v.IsZero() {
				rc = C.sqlite3_bind_null(st, idx)
			} else {
				rc = C.sqlite3_bind_int64(st, idx, C.sqlite3_int64(v.UnixMilli()))
			}
		case string:
			cs := C.CString(v)
			rc = C.dp_bind_text(st, idx, cs, C.int(len(v)))
			C.free(unsafe.Pointer(cs))
		case []byte:
			s := string(v)
			cs := C.CString(s)
			rc = C.dp_bind_text(st, idx, cs, C.int(len(s)))
			C.free(unsafe.Pointer(cs))
		default:
			C.sqlite3_finalize(st)
			return nil, fmt.Errorf("sqlite: unsupported arg type %T", a)
		}
		if rc != C.SQLITE_OK {
			C.sqlite3_finalize(st)
			return nil, fmt.Errorf("sqlite bind %d: %w", i+1, d.errmsg())
		}
	}
	return st, nil
}

func short(q string) string {
	if len(q) > 60 {
		return q[:60] + "…"
	}
	return q
}

// Int は行の値を int64 に変換する。
func Int(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case float64:
		return int64(x)
	}
	return 0
}

// Float は行の値を float64 に変換する。
func Float(v any) float64 {
	switch x := v.(type) {
	case int64:
		return float64(x)
	case float64:
		return x
	}
	return 0
}

// Str は行の値を文字列に変換する。
func Str(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// Time はミリ秒の UNIX 時刻を time.Time に変換する。
func Time(v any) time.Time {
	ms := Int(v)
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}
