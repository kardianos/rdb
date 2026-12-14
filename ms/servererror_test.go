// Copyright 2026 Daniel Theophanes.
// Use of this source code is governed by a zlib-style
// license that can be found in the LICENSE file.

package ms

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kardianos/rdb"
	"github.com/kardianos/rdb/must"
)

// sessionSQL names the physical connection: SQL Server hands a freed session
// ID to the next connection, so @@spid alone does not tell a reopened
// connection from the same one.
const sessionSQL = `
select
	convert(bigint, convert(bigint, @@spid) * convert(bigint, 1000000000000) + datediff_big(millisecond, '2020-01-01', c.connect_time) % convert(bigint, 1000000000000))
from
	sys.dm_exec_connections c
where
	c.session_id = @@spid
;`

// TestServerErrorKeepsConnection checks that an error the server reports (a
// raiserror, a missing table) leaves the connection open. A Connection or
// Transaction holds session state, its temp tables, locks and transaction, so
// closing the connection under it loses that state and fails every later
// query; a pooled connection goes back to the pool for reuse.
func TestServerErrorKeepsConnection(t *testing.T) {
	checkSkip(t)
	config := must.Config(rdb.ParseConfigURL(testConnectionString))
	config.PoolInitCapacity = 1
	config.PoolMaxCapacity = 1
	pool, err := rdb.Open(config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx := context.Background()

	scalar := func(t *testing.T, q rdb.Queryer, sql string) int64 {
		t.Helper()
		res, err := q.Query(ctx, &rdb.Command{SQL: sql})
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		defer res.Close()
		var v int64
		if !res.Next() {
			t.Fatalf("%s: no row", sql)
		}
		if err := res.Scan(&v); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return v
	}
	exec := func(t *testing.T, q rdb.Queryer, sql string) {
		t.Helper()
		_, err := q.Query(ctx, &rdb.Command{SQL: sql, Arity: rdb.Zero})
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	// raise runs a query that fails on the server, on the query or, after a
	// result set, on Close, and checks the error is the server's.
	raise := func(t *testing.T, q rdb.Queryer, cmd *rdb.Command, nextResult bool, params ...rdb.Param) {
		t.Helper()
		res, err := q.Query(ctx, cmd, params...)
		if err == nil {
			// Next only reports a pending row; Scan reads it. With nextResult
			// the query moves on to its second result set and closes with its
			// rows still to read.
			for res.Next() {
				if err = res.Scan(); err != nil {
					break
				}
			}
			if err == nil && nextResult {
				_, err = res.NextResult()
			}
			if cerr := res.Close(); err == nil {
				err = cerr
			}
		}
		if err == nil {
			t.Fatalf("%s: no error", cmd.SQL)
		}
		var list rdb.Errors
		if !errors.As(err, &list) {
			t.Fatalf("%s: error %v (%T), want the server's rdb.Errors", cmd.SQL, err, err)
		}
	}

	list := []struct {
		Name       string
		Bad        rdb.Command
		NextResult bool // Move to the second result set, then close.
	}{
		{Name: "raiserror, zero arity", Bad: rdb.Command{SQL: `raiserror(N'boom', 16, 1);`, Arity: rdb.Zero}},
		{Name: "raiserror, rows", Bad: rdb.Command{SQL: `raiserror(N'boom', 16, 1);`}},
		{Name: "missing table", Bad: rdb.Command{SQL: `select * from dbo.NoSuchTable;`}},
		{Name: "error after a statement", Bad: rdb.Command{SQL: `declare @x int = 1; raiserror(N'boom', 16, 1);`}},
		{Name: "error with parameters", Bad: rdb.Command{SQL: `raiserror(@Message, 16, 1);`}},
		{Name: "error after a result set", Bad: rdb.Command{SQL: `select v = 1; raiserror(N'boom', 16, 1);`}},
		{Name: "error between result sets", Bad: rdb.Command{SQL: `select v = 1; raiserror(N'boom', 16, 1); select v = 2 union all select 3;`}, NextResult: true},
	}
	params := func(cmd rdb.Command) []rdb.Param {
		if cmd.SQL == `raiserror(@Message, 16, 1);` {
			return []rdb.Param{{Name: "Message", Type: rdb.Text, Value: "boom"}}
		}
		return nil
	}
	for _, tc := range list {
		t.Run(tc.Name+"/connection", func(t *testing.T) {
			conn, err := pool.Connection(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			spid := scalar(t, conn, sessionSQL)
			exec(t, conn, `create table #keep (ID int); insert into #keep (ID) values (1);`)

			bad := tc.Bad
			raise(t, conn, &bad, tc.NextResult, params(tc.Bad)...)

			if got := scalar(t, conn, sessionSQL); got != spid {
				t.Fatalf("session %d after the error, want %d", got, spid)
			}
			if got := scalar(t, conn, `select convert(bigint, count(*)) from #keep;`); got != 1 {
				t.Fatalf("temp table rows %d, want 1", got)
			}
		})
		t.Run(tc.Name+"/transaction", func(t *testing.T) {
			tran, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// A failed check must still give the pool its one connection back.
			defer func() {
				if tran.Active() {
					tran.Rollback()
				}
			}()
			exec(t, tran, `create table #tran (ID int); insert into #tran (ID) values (1);`)

			bad := tc.Bad
			raise(t, tran, &bad, tc.NextResult, params(tc.Bad)...)

			if got := scalar(t, tran, `select convert(bigint, count(*)) from #tran;`); got != 1 {
				t.Fatalf("temp table rows %d, want 1", got)
			}
			if err := tran.Rollback(); err != nil {
				t.Fatalf("rollback: %v", err)
			}
		})
		t.Run(tc.Name+"/pool", func(t *testing.T) {
			// One connection in the pool: the next query gets the same session
			// only if the error did not close it.
			spid := scalar(t, pool, sessionSQL)
			bad := tc.Bad
			raise(t, pool, &bad, tc.NextResult, params(tc.Bad)...)
			if got := scalar(t, pool, sessionSQL); got != spid {
				t.Fatalf("session %d after the error, want the same pooled session %d", got, spid)
			}
			// The reused connection must not report the old error again.
			tran, err := pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin after the error: %v", err)
			}
			if err := tran.Commit(); err != nil {
				t.Fatalf("commit after the error: %v", err)
			}
		})
	}
}

// TestBatchOutcome runs a batch in a transaction, reads all of it, then ends
// the transaction. It checks what the caller is told along the way: the
// error, row count and messages of the batch, and the error of the end. A
// batch may end the transaction on the server, by its own commit or rollback
// or by an error that rolls back; a commit then reports that it found no
// transaction, as nothing it could save was left. The pool's one connection
// must stay usable after each, unless the batch was cancelled.
func TestBatchOutcome(t *testing.T) {
	checkSkip(t)
	config := must.Config(rdb.ParseConfigURL(testConnectionString))
	config.PoolInitCapacity = 1
	config.PoolMaxCapacity = 1
	pool, err := rdb.Open(config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx := context.Background()

	scalar := func(t *testing.T, q rdb.Queryer, sql string) int64 {
		t.Helper()
		res, err := q.Query(ctx, &rdb.Command{SQL: sql, Arity: rdb.OneMust})
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		var v int64
		if err := res.Scan(&v); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return v
	}
	exec := func(t *testing.T, q rdb.Queryer, sql string) {
		t.Helper()
		if _, err := q.Query(ctx, &rdb.Command{SQL: sql, Arity: rdb.Zero}); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	const (
		cancelled  = -1 // The error is rdb.ErrCancel.
		rolledBack = -2 // The error is rdb.ErrRolledBack.
	)
	code := func(err error) int32 {
		switch {
		case err == nil:
			return 0
		case errors.Is(err, rdb.ErrCancel):
			return cancelled
		case errors.Is(err, rdb.ErrRolledBack):
			return rolledBack
		}
		var list rdb.Errors
		if errors.As(err, &list) && len(list) > 0 {
			return list[0].Number
		}
		return -3
	}
	// read reads the batch as a caller would; firstRow stops after the
	// first row, to close with the rest unread.
	read := func(res *rdb.Result, arity rdb.Arity, firstRow bool) error {
		if arity&rdb.One != 0 {
			return res.Scan() // As a one-row query is read.
		}
		for {
			for res.Next() {
				if err := res.Scan(); err != nil {
					return err
				}
				if firstRow {
					return nil
				}
			}
			more, err := res.NextResult()
			if err != nil || !more {
				return err
			}
		}
	}

	exec(t, pool, `if object_id('dbo.BatchOutcome') is not null drop table dbo.BatchOutcome; create table dbo.BatchOutcome (ID int);`)
	defer exec(t, pool, `drop table dbo.BatchOutcome;`)

	const insert = `insert into dbo.BatchOutcome (ID) values (1);`
	const insertFive = `insert into dbo.BatchOutcome (ID) values (1), (2), (3), (4), (5);`
	// More than a packet of rows.
	const rows = `select top (1000) v = replicate(N'x', 50) from sys.all_columns;`
	rollback := (*rdb.Transaction).Rollback
	savePoint := func(tran *rdb.Transaction) error { return tran.SavePoint("sp") }

	list := []struct {
		Name     string
		SQL      string
		Arity    rdb.Arity
		Timeout  time.Duration                // Cancel the batch after this long.
		FirstRow bool                         // Read the first row, then close.
		End      func(*rdb.Transaction) error // Commit if nil.

		Err      int32  // The server error the batch reports, or cancelled.
		Affected uint64 // The rows the batch reports, the rows it selected included.
		Info     string // A message the batch reports.
		EndErr   int32  // The server error the end of the transaction reports, or rolledBack.
		Saved    bool   // The batch's insert is kept.
		Closed   bool   // The connection is closed.
	}{
		{Name: "insert", SQL: insert, Affected: 1, Saved: true},
		// A zero-arity batch, and a one-row batch with a result set after the
		// row, read the rest of the batch by another path than one with rows.
		{Name: "rows affected after a result set", SQL: `select v = 1; ` + insertFive, Affected: 6, Saved: true},
		{Name: "rows affected after a result set, zero arity", SQL: `select v = 1; ` + insertFive, Arity: rdb.Zero, Affected: 6, Saved: true},
		{Name: "rows affected after the one row", SQL: `select v = 1; select w = 2; ` + insertFive, Arity: rdb.OneMust, Affected: 7, Saved: true},
		{Name: "message after the last row", SQL: `select v = 1; ` + insert + ` print N'after';`, Affected: 2, Info: "after", Saved: true},
		{Name: "message after the last row, zero arity", SQL: `select v = 1; ` + insert + ` print N'after';`, Arity: rdb.Zero, Affected: 2, Info: "after", Saved: true},
		{Name: "message after the one row", SQL: `select v = 1; select w = 2; ` + insert + ` print N'after';`, Arity: rdb.OneMust, Affected: 3, Info: "after", Saved: true},
		{Name: "error after the one row", SQL: `select v = 1; select w = 2; ` + insert + ` raiserror(N'boom', 16, 1);`, Arity: rdb.OneMust, Err: 50000, Affected: 3, Saved: true},
		{Name: "error after no row", SQL: `select v = 1 where 1 = 0; select w = 2; ` + insert + ` raiserror(N'boom', 16, 1);`, Arity: rdb.One, Err: 50000, Affected: 2, Saved: true},
		{Name: "error after a result set", SQL: `select v = 1; ` + insert + ` raiserror(N'boom', 16, 1);`, Err: 50000, Affected: 2, Saved: true},
		{Name: "error before more than a packet of rows", SQL: insert + ` raiserror(N'boom', 16, 1); ` + rows, Err: 50000, Affected: 1001, Saved: true},
		{Name: "error before more than a packet of rows, zero arity", SQL: insert + ` raiserror(N'boom', 16, 1); ` + rows, Arity: rdb.Zero, Err: 50000, Affected: 1001, Saved: true},
		// The server ended the transaction: a commit reports how.
		{Name: "error that rolls back", SQL: insert + ` select v = convert(int, N'Quill');`, Err: 245, Affected: 1, EndErr: rolledBack},
		{Name: "rollback in the batch", SQL: insert + ` rollback;`, Affected: 1, EndErr: rolledBack},
		{Name: "commit in the batch", SQL: insert + ` commit;`, Affected: 1, Saved: true},
		// Rolling back a transaction already rolled back has nothing to do.
		{Name: "rollback after the server rolled back", SQL: insert + ` rollback;`, End: rollback, Affected: 1},
		{Name: "save point after the server rolled back", SQL: insert + ` rollback;`, End: savePoint, Affected: 1, EndErr: 628},
		// A cancelled zero-arity query closes its connection. A cancel
		// while the rest of the batch is read, by Scan of the one row or by
		// Close, keeps it.
		{Name: "cancel after a result set", SQL: `select v = 1; waitfor delay '00:00:05'; ` + insert, Arity: rdb.Zero, Timeout: 500 * time.Millisecond, Err: cancelled, Closed: true},
		{Name: "cancel after the one row", SQL: `select v = 1; waitfor delay '00:00:05'; ` + insert, Arity: rdb.One, Timeout: 500 * time.Millisecond, Err: cancelled},
		{Name: "cancel in close", SQL: `select v = 1 union all select 2; waitfor delay '00:00:05'; ` + insert, FirstRow: true, Timeout: 500 * time.Millisecond, Err: cancelled},
	}
	for _, tc := range list {
		t.Run(tc.Name, func(t *testing.T) {
			exec(t, pool, `delete from dbo.BatchOutcome;`)
			tran, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// A failed check must still give the pool its one connection back.
			defer func() {
				if tran.Active() {
					tran.Rollback()
				}
			}()
			session := scalar(t, tran, sessionSQL)

			qctx := ctx
			if tc.Timeout > 0 {
				var cancel context.CancelFunc
				qctx, cancel = context.WithTimeout(ctx, tc.Timeout)
				defer cancel()
			}
			var affected uint64
			var info []string
			// The query returns its result with a server error, read to the
			// end. An error must come out while the batch is read: a caller
			// may not look at the error of Close.
			res, err := tran.Query(qctx, &rdb.Command{SQL: tc.SQL, Arity: tc.Arity})
			if res != nil {
				if err == nil {
					err = read(res, tc.Arity, tc.FirstRow)
				}
				cerr := res.Close()
				switch {
				case tc.FirstRow && err == nil:
					err = cerr // Close reads the rest of the batch.
				case code(cerr) != 0 && code(cerr) != code(err):
					t.Errorf("close error %v, after the batch reported %v", cerr, err)
				}
				affected = res.RowsAffected()
				for _, m := range res.Info() {
					if m.Type == rdb.SqlInfo {
						info = append(info, m.Message)
					}
				}
			}
			if got := code(err); got != tc.Err {
				t.Errorf("batch error %v, want %d", err, tc.Err)
			}
			if affected != tc.Affected {
				t.Errorf("rows affected %d, want %d", affected, tc.Affected)
			}
			if got := strings.Join(info, "; "); got != tc.Info {
				t.Errorf("messages %q, want %q", got, tc.Info)
			}

			end := tc.End
			if end == nil {
				end = (*rdb.Transaction).Commit
			}
			if err := end(tran); code(err) != tc.EndErr && !tc.Closed {
				t.Errorf("end error %v, want %d", err, tc.EndErr)
			}
			if tran.Active() {
				if err := tran.Rollback(); err != nil {
					t.Errorf("rollback after the end: %v", err)
				}
			}

			if got := scalar(t, pool, sessionSQL); (got != session) != tc.Closed {
				t.Errorf("session changed %t, want %t", got != session, tc.Closed)
			}
			if got := scalar(t, pool, `select convert(bigint, @@trancount);`); got != 0 {
				t.Errorf("%d transactions open", got)
			}
			if got := scalar(t, pool, `select convert(bigint, count(*)) from dbo.BatchOutcome;`) > 0; got != tc.Saved {
				t.Errorf("saved %t, want %t", got, tc.Saved)
			}
		})
	}
}
