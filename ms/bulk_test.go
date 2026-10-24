package ms

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/kardianos/rdb"
)

func TestBulkStartHints(t *testing.T) {
	b := &Bulk{
		TableName: "kv",
		Columns:   []rdb.Param{{Name: "k", Type: rdb.Integer}, {Name: "n", Type: rdb.Integer}},
		TabLock:   true,
		Order:     []string{"k ASC", "n DESC"},
	}
	sql, _, err := b.Start()
	if err != nil {
		t.Fatal(err)
	}
	want := "insert bulk kv (\n\tk bigint,\n\tn bigint\n) with (\n\tTABLOCK,\n\tORDER(k ASC, n DESC)\n);"
	if sql != want {
		t.Errorf("got:\n%s\nwant:\n%s", sql, want)
	}
	b.Order = []string{"k ASC", " "}
	if _, _, err := b.Start(); err == nil {
		t.Error("an empty order column: no error")
	}
}

func TestBulkInsert(t *testing.T) {
	checkSkip(t)

	type TABLE struct {
		CSV        string
		Columns    []rdb.Param
		SQLColumns string

		name string
		data [][]string
	}
	tableLookup := map[string]*TABLE{
		"tab_01": {
			CSV: `col_a,col_b,col_c
A,1,LPAGHJKSDF
B,2,LDBSDFKJHSD
C,3,LCESDF`,
			Columns: []rdb.Param{
				{Name: "col_a", Type: rdb.Text, Length: 100},
				{Name: "col_b", Type: rdb.Text, Length: 100},
				{Name: "col_c", Type: rdb.Text, Length: 100},
			},
			SQLColumns: `
col_a nvarchar(100),
col_b nvarchar(100),
col_c nvarchar(100)
`,
		},
		"tab_02": {
			CSV: `col_a,col_b
1,` + strings.Repeat("LPAGHJKSDF", 100) + `
2,` + strings.Repeat("LDBSDFKJHSD", 100) + `
3,` + strings.Repeat("LCESDF", 100) + ``,
			Columns: []rdb.Param{
				{Name: "col_a", Type: rdb.Integer},
				{Name: "col_b", Type: rdb.Text},
			},
			SQLColumns: `
col_a bigint,
col_b nvarchar(max)
`,
		},
	}

	for name, tb := range tableLookup {
		cr := csv.NewReader(strings.NewReader(tb.CSV))
		all, err := cr.ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		tb.name = name
		tb.data = all[1:]
	}

	list := []struct {
		Name      string
		Table     string
		With      bool
		RowMax    int
		BatchSize int
		Long      bool
	}{
		{Name: "zero01", Table: "tab_01", With: false, RowMax: 0, BatchSize: 1000},
		{Name: "zero02", Table: "tab_02", With: false, RowMax: 0, BatchSize: 1000},
		{Name: "short", Table: "tab_01", With: false, RowMax: 100, BatchSize: 1000},
		{Name: "no_with_hints", Table: "tab_01", With: false, RowMax: 100_000, BatchSize: 10_000},
		{Name: "with_hints", Table: "tab_01", With: true, RowMax: 100_000, BatchSize: 10_000},
		{Name: "long", Table: "tab_01", With: true, RowMax: 1_000_000, BatchSize: 100_000, Long: true},
		{Name: "wide", Table: "tab_02", With: true, RowMax: 10_000, BatchSize: 1_000, Long: true},
	}

	for _, item := range list {
		var rowIndex = 0
		t.Run(item.Name, func(t *testing.T) {
			if testing.Short() && item.Long {
				t.Skip("skip long test")
			}
			table := tableLookup[item.Table]
			b := &Bulk{
				TableName: item.Table,
				Columns:   table.Columns,
				Row: func(row []rdb.Param) error {
					if rowIndex >= item.RowMax {
						return io.EOF
					}
					extIndex := rowIndex % len(table.data)
					r := table.data[extIndex]
					for i := range row {
						row[i].Value = r[i]
					}
					rowIndex++
					return nil
				},
			}
			if item.With {
				b.TabLock = true
				b.RowsPerBatch = item.BatchSize
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second*40)
			defer cancel()

			conn, err := db.Normal().Connection(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			_, err = conn.Query(ctx, &rdb.Command{
				Arity: rdb.ZeroMust,
				Log: func(msg *rdb.Message) {
					t.Log(msg.String())
				},
				SQL: fmt.Sprintf(`
drop table if exists %[1]s;
create table %[1]s (
	%[2]s
);
`, table.name, table.SQLColumns),
			})
			if err != nil {
				t.Fatal(err)
			}

			resp, err := conn.Query(ctx, &rdb.Command{
				Arity: rdb.ZeroMust,
				Log: func(msg *rdb.Message) {
					t.Log(msg.String())
				},
				Bulk: b,
			})
			if err != nil {
				t.Fatal(err)
			}
			affected := resp.RowsAffected()
			if affected != uint64(item.RowMax) {
				t.Errorf("expected %d rows affected, got %d rows", item.RowMax, affected)
			}

			var ct int
			resp, err = conn.Query(ctx, &rdb.Command{
				Arity: rdb.OneMust,
				Log: func(msg *rdb.Message) {
					t.Log(msg.String())
				},
				SQL: fmt.Sprintf(`
select CT = count(*) from %[1]s;
drop table if exists %[1]s;
`, table.name),
			})
			if err != nil {
				t.Fatal(err)
			}
			resp.Prep("CT", &ct).Scan()

			if ct != item.RowMax {
				t.Fatalf("expected %d rows, got %d rows", item.RowMax, ct)
			}
		})
	}
}

// TestBulkOrder loads rows with the ORDER hint of the table's clustered
// index: rows out of that order into the empty table, which the server
// refuses as the hint says they are sorted, then rows in order.
func TestBulkOrder(t *testing.T) {
	checkSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := db.Normal().Connection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	exec := func(sql string) error {
		_, err := conn.Query(ctx, &rdb.Command{SQL: sql, Arity: rdb.Zero})
		return err
	}
	if err := exec(`
drop table if exists rdb_bulk_order;
create table rdb_bulk_order (k bigint not null primary key, v nvarchar(100) not null);
`); err != nil {
		t.Fatal(err)
	}
	defer exec(`drop table if exists rdb_bulk_order;`)

	load := func(key func(i int) int64) error {
		const rows = 5000
		i := 0
		_, err := conn.Query(ctx, &rdb.Command{
			Arity: rdb.ZeroMust,
			Bulk: &Bulk{
				TableName: "rdb_bulk_order",
				Columns:   []rdb.Param{{Name: "k", Type: rdb.Integer}, {Name: "v", Type: rdb.Text, Length: 100}},
				TabLock:   true,
				Order:     []string{"k ASC"},
				Row: func(row []rdb.Param) error {
					if i >= rows {
						return io.EOF
					}
					row[0].Value = key(i)
					row[1].Value = "ordered"
					i++
					return nil
				},
			},
		})
		return err
	}
	err = load(func(i int) int64 { return int64(1_000_000 - i) })
	if err == nil {
		t.Fatal("rows out of order: no error, want the server to refuse them")
	}
	t.Log(err)
	if err := exec(`truncate table rdb_bulk_order;`); err != nil {
		t.Fatal(err)
	}
	if err := load(func(i int) int64 { return int64(i) }); err != nil {
		t.Fatalf("rows in order: %v", err)
	}
}

// TestBulkCancelBetweenPackets cancels a bulk load while its rows are being
// made, after some packets went out. The writer ends the request with a
// packet that has the IGNORE bit set, which the server answers with
// DONE_ERROR and no attention acknowledgment: read, the connection is in
// step, and no row was loaded.
func TestBulkCancelBetweenPackets(t *testing.T) {
	checkSkip(t)
	tds := openRaw(t)
	bg := context.Background()
	exec := func(sql string) error {
		return tds.Query(bg, &rdb.Command{SQL: sql}, nil, nil, nil)
	}
	if err := exec(`
drop table if exists rdb_bulk_cancel;
create table rdb_bulk_cancel (k bigint not null, v nvarchar(100) not null);
`); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	rows := 0
	err := tds.Query(ctx, &rdb.Command{Bulk: &Bulk{
		TableName: "rdb_bulk_cancel",
		Columns:   []rdb.Param{{Name: "k", Type: rdb.Integer}, {Name: "v", Type: rdb.Text, Length: 100}},
		Row: func(row []rdb.Param) error {
			if rows == 2000 {
				cancel()
				// The cancel watcher finds the request between packets and
				// leaves it to the writer.
				time.Sleep(100 * time.Millisecond)
			}
			row[0].Value = int64(rows)
			row[1].Value = "cancelled"
			rows++
			return nil
		},
	}}, nil, nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("bulk load: %v, want context.Canceled", err)
	}
	if err := tds.NextQuery(bg); err != nil {
		t.Fatalf("reading the answer to the ignored request: %v", err)
	}
	if tds.attnOwed.Load() {
		t.Error("an attention was sent for a request ended with IGNORE")
	}
	if err := exec(`if exists (select * from rdb_bulk_cancel) throw 50000, 'rows of the ignored load are in the table', 1;`); err != nil {
		t.Fatal(err)
	}
	if err := exec(`drop table rdb_bulk_cancel;`); err != nil {
		t.Fatal(err)
	}
}

// TestBulkCancelBlockedWrite cancels a bulk load whose writes wait on a
// server that has stopped reading: another session holds the table locked.
// The cancel watcher cuts the packet being written, and the load returns
// the context's error at once. rdb v1.4.1 dropped the packet's bytes there
// instead, and over TLS every packet after.
func TestBulkCancelBlockedWrite(t *testing.T) {
	checkSkip(t)
	if testing.Short() {
		t.Skip("short: waits on a lock")
	}
	bg := context.Background()
	holder := openRaw(t)
	loader := openRaw(t)
	exec := func(sql string) error {
		return holder.Query(bg, &rdb.Command{SQL: sql}, nil, nil, nil)
	}
	if err := exec(`
drop table if exists rdb_bulk_blocked;
create table rdb_bulk_blocked (k bigint not null, v varchar(1000) not null);
`); err != nil {
		t.Fatal(err)
	}
	if err := holder.Begin(bg, rdb.LevelDefault); err != nil {
		t.Fatal(err)
	}
	if err := exec(`declare @n int; select @n = count(*) from rdb_bulk_blocked with (tablockx, holdlock);`); err != nil {
		t.Fatal(err)
	}

	const wait = 2 * time.Second
	ctx, cancel := context.WithTimeout(bg, wait)
	defer cancel()
	value := strings.Repeat("x", 1000)
	rows := 0
	start := time.Now()
	err := loader.Query(ctx, &rdb.Command{Bulk: &Bulk{
		TableName: "rdb_bulk_blocked",
		Columns:   []rdb.Param{{Name: "k", Type: rdb.Integer}, {Name: "v", Type: rdb.TypeAnsiVarChar, Length: 1000}},
		TabLock:   true,
		Row: func(row []rdb.Param) error {
			if rows >= 1_000_000 {
				return io.EOF
			}
			row[0].Value = int64(rows)
			row[1].Value = value
			rows++
			return nil
		},
	}}, nil, nil, nil)
	took := time.Since(start)
	t.Logf("%d rows made in %v: %v", rows, took, err)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("bulk load: %v, want context.DeadlineExceeded", err)
	}
	if took > wait+time.Second {
		t.Errorf("bulk load returned %v after its context ended", took-wait)
	}
	loader.pw.mu.Lock()
	cut := loader.pw.cut
	loader.pw.mu.Unlock()
	if !cut {
		t.Error("the load was not blocked in a write when its context ended")
	}
	// Close it, as the pool does a connection a query failed on so: until
	// then its session waits on the table.
	loader.Close()

	if err := holder.Rollback(""); err != nil {
		t.Fatal(err)
	}
	if err := exec(`drop table rdb_bulk_blocked;`); err != nil {
		t.Fatal(err)
	}
}
