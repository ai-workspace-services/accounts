package store

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestProxyAccessAuditFailureRollsBack(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectExec("SELECT pg_advisory_xact_lock").WithArgs("target").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT proxy_access_state").WithArgs("target").
		WillReturnRows(sqlmock.NewRows([]string{"proxy_access_state"}).AddRow("active"))
	mock.ExpectExec("INSERT INTO account_quota_states").WithArgs("target", "paused").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("INSERT INTO audit_logs").WillReturnError(errors.New("audit unavailable"))
	mock.ExpectRollback()

	err = (&postgresStore{db: db}).SetProxyAccessWithAudit(context.Background(), "target", "paused", &AuditLog{
		Action: "admin.user.proxy.pause", ActorUUID: "actor",
		Details: map[string]any{"target_uuid": "target", "reason": "test"},
	})
	if err == nil {
		t.Fatal("expected audit write failure")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
