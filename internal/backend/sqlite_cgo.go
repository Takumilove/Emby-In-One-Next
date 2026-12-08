package backend

import (
	"errors"

	"emby-in-one-next/internal/sqlite"
)

// sqliteDB / sqliteStmt 作为包内薄代理转发给独立的 internal/sqlite CGO 包，
// 保持 backend 包为纯 Go，改动业务逻辑时不再触发 sqlite3.c 重编。
type sqliteDB struct {
	raw *sqlite.DB
}

type sqliteStmt struct {
	raw *sqlite.Stmt
}

func openSQLite(path string) (*sqliteDB, error) {
	raw, err := sqlite.Open(path)
	if err != nil {
		return nil, err
	}
	return &sqliteDB{raw: raw}, nil
}

func closeSQLite(db *sqliteDB) error {
	if db == nil || db.raw == nil {
		return nil
	}
	return db.raw.Close()
}

func (db *sqliteDB) withWriteLock(fn func() error) error {
	if db == nil || db.raw == nil {
		return errors.New("sqlite: nil database handle")
	}
	return db.raw.WithWriteLock(fn)
}

func (db *sqliteDB) withWriteTx(fn func() error) error {
	if db == nil || db.raw == nil {
		return errors.New("sqlite: nil database handle")
	}
	return db.raw.WithWriteTx(fn)
}

func (db *sqliteDB) writeParams(query string, args ...any) error {
	if db == nil || db.raw == nil {
		return errors.New("sqlite: nil database handle")
	}
	return db.raw.WriteParams(query, args...)
}

func (db *sqliteDB) exec(query string) error {
	return db.raw.Exec(query)
}

func (db *sqliteDB) execParams(query string, args ...any) error {
	return db.raw.ExecParams(query, args...)
}

func (db *sqliteDB) prepare(query string) (*sqliteStmt, error) {
	stmt, err := db.raw.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &sqliteStmt{raw: stmt}, nil
}

func (stmt *sqliteStmt) finalize() {
	if stmt != nil && stmt.raw != nil {
		stmt.raw.Finalize()
	}
}

func (stmt *sqliteStmt) bindAll(args ...any) error {
	return stmt.raw.BindAll(args...)
}

func (stmt *sqliteStmt) step() (bool, error) {
	return stmt.raw.Step()
}

func (stmt *sqliteStmt) columnText(index int) string {
	return stmt.raw.ColumnText(index)
}

func (stmt *sqliteStmt) columnInt(index int) int {
	return stmt.raw.ColumnInt(index)
}

func (stmt *sqliteStmt) columnInt64(index int) int64 {
	return stmt.raw.ColumnInt64(index)
}
