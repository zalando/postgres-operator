package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	acidv1 "github.com/zalando/postgres-operator/v2/pkg/apis/acid.zalan.do/v1"
	"github.com/zalando/postgres-operator/v2/pkg/spec"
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
	cols    []string
	rows    [][]driver.Value
	rowErrs map[int]error
	pos     int
}

func (f *fakeRows) Columns() []string {
	if f.cols != nil {
		return f.cols
	}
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

func TestSyncPreparedSchemas(t *testing.T) {
	tests := []struct {
		name    string
		rows    *fakeRows
		wantErr string
	}{
		{
			name: "schema already exists",
			rows: &fakeRows{
				cols: []string{"dbschema"},
				rows: [][]driver.Value{{"data"}},
			},
		},
		{
			name: "partial result returns error",
			rows: &fakeRows{
				cols:    []string{"dbschema"},
				rows:    [][]driver.Value{{"data"}, {"history"}},
				rowErrs: map[int]error{1: errors.New("connection reset")},
			},
			wantErr: "error when iterating schema rows",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := sql.OpenDB(&mockConnector{rows: tt.rows})
			defer db.Close()

			c := &Cluster{logger: logger, pgDb: db}
			err := c.syncPreparedSchemas("foo", map[string]acidv1.PreparedSchema{"data": {}})

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}

			require.NoError(t, err)
		})
	}
}

func TestSyncExtensions(t *testing.T) {
	tests := []struct {
		name    string
		rows    *fakeRows
		wantErr string
	}{
		{
			name: "extension already in the wanted schema",
			rows: &fakeRows{
				cols: []string{"extname", "nspname"},
				rows: [][]driver.Value{{"pg_trgm", "public"}},
			},
		},
		{
			name: "partial result returns error",
			rows: &fakeRows{
				cols:    []string{"extname", "nspname"},
				rows:    [][]driver.Value{{"pg_trgm", "public"}, {"hstore", "public"}},
				rowErrs: map[int]error{1: errors.New("connection reset")},
			},
			wantErr: "error when iterating extension rows",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := sql.OpenDB(&mockConnector{rows: tt.rows})
			defer db.Close()

			c := &Cluster{logger: logger, pgDb: db}
			err := c.syncExtensions(map[string]string{"pg_trgm": "public"})

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}

			require.NoError(t, err)
		})
	}
}

func TestGetPublications(t *testing.T) {
	tests := []struct {
		name    string
		rows    *fakeRows
		want    map[string]string
		wantErr string
	}{
		{
			name: "success",
			rows: &fakeRows{
				cols: []string{"pubname", "pubtables"},
				rows: [][]driver.Value{
					{"fes_a", "public.a"},
					{"fes_b", "public.b"},
				},
			},
			want: map[string]string{
				"fes_a": "public.a",
				"fes_b": "public.b",
			},
		},
		{
			name: "partial result returns error",
			rows: &fakeRows{
				cols: []string{"pubname", "pubtables"},
				rows: [][]driver.Value{
					{"fes_a", "public.a"},
					{"fes_b", "public.b"},
				},
				rowErrs: map[int]error{1: errors.New("connection reset")},
			},
			wantErr: "error when iterating publication rows",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := sql.OpenDB(&mockConnector{rows: tt.rows})
			defer db.Close()

			c := &Cluster{pgDb: db}
			got, err := c.getPublications()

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

func TestReadPgUsersFromDatabase(t *testing.T) {
	userCols := []string{"rolname", "rolpassword", "rolsuper", "rolinherit",
		"rolcreaterole", "rolcreatedb", "rolcanlogin", "roloptions", "memberof"}

	tests := []struct {
		name    string
		rows    *fakeRows
		want    spec.PgUserMap
		wantErr string
	}{
		{
			name: "no users",
			rows: &fakeRows{cols: userCols},
			want: spec.PgUserMap{},
		},
		{
			name: "partial result returns error",
			rows: &fakeRows{
				cols:    userCols,
				rows:    [][]driver.Value{{"foo_user", "md5abc", false, true, false, false, true, []byte("{}"), []byte("{}")}},
				rowErrs: map[int]error{0: errors.New("connection reset")},
			},
			wantErr: "error when iterating user rows",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := sql.OpenDB(&mockConnector{rows: tt.rows})
			defer db.Close()

			c := &Cluster{logger: logger, pgDb: db}
			got, err := c.readPgUsersFromDatabase([]string{"foo_user"})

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
