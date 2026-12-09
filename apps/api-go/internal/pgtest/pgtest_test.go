package pgtest_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
)

func TestTruncateAsOwnerEmptiesWhatClubAppCannot(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pg.ExecAsOwner(t, `INSERT INTO users (login_id, full_name, role, password_hash)
		VALUES ('fictional-user', 'Fictional User', 'student', 'not-a-real-hash')`)
	app, err := pgx.Connect(t.Context(), pg.AppURL())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Close(context.Background()) }()
	if _, err := app.Exec(t.Context(), "TRUNCATE users CASCADE"); err == nil {
		t.Fatal("club_app could truncate")
	}

	pg.TruncateAsOwner(t, "users", "rounds")

	var users int
	if err := app.QueryRow(t.Context(), "SELECT count(*) FROM users").Scan(&users); err != nil || users != 0 {
		t.Fatalf("users = %d, %v", users, err)
	}
}
