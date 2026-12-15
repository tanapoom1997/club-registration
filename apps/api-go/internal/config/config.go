// Package config reads the api's settings from the environment once at boot and refuses to start
// on a wrong value (fail fast). The names, defaults, bounds and accepted spellings are those of
// apps/api/src/config.ts, except that APP_ENV replaces NODE_ENV (docs/go-migration.md D4).
package config

import (
	"math"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/jsnumber"
)

// Env is APP_ENV.
type Env string

// The values APP_ENV accepts.
const (
	EnvDevelopment Env = "development"
	EnvTest        Env = "test"
	EnvProduction  Env = "production"
)

// Pool is the database pool's settings.
type Pool struct {
	MaxConns int
	// Bounds both opening a connection and waiting for a free one when the pool is full, as
	// node-postgres's connectionTimeoutMillis does.
	ConnectionTimeout        time.Duration
	StatementTimeout         time.Duration
	IdleInTransactionTimeout time.Duration
}

// DefaultPool holds starting points, not measurements: the load test on the real host (O5)
// decides the production values, which come from env (DB_*) so they change without a rebuild.
var DefaultPool = Pool{
	MaxConns:                 20,
	ConnectionTimeout:        5 * time.Second,
	StatementTimeout:         10 * time.Second,
	IdleInTransactionTimeout: 10 * time.Second,
}

// Queue is the queue's timeouts (README Phase 3).
type Queue struct {
	// A ticket (waiting or admitted) whose last heartbeat is older than this expires.
	IdleTimeout time.Duration
	// An admitted ticket expires this long after its admission, heartbeats or not.
	AdmissionTTL time.Duration
}

// DefaultQueue holds estimates until the load test on the real host (O5). The page polls every
// 3–5 s, so 60 s is a dozen missed heartbeats; 10 minutes is long enough to read the list and
// choose.
var DefaultQueue = Queue{IdleTimeout: 60 * time.Second, AdmissionTTL: 600 * time.Second}

// An idle timeout of a few polls would expire students who are still there; the TTL is kept
// within the 2 h session, and a TTL shorter than a minute leaves no time to choose.
const (
	MinQueueIdleTimeoutSeconds  = 15
	MaxQueueIdleTimeoutSeconds  = 3_600
	MinQueueAdmissionTTLSeconds = 60
	MaxQueueAdmissionTTLSeconds = 7_200
)

const (
	defaultPort = 3000
	maxPort     = 65535
	maxPoolSize = 100
	// 0 would mean "no limit" to Postgres for every timeout, which is never what an operator wants.
	maxTimeoutMS = 600_000
	// HS256 is only as strong as its key; 32 characters of randomness is the floor.
	minJWTSecretLength = 32
	// Number.MAX_SAFE_INTEGER: Zod's int() reports an integer beyond it as an issue of its own.
	maxSafeInteger = 1<<53 - 1
)

// appDBPasswordPattern: the password is embedded in DATABASE_URL by the env file, so only
// characters a URL keeps as they are.
var appDBPasswordPattern = regexp.MustCompile(`^[0-9a-f]{32,}$`)

// ValidAppDBPassword reports whether s may be club_app's password (APP_DB_PASSWORD).
func ValidAppDBPassword(s string) bool { return appDBPasswordPattern.MatchString(s) }

// Database is what tools that only touch the database need (migrate needs less still).
type Database struct {
	DatabaseURL string
	Pool        Pool
}

// Config is the server's whole configuration.
type Config struct {
	Database
	Port       int
	Env        Env
	TrustProxy bool
	JWTSecret  string
	Queue      Queue
}

// Migrate is what the migrate command needs: it connects as the database owner and gives
// club_app its login. AppDBPassword is empty when unset, so development keeps running the api
// as the owner; compose.prod.yml requires it.
type Migrate struct {
	DatabaseURL   string
	AppDBPassword string
}

// LookupFunc reads one variable, as os.LookupEnv does.
type LookupFunc func(name string) (string, bool)

// Error names the variables that are wrong, never their values: a value may be a secret such as
// the database password.
type Error struct {
	// Fields has one entry per problem, in the order of the schema, so a variable can repeat.
	Fields []string
}

func (e *Error) Error() string {
	return "invalid environment variables: " + strings.Join(e.Fields, ", ")
}

// Load reads the server's configuration.
func Load(lookup LookupFunc) (Config, error) {
	p := parser{lookup: lookup}
	cfg := Config{Database: p.database()}
	cfg.Port = p.integer("PORT", defaultPort, 1, maxPort, false)
	cfg.Env = p.env("APP_ENV")
	cfg.TrustProxy = p.boolean("TRUST_PROXY")
	cfg.JWTSecret = p.secret("JWT_SECRET")
	cfg.Queue = Queue{
		IdleTimeout: p.seconds("QUEUE_IDLE_TIMEOUT_SECONDS", DefaultQueue.IdleTimeout,
			MinQueueIdleTimeoutSeconds, MaxQueueIdleTimeoutSeconds),
		AdmissionTTL: p.seconds("QUEUE_ADMISSION_TTL_SECONDS", DefaultQueue.AdmissionTTL,
			MinQueueAdmissionTTLSeconds, MaxQueueAdmissionTTLSeconds),
	}
	return cfg, p.err()
}

