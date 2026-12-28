package users

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zalando/postgres-operator/v2/pkg/spec"
)

const testRoleDeletionSuffix = "_deleted"

func testUserSyncStrategy() DefaultUserSyncStrategy {
	return DefaultUserSyncStrategy{RoleDeletionSuffix: testRoleDeletionSuffix}
}

type recordingConnector struct {
	queries  []string
	execHook func(query string) error
}

func (c *recordingConnector) Connect(context.Context) (driver.Conn, error) {
	return &recordingConn{connector: c}, nil
}

func (c *recordingConnector) Driver() driver.Driver {
	return nil
}

type recordingConn struct {
	connector *recordingConnector
}

func (c *recordingConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("Prepare is not implemented")
}

func (c *recordingConn) Close() error {
	return nil
}

func (c *recordingConn) Begin() (driver.Tx, error) {
	return nil, errors.New("Begin is not implemented")
}

func (c *recordingConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.connector.queries = append(c.connector.queries, query)
	if c.connector.execHook != nil {
		if err := c.connector.execHook(query); err != nil {
			return nil, err
		}
	}
	return driver.RowsAffected(0), nil
}

func newRecordingDB(t *testing.T, execHook func(query string) error) (*sql.DB, *recordingConnector) {
	t.Helper()
	connector := &recordingConnector{execHook: execHook}
	db := sql.OpenDB(connector)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})
	return db, connector
}

func TestExecuteSyncRequestsDoesNotRenameWhenAlterFails(t *testing.T) {
	strategy := testUserSyncStrategy()
	requests := strategy.ProduceSyncRequests(
		spec.PgUserMap{
			"foo": {Name: "foo", Flags: []string{"LOGIN"}},
		},
		spec.PgUserMap{},
	)
	require.Len(t, requests, 2)
	require.Equal(t, spec.PGsyncUserAlter, int(requests[0].Kind))
	require.Equal(t, spec.PGSyncUserRename, int(requests[1].Kind))

	alterErr := errors.New("could not revoke login")
	db, connector := newRecordingDB(t, func(query string) error {
		if strings.Contains(query, "ALTER ROLE") {
			return alterErr
		}
		return nil
	})

	err := strategy.ExecuteSyncRequests(requests, db)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not alter user")
	assert.Contains(t, err.Error(), alterErr.Error())

	require.Len(t, connector.queries, 1, "RENAME must not run after the ALTER failed")
	assert.Contains(t, connector.queries[0], `ALTER ROLE "foo"`)
	assert.Contains(t, connector.queries[0], "NOLOGIN")
	assert.NotContains(t, strings.Join(connector.queries, "\n"), "RENAME")
}

func TestExecuteSyncRequestsRetriesDeferredRenameAfterAlterSucceeds(t *testing.T) {
	strategy := testUserSyncStrategy()
	requests := []spec.PgSyncUserRequest{
		{
			Kind: spec.PGsyncUserAlter,
			User: spec.PgUser{Name: "foo", Flags: []string{"NOLOGIN"}},
		},
		{
			Kind: spec.PGSyncUserRename,
			User: spec.PgUser{Name: "foo"},
		},
		{
			Kind: spec.PGSyncUserAdd,
			User: spec.PgUser{Name: "bar", Flags: []string{"LOGIN"}},
		},
	}

	alterAttempts := 0
	db, connector := newRecordingDB(t, func(query string) error {
		if strings.Contains(query, `ALTER ROLE "foo"`) {
			alterAttempts++
			if alterAttempts == 1 {
				return errors.New("temporary failure")
			}
		}
		return nil
	})

	require.NoError(t, strategy.ExecuteSyncRequests(requests, db))
	require.Len(t, connector.queries, 4)

	assert.Contains(t, connector.queries[0], `ALTER ROLE "foo"`)
	assert.Contains(t, connector.queries[0], "NOLOGIN")
	assert.Contains(t, connector.queries[1], `CREATE ROLE "bar"`)
	assert.Contains(t, connector.queries[2], `ALTER ROLE "foo"`)
	assert.Contains(t, connector.queries[2], "NOLOGIN")
	assert.Contains(t, connector.queries[3], `ALTER ROLE "foo" RENAME TO "foo_deleted"`)
}

func TestProduceSyncRequestsRemoval(t *testing.T) {
	strategy := testUserSyncStrategy()
	requests := strategy.ProduceSyncRequests(
		spec.PgUserMap{
			"foo": {Name: "foo", Flags: []string{"LOGIN"}, MemberOf: []string{"team"}},
		},
		spec.PgUserMap{},
	)

	require.Len(t, requests, 2)
	assert.Equal(t, spec.PGsyncUserAlter, int(requests[0].Kind))
	assert.ElementsMatch(t, []string{"NOLOGIN"}, requests[0].User.Flags)
	assert.Equal(t, spec.PGSyncUserRename, int(requests[1].Kind))
	assert.Equal(t, "foo", requests[1].User.Name)
	assert.False(t, requests[1].User.Deleted)
}

func TestProduceAndExecuteSyncRequestsReAddDeprecatedRole(t *testing.T) {
	tests := []struct {
		name         string
		dbUser       spec.PgUser
		expectedFlag []string
	}{
		{
			name:         "nologin deprecated role",
			dbUser:       spec.PgUser{Name: "foo_deleted", Deleted: true},
			expectedFlag: []string{"LOGIN"},
		},
		{
			name:         "legacy deprecated role with login enabled",
			dbUser:       spec.PgUser{Name: "foo_deleted", Flags: []string{"LOGIN"}, Deleted: true},
			expectedFlag: []string{"LOGIN"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			strategy := testUserSyncStrategy()
			requests := strategy.ProduceSyncRequests(
				spec.PgUserMap{"foo_deleted": tt.dbUser},
				spec.PgUserMap{"foo": {Name: "foo", Deleted: true, Flags: []string{"LOGIN"}}},
			)

			require.Len(t, requests, 2)
			assert.Equal(t, spec.PGsyncUserAlter, int(requests[0].Kind))
			assert.Equal(t, tt.expectedFlag, requests[0].User.Flags)
			assert.Equal(t, spec.PGSyncUserRename, int(requests[1].Kind))
			assert.Equal(t, "foo_deleted", requests[1].User.Name)
			assert.True(t, requests[1].User.Deleted)

			db, connector := newRecordingDB(t, nil)
			require.NoError(t, strategy.ExecuteSyncRequests(requests, db))
			require.Len(t, connector.queries, 2)
			assert.Contains(t, connector.queries[0], `ALTER ROLE "foo_deleted"`)
			assert.Equal(t, 1, strings.Count(connector.queries[0], "LOGIN"))
			assert.Contains(t, connector.queries[1], `ALTER ROLE "foo_deleted" RENAME TO "foo"`)
		})
	}
}

func TestProduceSyncRequestsNeverDoubleSuffixDeprecatedRole(t *testing.T) {
	tests := []struct {
		name   string
		dbUser spec.PgUser
	}{
		{
			name:   "deleted flag set",
			dbUser: spec.PgUser{Name: "foo_deleted", Flags: []string{"LOGIN"}, Deleted: true},
		},
		{
			name:   "legacy role without deleted flag",
			dbUser: spec.PgUser{Name: "foo_deleted", Flags: []string{"LOGIN"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			strategy := testUserSyncStrategy()
			requests := strategy.ProduceSyncRequests(
				spec.PgUserMap{"foo_deleted": tt.dbUser},
				spec.PgUserMap{},
			)

			assert.Empty(t, requests, "a role with the deletion suffix must not be renamed again")
		})
	}
}
