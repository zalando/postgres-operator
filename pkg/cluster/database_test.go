package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// this is a mock struct that represents
// the Connector interface from the database/sql/driver package
type mockConnector struct {
	rows driver.Rows
}

func (m *mockConnector) Connect(context.Context) (driver.Conn, error) {
	return &mockConn{rows: m.rows}, nil
}

func (m *mockConnector) Driver() driver.Driver {
	return nil
}

// this is a mock struct that represents
// the Connection interface from the database/sql/driver package
type mockConn struct {
	rows driver.Rows
}

func (m *mockConn) Prepare(query string) (driver.Stmt, error) {
	return nil, nil
}

func (m *mockConn) Begin() (driver.Tx, error) {
	return nil, nil
}

func (m *mockConn) Close() error {
	return nil
}

// the reason we need this is because sql.DB.Query calls QueryerContext
// here the fakeConn is implicitly implementing the QueryerContext interface
func (m *mockConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return m.rows, nil
}

// this is the mock struct that represents
// the Rows interface from the database/sql/driver package
type fakeRows struct {
	rows    [][]driver.Value
	rowErrs map[int]error
	pos     int
}

func (f *fakeRows) Columns() []string {
	return []string{"datname", "owner"}
}

func (f *fakeRows) Close() error {
	return nil
}

func (f *fakeRows) Next(dest []driver.Value) error {
	if f.pos >= len(f.rows) {
		return io.EOF
	}

	if err := f.rowErrs[f.pos]; err != nil {
		f.pos++
		return err
	}

	copy(dest, f.rows[f.pos])
	f.pos++
	return nil
}

func TestGetDatabases(t *testing.T) {
	tests := []struct {
		name    string
		rows    *fakeRows
		want    map[string]string
		wantErr string
	}{
		{
			name: "success",
			rows: &fakeRows{
				rows: [][]driver.Value{
					{"postgres", "postgres"},
					{"test_db", "test_owner"},
				},
			},
			want: map[string]string{
				"postgres": "postgres",
				"test_db":  "test_owner",
			},
		},
		{
			name: "partial result returns error",
			rows: &fakeRows{
				rows: [][]driver.Value{
					{"postgres", "postgres"},
					{"test_db", "test_owner"},
				},
				rowErrs: map[int]error{1: errors.New("connection reset")},
			},
			wantErr: "error when iterating database rows",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := sql.OpenDB(&mockConnector{rows: tt.rows})
			defer db.Close()

			c := &Cluster{pgDb: db}
			got, err := c.getDatabases()

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, got)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// fakeDBConnector is a minimal database/sql connector recording executed statements.
type fakeDBConnector struct {
	failures int // number of upcoming statements that fail
	execs    []string
}

func (f *fakeDBConnector) Connect(context.Context) (driver.Conn, error) {
	return &fakeDBConn{f}, nil
}

func (f *fakeDBConnector) Driver() driver.Driver { return nil }

type fakeDBConn struct{ f *fakeDBConnector }

func (c *fakeDBConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (c *fakeDBConn) Close() error                        { return nil }
func (c *fakeDBConn) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }

func (c *fakeDBConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.f.execs = append(c.f.execs, query)
	if c.f.failures > 0 {
		c.f.failures--
		return nil, errors.New(`role "global_db_writer" does not exist`)
	}
	return driver.RowsAffected(0), nil
}

func TestSyncGlobalDefaultPrivilegesRetry(t *testing.T) {
	connector := &fakeDBConnector{failures: 1}
	var cluster Cluster
	cluster.pgDb = sql.OpenDB(connector)
	defer cluster.pgDb.Close()

	// first attempt fails: the error is reported, so the sync run is marked as failed
	errs := cluster.syncGlobalDefaultPrivileges("global_db", false)
	assert.Len(t, errs, 1)
	assert.Contains(t, errs[0], "could not alter default privileges for database global_db")

	// a later sync runs the grants again for the already existing database
	errs = cluster.syncGlobalDefaultPrivileges("global_db", false)
	assert.Empty(t, errs)
	assert.Len(t, connector.execs, 2)
	for _, q := range connector.execs {
		assert.True(t, strings.Contains(q, "ALTER DEFAULT PRIVILEGES"))
		assert.Contains(t, q, "global_db_owner")
	}

	// with default users the owner_user role gets the grants as well
	connector.execs = nil
	errs = cluster.syncGlobalDefaultPrivileges("global_db", true)
	assert.Empty(t, errs)
	assert.Len(t, connector.execs, 2)
}
