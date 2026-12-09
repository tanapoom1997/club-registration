package config

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

//nolint:gosec // G101: a fictional URL that is never connected to
const fictionalDatabaseURL = "postgres://fictional:fictional@127.0.0.1:5432/fictional"

func lookupFrom(env map[string]string) LookupFunc {
	return func(name string) (string, bool) {
		v, ok := env[name]
		return v, ok
	}
}

func validEnv(extra map[string]string) map[string]string {
	env := map[string]string{
		"DATABASE_URL": fictionalDatabaseURL,
		"JWT_SECRET":   strings.Repeat("x", 32),
	}
	for k, v := range extra {
		env[k] = v
	}
	return env
}

func errorFields(t *testing.T, err error) []string {
	t.Helper()
	var cfgErr *Error
	if !errors.As(err, &cfgErr) {
		t.Fatalf("error = %v, want *config.Error", err)
	}
	return cfgErr.Fields
}

func TestLoad(t *testing.T) {
	t.Run("fails fast without JWT_SECRET, naming the field but not any value", func(t *testing.T) {
		_, err := Load(lookupFrom(map[string]string{"DATABASE_URL": fictionalDatabaseURL}))

		if err == nil || err.Error() != "invalid environment variables: JWT_SECRET" {
			t.Fatalf("error = %v", err)
		}
		if strings.Contains(err.Error(), fictionalDatabaseURL) {
			t.Error("error contains a value")
		}
	})

	t.Run("rejects a JWT_SECRET shorter than 32 characters", func(t *testing.T) {
		_, err := Load(lookupFrom(validEnv(map[string]string{"JWT_SECRET": "too-short"})))

		if got := errorFields(t, err); !reflect.DeepEqual(got, []string{"JWT_SECRET"}) {
			t.Errorf("fields = %v", got)
		}
	})

	t.Run("accepts a complete environment with every default", func(t *testing.T) {
		cfg, err := Load(lookupFrom(validEnv(nil)))
		if err != nil {
			t.Fatal(err)
		}

		want := Config{
			Database:   Database{DatabaseURL: fictionalDatabaseURL, Pool: DefaultPool},
			Port:       3000,
			Env:        EnvDevelopment,
			TrustProxy: false,
			JWTSecret:  strings.Repeat("x", 32),
			Queue:      DefaultQueue,
		}
		if !reflect.DeepEqual(cfg, want) {
			t.Errorf("config = %+v, want %+v", cfg, want)
		}
	})

	t.Run("reads every pool and queue setting from the environment", func(t *testing.T) {
		cfg, err := Load(lookupFrom(validEnv(map[string]string{
			"DB_POOL_MAX":                       "35",
			"DB_CONNECTION_TIMEOUT_MS":          "8000",
			"DB_STATEMENT_TIMEOUT_MS":           "15000",
			"DB_IDLE_IN_TRANSACTION_TIMEOUT_MS": "12000",
			"QUEUE_IDLE_TIMEOUT_SECONDS":        "45",
			"QUEUE_ADMISSION_TTL_SECONDS":       "",
		})))
		if err != nil {
			t.Fatal(err)
		}

		wantPool := Pool{
			MaxConns:                 35,
			ConnectionTimeout:        8 * time.Second,
			StatementTimeout:         15 * time.Second,
			IdleInTransactionTimeout: 12 * time.Second,
		}
		if cfg.Pool != wantPool {
			t.Errorf("pool = %+v, want %+v", cfg.Pool, wantPool)
		}
		wantQueue := Queue{IdleTimeout: 45 * time.Second, AdmissionTTL: 600 * time.Second}
		if cfg.Queue != wantQueue {
			t.Errorf("queue = %+v, want %+v", cfg.Queue, wantQueue)
		}
	})
}

func TestLoadDatabase(t *testing.T) {
	t.Run("lets database-only tools run without JWT_SECRET", func(t *testing.T) {
		db, err := LoadDatabase(lookupFrom(map[string]string{
			"DATABASE_URL": fictionalDatabaseURL,
			"DB_POOL_MAX":  "35",
		}))
		if err != nil {
			t.Fatal(err)
		}
		if db.DatabaseURL != fictionalDatabaseURL || db.Pool.MaxConns != 35 {
			t.Errorf("database config = %+v", db)
		}
	})

	t.Run("checks the pool settings like the server does", func(t *testing.T) {
		_, err := LoadDatabase(lookupFrom(map[string]string{
			"DATABASE_URL": fictionalDatabaseURL,
			"DB_POOL_MAX":  "0",
		}))

		if got := errorFields(t, err); !reflect.DeepEqual(got, []string{"DB_POOL_MAX"}) {
			t.Errorf("fields = %v", got)
		}
	})
}