// LoadDatabase reads what database-only tools need. They must not demand server-only secrets
// such as JWT_SECRET.
func LoadDatabase(lookup LookupFunc) (Database, error) {
	p := parser{lookup: lookup}
	db := p.database()
	return db, p.err()
}

// LoadMigrate reads what the migrate command needs.
func LoadMigrate(lookup LookupFunc) (Migrate, error) {
	p := parser{lookup: lookup}
	m := Migrate{DatabaseURL: p.nonEmpty("DATABASE_URL")}
	// Compose hands a variable the env file leaves out as an empty string: empty means unset.
	if pw, ok := lookup("APP_DB_PASSWORD"); ok && pw != "" {
		if !ValidAppDBPassword(pw) {
			p.fail("APP_DB_PASSWORD")
		}
		m.AppDBPassword = pw
	}
	return m, p.err()
}

// ParsePort reads PORT alone, for the healthcheck command, which must not need the server's
// secrets to ask the server whether it is up.
func ParsePort(lookup LookupFunc) (int, error) {
	p := parser{lookup: lookup}
	port := p.integer("PORT", defaultPort, 1, maxPort, false)
	return port, p.err()
}

type parser struct {
	lookup LookupFunc
	issues []string
}

func (p *parser) fail(name string) { p.issues = append(p.issues, name) }

func (p *parser) err() error {
	if len(p.issues) == 0 {
		return nil
	}
	return &Error{Fields: p.issues}
}

func (p *parser) database() Database {
	return Database{
		DatabaseURL: p.nonEmpty("DATABASE_URL"),
		Pool: Pool{
			// Postgres's max_connections must stay comfortably above this (compose.prod.yml).
			MaxConns: p.integer("DB_POOL_MAX", DefaultPool.MaxConns, 1, maxPoolSize, true),
			ConnectionTimeout: p.millis("DB_CONNECTION_TIMEOUT_MS",
				DefaultPool.ConnectionTimeout),
			StatementTimeout: p.millis("DB_STATEMENT_TIMEOUT_MS", DefaultPool.StatementTimeout),
			IdleInTransactionTimeout: p.millis("DB_IDLE_IN_TRANSACTION_TIMEOUT_MS",
				DefaultPool.IdleInTransactionTimeout),
		},
	}
}

func (p *parser) nonEmpty(name string) string {
	v, ok := p.lookup(name)
	if !ok || v == "" {
		p.fail(name)
	}
	return v
}

// secret is a string of at least minJWTSecretLength characters, counted in code points as Zod's
// min() counts them, so the same secret passes or fails in both implementations.
func (p *parser) secret(name string) string {
	v, ok := p.lookup(name)
	if !ok || utf8.RuneCountInString(v) < minJWTSecretLength {
		p.fail(name)
	}
	return v
}

func (p *parser) env(name string) Env {
	v, ok := p.lookup(name)
	if !ok {
		return EnvDevelopment
	}
	switch e := Env(v); e {
	case EnvDevelopment, EnvTest, EnvProduction:
		return e
	}
	p.fail(name)
	return ""
}

// boolean accepts what Zod's z.stringbool() accepts, in any letter case, and defaults to false.
func (p *parser) boolean(name string) bool {
	v, ok := p.lookup(name)
	if !ok {
		return false
	}
	switch strings.ToLower(v) {
	case "true", "1", "yes", "on", "y", "enabled":
		return true
	case "false", "0", "no", "off", "n", "disabled":
		return false
	}
	p.fail(name)
	return false
}

func (p *parser) millis(name string, fallback time.Duration) time.Duration {
	ms := p.integer(name, int(fallback.Milliseconds()), 1, maxTimeoutMS, true)
	return time.Duration(ms) * time.Millisecond
}

func (p *parser) seconds(name string, fallback time.Duration, minSeconds, maxSeconds int) time.Duration {
	s := p.integer(name, int(fallback.Seconds()), minSeconds, maxSeconds, true)
	return time.Duration(s) * time.Second
}

// integer reads a whole number in [minimum, maximum] the way Zod's
// z.coerce.number().int().min().max() does, reporting the same number of issues: one for text
// that is not a finite number or not whole (which stops the other checks), otherwise one for an
// unsafe integer plus one for each bound it breaks. emptyAsUnset treats "" as unset.
func (p *parser) integer(name string, fallback, minimum, maximum int, emptyAsUnset bool) int {
	raw, ok := p.lookup(name)
	if !ok || (emptyAsUnset && raw == "") {
		return fallback
	}
	n := jsnumber.FromString(raw)
	if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) {
		p.fail(name)
		return 0
	}
	valid := true
	for _, broken := range []bool{
		math.Abs(n) > maxSafeInteger,
		n < float64(minimum),
		n > float64(maximum),
	} {
		if broken {
			p.fail(name)
			valid = false
		}
	}
	if !valid {
		return 0
	}
	return int(n)
}
