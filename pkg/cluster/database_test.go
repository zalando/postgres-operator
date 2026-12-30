package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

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

type fakeUserRows struct {
	rows [][]driver.Value
	pos  int
}

func (f *fakeUserRows) Columns() []string {
	return []string{"rolname", "rolpassword", "rolsuper", "rolinherit",
		"rolcreaterole", "rolcreatedb", "rolcanlogin", "setconfig", "memberof"}
}

func (f *fakeUserRows) Close() error {
	return nil
}

func (f *fakeUserRows) Next(dest []driver.Value) error {
	if f.pos >= len(f.rows) {
		return io.EOF
	}
	copy(dest, f.rows[f.pos])
	f.pos++
	return nil
}

func TestReadPgUsersFromDatabaseMarksSuffixedLoginRoleDeleted(t *testing.T) {
	rows := &fakeUserRows{
		rows: [][]driver.Value{
			{"foo_deleted", "", false, true, false, false, true, []byte("{}"), []byte("{}")},
			{"bar_deleted", "", false, true, false, false, false, []byte("{}"), []byte("{}")},
			{"baz", "", false, true, false, false, true, []byte("{}"), []byte("{}")},
		},
	}
	db := sql.OpenDB(&mockConnector{rows: rows})
	defer db.Close()

	c := &Cluster{pgDb: db}
	c.OpConfig.RoleDeletionSuffix = "_deleted"
	users, err := c.readPgUsersFromDatabase([]string{"foo_deleted", "bar_deleted", "baz"})
	require.NoError(t, err)

	assert.True(t, users["foo_deleted"].Deleted, "suffixed role must be deprecated even with LOGIN enabled")
	assert.True(t, users["bar_deleted"].Deleted)
	assert.False(t, users["baz"].Deleted)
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

func TestWaitForLogicalReplicationSlots(t *testing.T) {
	queryErr := errors.New("query failed")
	var inactive, lagging logicalReplicationSlotIssues
	require.NoError(t, json.Unmarshal([]byte(`{"non_streaming":[{"slot_name":"slot","state":"inactive"}]}`), &inactive))
	require.NoError(t, json.Unmarshal([]byte(`{"lagging":[{"slot_name":"slot","lag_bytes":"100"}]}`), &lagging))
	tests := []struct {
		name       string
		results    []logicalReplicationSlotIssues
		err        error
		want       logicalReplicationSlotIssues
		wantErr    error
		wantChecks int
	}{
		{name: "ready", results: []logicalReplicationSlotIssues{{}}, wantChecks: 1},
		{name: "reconnected", results: []logicalReplicationSlotIssues{inactive, {}}, wantChecks: 2},
		{name: "timeout", results: []logicalReplicationSlotIssues{inactive}, want: inactive, wantChecks: 3},
		{name: "lagging", results: []logicalReplicationSlotIssues{lagging}, want: lagging, wantChecks: 1},
		{name: "lag while waiting", results: []logicalReplicationSlotIssues{inactive, lagging}, want: lagging, wantChecks: 2},
		{name: "query error", err: queryErr, wantErr: queryErr, wantChecks: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checks := 0
			got, err := waitForLogicalReplicationSlots(func() (logicalReplicationSlotIssues, error) {
				checks++
				if tt.err != nil {
					return logicalReplicationSlotIssues{}, tt.err
				}
				index := checks - 1
				if index >= len(tt.results) {
					index = len(tt.results) - 1
				}
				return tt.results[index], nil
			}, time.Millisecond, 3*time.Millisecond)

			assert.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantChecks, checks)
		})
	}
}