func TestParsePort(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		want    int
		wantErr bool
	}{
		{"defaults to 3000", map[string]string{}, 3000, false},
		{"reads PORT", map[string]string{"PORT": "8080"}, 8080, false},
		{"refuses a PORT out of range", map[string]string{"PORT": "70000"}, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParsePort(lookupFrom(tt.env))

			if (err != nil) != tt.wantErr || got != tt.want {
				t.Errorf("ParsePort() = %d, %v; want %d, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestValidAppDBPassword(t *testing.T) {
	tests := []struct {
		password string
		want     bool
	}{
		{strings.Repeat("0a", 16), true},
		{strings.Repeat("0a", 32), true},
		{strings.Repeat("0a", 15), false},
		{strings.Repeat("0A", 16), false},
		{"Not-Hex@and:short", false},
	}
	for _, tt := range tests {
		if got := ValidAppDBPassword(tt.password); got != tt.want {
			t.Errorf("ValidAppDBPassword(%q) = %v, want %v", tt.password, got, tt.want)
		}
	}
}

func TestJSNumber(t *testing.T) {
	tests := []struct {
		in   string
		want float64
	}{
		{"", 0},
		{" \t", 0},
		{"0x1F", 31},
		{"0o17", 15},
		{"0B101", 5},
		{"0x1fffffffffffff", 1<<53 - 1},
		{"1e400", math.Inf(1)},
		{"-1e400", math.Inf(-1)},
		{"-Infinity", math.Inf(-1)},
		{"+Infinity", math.Inf(1)},
		{"1e-400", 0},
		{"\u2028 12.5e1 \uFEFF", 125},
	}
	for _, tt := range tests {
		if got := jsNumber(tt.in); got != tt.want {
			t.Errorf("jsNumber(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
	for _, in := range []string{"0x", "1_000", "infinity", "inf", "NaN", "0x1p3", "- 1"} {
		if got := jsNumber(in); !math.IsNaN(got) {
			t.Errorf("jsNumber(%q) = %v, want NaN", in, got)
		}
	}
}

// nodeVectors is what the Node api's loadConfig and loadMigrateConfig returned for each
// environment (testdata/node-vectors.json, see its _comment).
type nodeVectors struct {
	Base   map[string]string `json:"base"`
	Config []struct {
		Env    map[string]string `json:"env"`
		Unset  []string          `json:"unset"`
		Error  string            `json:"error"`
		Config *struct {
			DBPoolMax                int    `json:"DB_POOL_MAX"`
			DBConnectionTimeoutMS    int64  `json:"DB_CONNECTION_TIMEOUT_MS"`
			DBStatementTimeoutMS     int64  `json:"DB_STATEMENT_TIMEOUT_MS"`
			QueueIdleTimeoutSeconds  int64  `json:"QUEUE_IDLE_TIMEOUT_SECONDS"`
			QueueAdmissionTTLSeconds int64  `json:"QUEUE_ADMISSION_TTL_SECONDS"`
			Port                     int    `json:"PORT"`
			AppEnv                   string `json:"APP_ENV"`
			TrustProxy               bool   `json:"TRUST_PROXY"`
		} `json:"config"`
	} `json:"config"`
	Migrate []struct {
		Env           map[string]string `json:"env"`
		Error         string            `json:"error"`
		AppDBPassword string            `json:"appDbPassword"`
	} `json:"migrate"`
}

const nodeErrorPrefix = "Invalid environment variables: "

func loadNodeVectors(t *testing.T) nodeVectors {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "node-vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v nodeVectors
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func nodeFields(t *testing.T, message string) []string {
	t.Helper()
	if !strings.HasPrefix(message, nodeErrorPrefix) {
		t.Fatalf("unexpected Node error %q", message)
	}
	return strings.Split(strings.TrimPrefix(message, nodeErrorPrefix), ", ")
}

func TestLoadMatchesNode(t *testing.T) {
	vectors := loadNodeVectors(t)

	for _, tc := range vectors.Config {
		name, err := json.Marshal(tc.Env)
		if err != nil {
			t.Fatal(err)
		}
		t.Run(string(name), func(t *testing.T) {
			env := map[string]string{}
			for k, v := range vectors.Base {
				env[k] = v
			}
			for _, k := range tc.Unset {
				delete(env, k)
			}
			for k, v := range tc.Env {
				env[k] = v
			}

			cfg, err := Load(lookupFrom(env))

			if tc.Error != "" {
				if got, want := errorFields(t, err), nodeFields(t, tc.Error); !reflect.DeepEqual(got, want) {
					t.Errorf("fields = %v, Node reported %v", got, want)
				}
				return
			}
			if err != nil {
				t.Fatalf("Node accepted it, Go refused: %v", err)
			}
			want := tc.Config
			got := []int64{
				int64(cfg.Pool.MaxConns), cfg.Pool.ConnectionTimeout.Milliseconds(),
				cfg.Pool.StatementTimeout.Milliseconds(), int64(cfg.Queue.IdleTimeout.Seconds()),
				int64(cfg.Queue.AdmissionTTL.Seconds()), int64(cfg.Port),
			}
			wantValues := []int64{
				int64(want.DBPoolMax), want.DBConnectionTimeoutMS, want.DBStatementTimeoutMS,
				want.QueueIdleTimeoutSeconds, want.QueueAdmissionTTLSeconds, int64(want.Port),
			}
			if !reflect.DeepEqual(got, wantValues) {
				t.Errorf("values = %v, Node read %v", got, wantValues)
			}
			if string(cfg.Env) != want.AppEnv || cfg.TrustProxy != want.TrustProxy {
				t.Errorf("env %q trust proxy %v, Node read %q %v",
					cfg.Env, cfg.TrustProxy, want.AppEnv, want.TrustProxy)
			}
		})
	}
}

func TestLoadMigrateMatchesNode(t *testing.T) {
	for _, tc := range loadNodeVectors(t).Migrate {
		t.Run(tc.Env["APP_DB_PASSWORD"], func(t *testing.T) {
			m, err := LoadMigrate(lookupFrom(tc.Env))

			if tc.Error != "" {
				if got, want := errorFields(t, err), nodeFields(t, tc.Error); !reflect.DeepEqual(got, want) {
					t.Errorf("fields = %v, Node reported %v", got, want)
				}
				return
			}
			if err != nil {
				t.Fatalf("Node accepted it, Go refused: %v", err)
			}
			if m.AppDBPassword != tc.AppDBPassword || m.DatabaseURL != tc.Env["DATABASE_URL"] {
				t.Errorf("migrate config = %+v", m)
			}
		})
	}
}
