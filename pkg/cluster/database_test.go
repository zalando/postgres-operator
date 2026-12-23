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
)

// this is a mock struct that represents
// the Connector interface from the database/sql/driver package
type mockConnector struct {
	rows            driver.Rows
	executedQueries *[]string
}

func (m *mockConnector) Connect(context.Context) (driver.Conn, error) {
	return &mockConn{rows: m.rows, executedQueries: m.executedQueries}, nil
}

func (m *mockConnector) Driver() driver.Driver {
	return nil
}

// this is a mock struct that represents
// the Connection interface from the database/sql/driver package
type mockConn struct {
	rows            driver.Rows
	executedQueries *[]string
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

func (m *mockConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if m.executedQueries != nil {
		*m.executedQueries = append(*m.executedQueries, query)
	}
	return driver.RowsAffected(1), nil
}

// the reason we need this is because sql.DB.Query calls QueryerContext
// here the fakeConn is implicitly implementing the QueryerContext interface
func (m *mockConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if m.executedQueries != nil {
		*m.executedQueries = append(*m.executedQueries, query)
	}
	return m.rows, nil
}

// this is the mock struct that represents
// the Rows interface from the database/sql/driver package
type fakeRows struct {
	columns []string
	rows    [][]driver.Value
	rowErrs map[int]error
	pos     int
}

func (f *fakeRows) Columns() []string {
	if len(f.columns) > 0 {
		return f.columns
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

func TestRenderConnectionPoolerLookupSQL(t *testing.T) {
	tests := []struct {
		name           string
		schema         string
		user           string
		expectedSchema string
		expectedUser   string
	}{
		{
			name:           "default pooler identifiers",
			schema:         "pooler",
			user:           "pooler",
			expectedSchema: `"pooler"`,
			expectedUser:   `"pooler"`,
		},
		{
			name:           "mixed-case identifiers",
			schema:         "PoolerSchema",
			user:           "PoolerUser",
			expectedSchema: `"PoolerSchema"`,
			expectedUser:   `"PoolerUser"`,
		},
		{
			name:           "hyphenated and reserved identifiers",
			schema:         "my-pooler",
			user:           "user",
			expectedSchema: `"my-pooler"`,
			expectedUser:   `"user"`,
		},
		{
			name:           "identifiers containing double quotes",
			schema:         `pooler"schema`,
			user:           `pooler"user`,
			expectedSchema: `"pooler""schema"`,
			expectedUser:   `"pooler""user"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stmt, err := renderConnectionPoolerLookupSQL(tt.schema, tt.user)
			require.NoError(t, err)

			assert.Contains(t, stmt, "CREATE SCHEMA IF NOT EXISTS "+tt.expectedSchema+";")
			assert.Contains(t, stmt, "CREATE OR REPLACE FUNCTION "+tt.expectedSchema+".user_lookup(")
			assert.Contains(t, stmt, "REVOKE ALL ON FUNCTION "+tt.expectedSchema+".user_lookup(text)")
			assert.Contains(t, stmt, "FROM public, "+tt.expectedUser+";")
			assert.Contains(t, stmt, "GRANT EXECUTE ON FUNCTION "+tt.expectedSchema+".user_lookup(text)")
			assert.Contains(t, stmt, "TO "+tt.expectedUser+";")
			assert.Contains(t, stmt, "GRANT USAGE ON SCHEMA "+tt.expectedSchema+" TO "+tt.expectedUser+";")
		})
	}
}

func TestPublicationSQLStatements(t *testing.T) {
	var queries []string
	db := sql.OpenDB(&mockConnector{
		rows: &fakeRows{
			columns: []string{"pubname", "pubtables"},
			rows: [][]driver.Value{
				{"fes_db_app", `"public"."Orders", "my-schema"."order-events"`},
				{"fes_db_empty", ""},
			},
		},
		executedQueries: &queries,
	})
	defer db.Close()

	c := &Cluster{
		pgDb:   db,
		logger: logger,
	}

	pubs, err := c.getPublications()
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"fes_db_app":   `"public"."Orders", "my-schema"."order-events"`,
		"fes_db_empty": "",
	}, pubs)

	tableList := `"public"."Orders", "my-schema"."order-events"`
	require.NoError(t, c.executeCreatePublication(`fes_my-db_app"1`, tableList))
	require.NoError(t, c.executeAlterPublication(`fes_my-db_app"1`, tableList))
	require.NoError(t, c.executeDropPublication(`fes_my-db_app"1`))

	require.Len(t, queries, 4)
	assert.Contains(t, queries[0], `replace(pt.schemaname::text, '"', '""')`)
	assert.Contains(t, queries[0], `replace(pt.tablename::text, '"', '""')`)
	assert.Equal(t, `CREATE PUBLICATION "fes_my-db_app""1" FOR TABLE "public"."Orders", "my-schema"."order-events" WITH (publish = 'insert, update');`, queries[1])
	assert.Equal(t, `ALTER PUBLICATION "fes_my-db_app""1" SET TABLE "public"."Orders", "my-schema"."order-events";`, queries[2])
	assert.Equal(t, `DROP PUBLICATION "fes_my-db_app""1";`, queries[3])
}
