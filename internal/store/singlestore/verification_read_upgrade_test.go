package singlestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// verificationSchema models the information_schema rows the historical
// verification upgrade reads, and applies its DDL. DDL number failAt fails
// without effect, as a start that stopped there; a duplicate column or key
// fails as SingleStore refuses one.
type verificationSchema struct {
	storage map[string]string // table -> storage_type
	objects map[string]bool   // "table.column" and "table.key"
	failAt  int
	ddl     []string
}

func (s *verificationSchema) Connect(context.Context) (driver.Conn, error) {
	return verificationSchemaConn{s}, nil
}
func (*verificationSchema) Driver() driver.Driver { return scriptedDriver{} }

type verificationSchemaConn struct{ s *verificationSchema }

func (verificationSchemaConn) Prepare(string) (driver.Stmt, error)      { return nil, errors.New("unused") }
func (verificationSchemaConn) Close() error                             { return nil }
func (verificationSchemaConn) Begin() (driver.Tx, error)                { return nil, errors.New("unused") }
func (verificationSchemaConn) CheckNamedValue(*driver.NamedValue) error { return nil }

func (c verificationSchemaConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	arg := func(i int) string { return args[i].Value.(string) }
	count := func(name string) driver.Rows {
		if c.s.objects[name] {
			return &rowWriteRows{values: []driver.Value{int64(1)}}
		}
		return &rowWriteRows{values: []driver.Value{int64(0)}}
	}
	switch {
	case strings.Contains(query, "information_schema.columns"):
		return count(arg(0) + "." + arg(1)), nil
	case strings.Contains(query, "information_schema.statistics"):
		return count(arg(0) + "." + arg(1)), nil
	case strings.Contains(query, "information_schema.tables"):
		return &rowWriteRows{values: []driver.Value{c.s.storage[arg(0)]}}, nil
	}
	return nil, fmt.Errorf("unexpected query %q", query)
}

func (c verificationSchemaConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.s.ddl = append(c.s.ddl, query)
	if len(c.s.ddl) == c.s.failAt {
		return nil, errors.New("start stopped")
	}
	fields := strings.Fields(query)
	var name string
	switch {
	case strings.HasPrefix(query, "ALTER TABLE ") && fields[3] == "ADD" && fields[5] == "read_at":
		name = fields[2] + ".read_at"
	case strings.HasPrefix(query, "CREATE INDEX "):
		name = strings.SplitN(fields[4], "(", 2)[0] + "." + fields[2]
	default:
		return nil, fmt.Errorf("unexpected DDL %q", query)
	}
	if c.s.objects[name] {
		return nil, fmt.Errorf("duplicate %s", name)
	}
	c.s.objects[name] = true
	return driver.RowsAffected(0), nil
}

func historicalVerificationSchema() *verificationSchema {
	s := &verificationSchema{storage: map[string]string{}, objects: map[string]bool{}}
	for _, t := range historicalVerificationReadTables {
		s.storage[t.table] = "INMEMORY_ROWSTORE"
	}
	return s
}

func newVerificationSchema() *verificationSchema {
	s := &verificationSchema{storage: map[string]string{}, objects: map[string]bool{}}
	for _, t := range historicalVerificationReadTables {
		s.storage[t.table] = "COLUMNSTORE"
		s.objects[t.table+".read_at"] = true
	}
	return s
}

func upgradeVerificationReads(t *testing.T, s *verificationSchema) error {
	t.Helper()
	db := sql.OpenDB(s)
	defer db.Close()
	st := &Store{db: db}
	if err := st.migrateHistoricalVerificationSealing(t.Context()); err != nil {
		return err
	}
	return st.migrateHistoricalVerificationReads(t.Context())
}

// publishedVerificationReadDDL returns the statements published 0012 and
// 0013 ran on the tables published 0011 created as rowstore without read_at.
func publishedVerificationReadDDL(t *testing.T) []string {
	t.Helper()
	tables := []string{}
	for _, table := range historicalVerificationReadTables {
		tables = append(tables, table.table)
	}
	var want []string
	for _, name := range []string{"0012_verification_operations.sql", "0013_verification_read.sql"} {
		data, err := os.ReadFile(filepath.Join("testdata", "published_migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		for _, statement := range strings.Split(string(data), ";") {
			var lines []string
			for _, line := range strings.Split(statement, "\n") {
				if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "--") {
					lines = append(lines, line)
				}
			}
			statement = strings.Join(lines, " ")
			fields := strings.Fields(statement)
			switch {
			case len(fields) > 2 && fields[0] == "ALTER" && slices.Contains(tables, fields[2]):
			case len(fields) > 4 && fields[0] == "CREATE" && fields[1] == "INDEX" && slices.Contains(tables, strings.SplitN(fields[4], "(", 2)[0]):
			default:
				continue
			}
			want = append(want, statement)
		}
	}
	if len(want) != 2*len(tables)+1 {
		t.Fatalf("published 0012 and 0013 hold %d statements on the historical tables, want %d: %q", len(want), 2*len(tables)+1, want)
	}
	return want
}

// A database that applied the published 0011 holds the verification tables as
// rowstore without read_at. Before files 0012 and 0013, startup runs exactly
// the statements the published files ran on those tables, so the verification
// list reads find read_at. A start that stops after any statement converges on
// the next start without a duplicate column or key, and a replay changes
// nothing. A new database's columnstore tables, which have read_at from 0011,
// get no DDL.
func TestHistoricalVerificationUpgradeRestoresPublishedReadSchema(t *testing.T) {
	want := publishedVerificationReadDDL(t)

	upgraded := historicalVerificationSchema()
	if err := upgradeVerificationReads(t, upgraded); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(upgraded.ddl, want) {
		t.Fatalf("upgrade DDL =\n%q\nwant the published statements\n%q", upgraded.ddl, want)
	}
	for _, table := range historicalVerificationReadTables {
		if !upgraded.objects[table.table+".read_at"] || !upgraded.objects[table.table+"."+table.table+"_read_page"] {
			t.Fatalf("%s lacks read_at or its read-page key after the upgrade: %v", table.table, upgraded.objects)
		}
	}
	upgraded.ddl = nil
	if err := upgradeVerificationReads(t, upgraded); err != nil || len(upgraded.ddl) != 0 {
		t.Fatalf("replay err=%v DDL %q, want no DDL", err, upgraded.ddl)
	}

	for stop := 1; stop <= len(want); stop++ {
		t.Run(fmt.Sprintf("start stops at statement %d", stop), func(t *testing.T) {
			s := historicalVerificationSchema()
			s.failAt = stop
			if err := upgradeVerificationReads(t, s); err == nil {
				t.Fatal("the stopped start succeeded")
			}
			s.failAt = 0
			if err := upgradeVerificationReads(t, s); err != nil {
				t.Fatalf("restart: %v", err)
			}
			if len(s.ddl) != len(want)+1 {
				t.Fatalf("stopped start and restart ran %d statements, want %d", len(s.ddl), len(want)+1)
			}
			if !maps.Equal(s.objects, upgraded.objects) {
				t.Fatalf("restart schema %v, want %v", s.objects, upgraded.objects)
			}
		})
	}

	fresh := newVerificationSchema()
	if err := upgradeVerificationReads(t, fresh); err != nil || len(fresh.ddl) != 0 {
		t.Fatalf("new database err=%v DDL %q, want no DDL", err, fresh.ddl)
	}
}
