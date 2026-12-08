package sqlite

/*
#cgo CFLAGS: -I${SRCDIR}/../../third_party/sqlite -DSQLITE_THREADSAFE=1 -DSQLITE_OMIT_LOAD_EXTENSION
#cgo linux CFLAGS: -D_GNU_SOURCE
#include <stdlib.h>
#include "../../third_party/sqlite/sqlite3.c"
static int bind_text_transient(sqlite3_stmt* stmt, int idx, const char* value) {
    return sqlite3_bind_text(stmt, idx, value, -1, SQLITE_TRANSIENT);
}
*/
import "C"

import (
	"errors"
	"fmt"
	"sync"
	"unsafe"
)

const (
	sqliteRow  = 100
	sqliteDone = 101
)

// DB 封装单个 SQLite 连接及其串行写锁。
// 将 CGO 编译隔离在独立子包中，避免改动业务代码时反复重编 sqlite3.c。
type DB struct {
	ptr *C.sqlite3

	// writeMu 串行化同一连接上的全部写语句与事务，避免多 Store 共用连接时
	// autocommit 写操作穿插进未提交事务导致误回滚或提前提交。
	writeMu sync.Mutex
}

// Stmt 封装已预编译的 SQLite 语句句柄。
type Stmt struct {
	ptr *C.sqlite3_stmt
}

// Open 打开 SQLite 数据库并设置 5 秒 busy_timeout。
func Open(path string) (*DB, error) {
	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))
	var raw *C.sqlite3
	if rc := C.sqlite3_open(cPath, &raw); rc != 0 {
		errMsg := C.GoString(C.sqlite3_errmsg(raw))
		if raw != nil {
			_ = (&DB{ptr: raw}).Close()
		}
		return nil, fmt.Errorf("sqlite open: %s", errMsg)
	}
	handle := &DB{ptr: raw}
	if err := handle.Exec(`PRAGMA busy_timeout = 5000`); err != nil {
		_ = handle.Close()
		return nil, fmt.Errorf("sqlite busy_timeout: %w", err)
	}
	return handle, nil
}

// Close 关闭底层 SQLite 连接句柄。
func (db *DB) Close() error {
	if db == nil || db.ptr == nil {
		return nil
	}
	if rc := C.sqlite3_close(db.ptr); rc != 0 {
		return errors.New(C.GoString(C.sqlite3_errmsg(db.ptr)))
	}
	db.ptr = nil
	return nil
}

// WithWriteLock 在连接写锁保护下执行单次写回调。
func (db *DB) WithWriteLock(fn func() error) error {
	if db == nil {
		return errors.New("sqlite: nil database handle")
	}
	db.writeMu.Lock()
	defer db.writeMu.Unlock()
	return fn()
}

// WithWriteTx 在连接写锁内执行 BEGIN IMMEDIATE ... COMMIT 事务。
// 锁顺序约定为 store.mu -> db.writeMu，回调内不得反向回调 Store。
func (db *DB) WithWriteTx(fn func() error) error {
	return db.WithWriteLock(func() error {
		if err := db.Exec(`BEGIN IMMEDIATE`); err != nil {
			return err
		}
		if err := fn(); err != nil {
			_ = db.Exec(`ROLLBACK`)
			return err
		}
		if err := db.Exec(`COMMIT`); err != nil {
			_ = db.Exec(`ROLLBACK`)
			return err
		}
		return nil
	})
}

// WriteParams 在连接写锁内执行参数化写语句。
func (db *DB) WriteParams(query string, args ...any) error {
	return db.WithWriteLock(func() error { return db.ExecParams(query, args...) })
}

// Exec 执行无参数 SQL 语句。
func (db *DB) Exec(query string) error {
	cQuery := C.CString(query)
	defer C.free(unsafe.Pointer(cQuery))
	var errMsg *C.char
	if rc := C.sqlite3_exec(db.ptr, cQuery, nil, nil, &errMsg); rc != 0 {
		if errMsg != nil {
			defer C.sqlite3_free(unsafe.Pointer(errMsg))
			return errors.New(C.GoString(errMsg))
		}
		return errors.New(C.GoString(C.sqlite3_errmsg(db.ptr)))
	}
	return nil
}

// ExecParams 执行带参数绑定的写语句，防止 SQL 注入。
func (db *DB) ExecParams(query string, args ...any) error {
	stmt, err := db.Prepare(query)
	if err != nil {
		return err
	}
	defer stmt.Finalize()
	if err := stmt.BindAll(args...); err != nil {
		return err
	}
	if _, err := stmt.Step(); err != nil {
		return err
	}
	return nil
}

// Prepare 预编译一条 SQL 语句。
func (db *DB) Prepare(query string) (*Stmt, error) {
	cQuery := C.CString(query)
	defer C.free(unsafe.Pointer(cQuery))
	var stmt *C.sqlite3_stmt
	if rc := C.sqlite3_prepare_v2(db.ptr, cQuery, -1, &stmt, nil); rc != 0 {
		return nil, errors.New(C.GoString(C.sqlite3_errmsg(db.ptr)))
	}
	return &Stmt{ptr: stmt}, nil
}

// Finalize 释放预编译语句资源。
func (stmt *Stmt) Finalize() {
	if stmt != nil && stmt.ptr != nil {
		C.sqlite3_finalize(stmt.ptr)
		stmt.ptr = nil
	}
}

// BindAll 按顺序绑定 string / int / int64 参数。
func (stmt *Stmt) BindAll(args ...any) error {
	for i, arg := range args {
		switch v := arg.(type) {
		case string:
			cValue := C.CString(v)
			if rc := C.bind_text_transient(stmt.ptr, C.int(i+1), cValue); rc != 0 {
				C.free(unsafe.Pointer(cValue))
				return fmt.Errorf("sqlite bind text: %d", int(rc))
			}
			C.free(unsafe.Pointer(cValue))
		case int:
			if rc := C.sqlite3_bind_int(stmt.ptr, C.int(i+1), C.int(v)); rc != 0 {
				return fmt.Errorf("sqlite bind int: %d", int(rc))
			}
		case int64:
			if rc := C.sqlite3_bind_int64(stmt.ptr, C.int(i+1), C.sqlite3_int64(v)); rc != 0 {
				return fmt.Errorf("sqlite bind int64: %d", int(rc))
			}
		default:
			return fmt.Errorf("unsupported sqlite bind type %T", arg)
		}
	}
	return nil
}

// Step 推进语句执行，有结果行返回 true，结束返回 false。
func (stmt *Stmt) Step() (bool, error) {
	rc := C.sqlite3_step(stmt.ptr)
	switch rc {
	case sqliteRow:
		return true, nil
	case sqliteDone:
		return false, nil
	default:
		return false, fmt.Errorf("sqlite step: %d", int(rc))
	}
}

// ColumnText 读取指定列的文本值。
func (stmt *Stmt) ColumnText(index int) string {
	text := C.sqlite3_column_text(stmt.ptr, C.int(index))
	if text == nil {
		return ""
	}
	return C.GoString((*C.char)(unsafe.Pointer(text)))
}

// ColumnInt 读取指定列的 int 值。
func (stmt *Stmt) ColumnInt(index int) int {
	return int(C.sqlite3_column_int(stmt.ptr, C.int(index)))
}

// ColumnInt64 读取指定列的 int64 值。
func (stmt *Stmt) ColumnInt64(index int) int64 {
	return int64(C.sqlite3_column_int64(stmt.ptr, C.int(index)))
}
