package db

import (
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
)

// AppRole is the role the api connects as in production. The migration that creates it
// (migrations/20261119000000_app-role.sql) grants it only the statements the api runs, so a bug
// or an injection in the api cannot change the schema, rewrite registration_events, read the
// migration table, or reach superuser-only functions such as COPY ... TO PROGRAM. Fixed rather
// than configurable: the migrations grant to it by name.
const AppRole = "club_app"

const (
	scramIterations = 4096
	scramSaltBytes  = 16
	// unreachableRetry is how long the server waits before asking an unreachable database again.
	unreachableRetry = 2 * time.Second
)

var verifierPattern = regexp.MustCompile(
	`^SCRAM-SHA-256\$\d+:[A-Za-z0-9+/=]+\$[A-Za-z0-9+/=]+:[A-Za-z0-9+/=]+$`)

// ScramSHA256Verifier is the SCRAM-SHA-256 verifier Postgres stores for a password (RFC
// 5802/7677, the format of pg_authid.rolpassword), computed as psql's \password does. ALTER ROLE
// then carries the verifier, never the password, so a server log of the statement (an error,
// log_statement) cannot leak it. SASLprep is the identity for the hex passwords
// config.ValidAppDBPassword allows.
func ScramSHA256Verifier(password string, salt []byte, iterations int) (string, error) {
	salted, err := pbkdf2.Key(sha256.New, password, salt, iterations, sha256.Size)
	if err != nil {
		return "", fmt.Errorf("derive SCRAM key: %w", err)
	}
	clientKey := hmacSHA256(salted, "Client Key")
	storedKey := sha256.Sum256(clientKey)
	serverKey := hmacSHA256(salted, "Server Key")
	b64 := base64.StdEncoding.EncodeToString
	return "SCRAM-SHA-256$" + strconv.Itoa(iterations) + ":" + b64(salt) + "$" +
		b64(storedKey[:]) + ":" + b64(serverKey), nil
}

func hmacSHA256(key []byte, message string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(message))
	return mac.Sum(nil)
}

// EnableAppRoleLogin gives club_app password as its login. Run by migrate (as the database
// owner) after the migrations: the migration creates the role NOLOGIN because a password is a
// deployment secret, not schema. Running it again replaces the password, so rotating it is:
// change APP_DB_PASSWORD in the env file, then `up` again.
func EnableAppRoleLogin(ctx context.Context, databaseURL, password string) error {
	if !config.ValidAppDBPassword(password) {
		return errors.New("APP_DB_PASSWORD must be at least 32 lower-case hex characters")
	}
	salt := make([]byte, scramSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return fmt.Errorf("read random salt: %w", err)
	}
	verifier, err := ScramSHA256Verifier(password, salt, scramIterations)
	if err != nil {
		return err
	}
	// ALTER ROLE takes no bind parameters. The verifier is built above from base64 and fixed text
	// and checked again here, so it can be quoted as it is.
	if !verifierPattern.MatchString(verifier) {
		return errors.New("unexpected SCRAM verifier format")
	}
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		return fmt.Errorf("connect as the database owner: %w", err)
	}
	defer func() { _ = conn.Close(ctx) }() // a close error after the statement changes nothing
	//nolint:gosec // G202: the verifier matched verifierPattern above; ALTER ROLE takes no parameters
	if _, err := conn.Exec(ctx, "ALTER ROLE "+AppRole+" WITH LOGIN PASSWORD '"+verifier+"'"); err != nil {
		return fmt.Errorf("set %s login: %w", AppRole, err)
	}
	return nil
}

// UnsafeRoleError is a DATABASE_URL that connects as a role able to change the schema, as
// opposed to a database that is not reachable yet.
type UnsafeRoleError struct {
	Role string
}

func (e *UnsafeRoleError) Error() string {
	return fmt.Sprintf("DATABASE_URL connects as %q, which can change the schema; "+
		"the api must connect as %s (deploy/production.env.example)", e.Role, AppRole)
}

// AssertLeastPrivilege refuses a connection that could change the schema: a superuser, a table
// owner, or a role allowed to create in public. That is what an env file still pointing
// DATABASE_URL at the owner (the setup before club_app) would give the api.
func AssertLeastPrivilege(ctx context.Context, q Querier) error {
	var role string
	var superuser, owner bool
	err := q.QueryRow(ctx, `SELECT current_user AS role,
	        r.rolsuper AS superuser,
	        has_schema_privilege('public', 'CREATE')
	          OR EXISTS (SELECT 1 FROM pg_tables WHERE schemaname = 'public'
	                     AND tableowner = current_user) AS owner
	 FROM pg_roles r WHERE r.rolname = current_user`).Scan(&role, &superuser, &owner)
	if err != nil {
		return fmt.Errorf("read the database role of DATABASE_URL: %w", err)
	}
	if superuser || owner {
		return &UnsafeRoleError{Role: role}
	}
	return nil
}

// WaitForLeastPrivilege checks the role like AssertLeastPrivilege, but retries a database it
// cannot reach: after a reboot Docker starts the api without waiting for Postgres (restart
// policies ignore depends_on), so only a role that is wrong ends the process. It returns nil once
// the role is checked, an *UnsafeRoleError, or ctx's error when the process is told to stop.
func WaitForLeastPrivilege(ctx context.Context, q Querier, onUnreachable func(error)) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := AssertLeastPrivilege(ctx, q)
		var unsafe *UnsafeRoleError
		switch {
		case err == nil:
			return nil
		case errors.As(err, &unsafe):
			return err
		case ctx.Err() != nil:
			return ctx.Err()
		}
		onUnreachable(err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(unreachableRetry):
		}
	}
}
