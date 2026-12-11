package api

import (
	"bytes"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	_ "github.com/lib/pq"

	"neuroarb/internal/api/auth"
	"neuroarb/internal/api/handlers"
	"neuroarb/internal/api/middleware"
	"neuroarb/internal/config"
	"neuroarb/internal/storage/postgres"
)

// These tests need a disposable PostgreSQL server reachable without a password:
// NEUROARB_TEST_PG_HOST (host or socket directory), NEUROARB_TEST_PG_PORT and
// NEUROARB_TEST_PG_USER.

type testDB struct {
	cfg config.PostgresConfig
	raw *sql.DB
}

func newTestDB(t *testing.T) testDB {
	t.Helper()
	host := os.Getenv("NEUROARB_TEST_PG_HOST")
	if host == "" {
		t.Skip("NEUROARB_TEST_PG_HOST not set")
	}
	// An empty password would swallow the next field of the connection string.
	t.Setenv("NEUROARB_TEST_PG_PASSWORD", "unused")
	port, _ := strconv.Atoi(os.Getenv("NEUROARB_TEST_PG_PORT"))
	user := os.Getenv("NEUROARB_TEST_PG_USER")
	dsn := func(db string) string {
		return fmt.Sprintf("host=%s port=%d user=%s dbname=%s sslmode=disable", host, port, user, db)
	}
	admin, err := sql.Open("postgres", dsn("postgres"))
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("neuroarb_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("postgres", dsn(name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		raw.Close()
		_, _ = admin.Exec("DROP DATABASE " + name + " WITH (FORCE)")
		admin.Close()
	})
	return testDB{
		cfg: config.PostgresConfig{Host: host, Port: port, User: user, Database: name, SSLMode: "disable", PasswordEnv: "NEUROARB_TEST_PG_PASSWORD", MaxOpenConns: 20, MaxIdleConns: 5},
		raw: raw,
	}
}

// newAPI builds the real router, as the application does, on the given database.
func newAPI(t *testing.T, db testDB, application *mockApplication) *Server {
	t.Helper()
	pg, err := postgres.NewClient(&db.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Close() })

	cfg := &config.Config{}
	cfg.API.RateLimit = 100000
	server := NewServer(cfg, application, nil, nil, nil, nil)
	jwtService := auth.NewJWTService(cfg.GetJWTSecret())
	server.SetJWTService(jwtService)
	server.SetupExtendedRoutes(
		handlers.NewAuthHandler(pg, cfg),
		handlers.NewTradesHandler(nil),
		handlers.NewSettingsHandler(pg),
		handlers.NewAnalyticsHandler(nil),
		handlers.NewBalancesHandler(nil, nil),
		handlers.NewControlHandler(application, nil, nil, nil),
		handlers.NewWalletsHandler(pg, nil, cfg),
		middleware.JWTMiddleware(jwtService),
	)
	return server
}

func call(s *Server, method, path, token string, body any) (int, string) {
	var payload bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&payload).Encode(body)
	}
	req := httptest.NewRequest(method, path, &payload)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func register(s *Server, email string) (int, string) {
	code, body := call(s, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
		"email": email, "password": "test-password-1", "confirmPassword": "test-password-1",
	})
	var out struct {
		Token string `json:"token"`
		Data  struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(body), &out)
	return code, out.Token + out.Data.Token
}

func throwawayKey(t *testing.T) (privateHex, address string) {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(crypto.FromECDSA(key)), crypto.PubkeyToAddress(key.PublicKey).Hex()
}

func storedKeys(t *testing.T, db testDB) map[string]string {
	t.Helper()
	rows, err := db.raw.Query("SELECT chain, encrypted_key FROM wallets")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var chain, key string
		if err := rows.Scan(&chain, &key); err != nil {
			t.Fatal(err)
		}
		out[chain] = key
	}
	return out
}

func TestOnlyFirstAccountCanRegister(t *testing.T) {
	db := newTestDB(t)
	t.Setenv("NEUROARB_ALLOW_REGISTRATION", "")
	s := newAPI(t, db, &mockApplication{})

	if code, _ := register(s, "owner@example.test"); code != http.StatusCreated {
		t.Fatalf("first account: %d", code)
	}
	if code, _ := register(s, "second@example.test"); code != http.StatusForbidden {
		t.Fatalf("second account: %d", code)
	}
}

func TestConcurrentRegistrationCreatesOneAccount(t *testing.T) {
	db := newTestDB(t)
	t.Setenv("NEUROARB_ALLOW_REGISTRATION", "")
	// Two servers stand for two processes sharing the database.
	servers := []*Server{newAPI(t, db, &mockApplication{}), newAPI(t, db, &mockApplication{})}

	const attempts = 20
	var wg sync.WaitGroup
	codes := make([]int, attempts)
	start := make(chan struct{})
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			codes[i], _ = register(servers[i%2], fmt.Sprintf("user%d@example.test", i))
		}()
	}
	close(start)
	wg.Wait()

	var accounts int
	if err := db.raw.QueryRow("SELECT COUNT(*) FROM auth_users").Scan(&accounts); err != nil {
		t.Fatal(err)
	}
	if accounts != 1 {
		t.Fatalf("%d accounts created, responses %v", accounts, codes)
	}
}

func TestOnlyOwnerReachesWalletsAndTradingSwitches(t *testing.T) {
	db := newTestDB(t)
	t.Setenv("NEUROARB_ALLOW_REGISTRATION", "true")
	t.Setenv("NEUROARB_ENCRYPTION_KEY", "test-passphrase")
	app := &mockApplication{}
	s := newAPI(t, db, app)
	_, owner := register(s, "owner@example.test")
	code, other := register(s, "other@example.test")
	if code != http.StatusCreated || owner == "" || other == "" {
		t.Fatalf("registration with the switch on: %d", code)
	}

	routes := []struct{ method, path string }{
		{"GET", "/api/v1/wallets"},
		{"GET", "/api/v1/wallets/bsc"},
		{"GET", "/api/v1/wallets/bsc/deposit"},
		{"GET", "/api/v1/wallets/withdrawals"},
		{"POST", "/api/v1/wallets/create"},
		{"POST", "/api/v1/wallets/import"},
		{"POST", "/api/v1/wallets/withdraw"},
		{"PUT", "/api/v1/settings"},
		{"PUT", "/api/v1/settings/trading"},
		{"POST", "/api/v1/control/resume"},
		{"POST", "/api/v1/control/restart"},
		{"POST", "/api/v1/trading/resume"},
		{"POST", "/api/v1/trading/enable"},
	}
	for _, r := range routes {
		if code, _ := call(s, r.method, r.path, other, map[string]string{}); code != http.StatusForbidden {
			t.Errorf("%s %s as non-owner: %d", r.method, r.path, code)
		}
	}
	if code, _ := call(s, "GET", "/api/v1/wallets", owner, nil); code != http.StatusOK {
		t.Errorf("owner wallets: %d", code)
	}
	if code, _ := call(s, "POST", "/api/v1/control/pause", other, nil); code != http.StatusOK {
		t.Errorf("stopping must stay open to any account: %d", code)
	}
}

func TestOldestExistingAccountBecomesOwner(t *testing.T) {
	db := newTestDB(t)
	for _, q := range []string{
		`CREATE TABLE auth_users (id VARCHAR(100) PRIMARY KEY, email VARCHAR(255) UNIQUE NOT NULL, password TEXT NOT NULL, created_at TIMESTAMP, updated_at TIMESTAMP)`,
		`INSERT INTO auth_users VALUES ('late', 'late@example.test', 'x', '2026-02-01', '2026-02-01')`,
		`INSERT INTO auth_users VALUES ('early', 'early@example.test', 'x', '2026-01-01', '2026-01-01')`,
	} {
		if _, err := db.raw.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	newAPI(t, db, &mockApplication{})
	newAPI(t, db, &mockApplication{})

	var owners string
	if err := db.raw.QueryRow(`SELECT string_agg(id, ',') FROM auth_users WHERE is_owner`).Scan(&owners); err != nil {
		t.Fatal(err)
	}
	if owners != "early" {
		t.Fatalf("owners = %q", owners)
	}
}

func TestNoResponseContainsPrivateKeys(t *testing.T) {
	db := newTestDB(t)
	t.Setenv("NEUROARB_ENCRYPTION_KEY", "test-passphrase")
	s := newAPI(t, db, &mockApplication{})
	_, owner := register(s, "owner@example.test")

	imported, _ := throwawayKey(t)
	responses := map[string]string{}
	record := func(method, path string, body any) {
		code, out := call(s, method, path, owner, body)
		if code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, code, out)
		}
		responses[method+" "+path] = out
	}
	record("POST", "/api/v1/wallets/create", map[string]string{"chain": "bsc"})
	record("POST", "/api/v1/wallets/import", map[string]string{"chain": "base", "privateKey": "0x" + imported})
	record("GET", "/api/v1/wallets", nil)
	record("GET", "/api/v1/wallets/bsc", nil)
	record("GET", "/api/v1/wallets/base/deposit", nil)

	secrets := []string{imported}
	for chain, stored := range storedKeys(t, db) {
		if !strings.HasPrefix(stored, "enc:v1:") || strings.Contains(stored, imported) {
			t.Errorf("%s key stored unencrypted", chain)
		}
		secrets = append(secrets, stored)
	}
	for route, body := range responses {
		lower := strings.ToLower(body)
		if strings.Contains(lower, "privatekey") || strings.Contains(lower, "private_key") || strings.Contains(lower, "mnemonic") {
			t.Errorf("%s exposes a key field: %s", route, body)
		}
		for _, secret := range secrets {
			if strings.Contains(body, secret) {
				t.Errorf("%s contains a key", route)
			}
		}
	}
}

func TestKeysNotStoredWithoutEncryptionKey(t *testing.T) {
	db := newTestDB(t)
	t.Setenv("NEUROARB_ENCRYPTION_KEY", "")
	s := newAPI(t, db, &mockApplication{})
	_, owner := register(s, "owner@example.test")
	imported, _ := throwawayKey(t)

	for path, body := range map[string]any{
		"/api/v1/wallets/create": map[string]string{"chain": "bsc"},
		"/api/v1/wallets/import": map[string]string{"chain": "base", "privateKey": imported},
	} {
		if code, out := call(s, "POST", path, owner, body); code != http.StatusServiceUnavailable {
			t.Errorf("%s: %d %s", path, code, out)
		}
	}
	if n := len(storedKeys(t, db)); n != 0 {
		t.Fatalf("%d keys stored", n)
	}
}

func TestPlaintextRowsAreEncryptedOnce(t *testing.T) {
	db := newTestDB(t)
	// First start without a passphrase creates the schema.
	t.Setenv("NEUROARB_ENCRYPTION_KEY", "")
	newAPI(t, db, &mockApplication{})
	key, address := throwawayKey(t)
	if _, err := db.raw.Exec(`INSERT INTO wallets (chain, address, encrypted_key) VALUES ('bsc', $1, $2)`, address, key); err != nil {
		t.Fatal(err)
	}

	s := newAPI(t, db, &mockApplication{})
	if storedKeys(t, db)["bsc"] != key {
		t.Fatal("row changed without a passphrase")
	}
	_, owner := register(s, "owner@example.test")
	if _, out := call(s, "GET", "/api/v1/wallets", owner, nil); strings.Contains(out, key) {
		t.Fatal("plaintext row served")
	}

	t.Setenv("NEUROARB_ENCRYPTION_KEY", "test-passphrase")
	newAPI(t, db, &mockApplication{})
	sealed := storedKeys(t, db)["bsc"]
	if !strings.HasPrefix(sealed, "enc:v1:") || strings.Contains(sealed, key) {
		t.Fatalf("row not encrypted: %q", sealed)
	}
	newAPI(t, db, &mockApplication{})
	if storedKeys(t, db)["bsc"] != sealed {
		t.Fatal("encrypted row rewritten")
	}

	t.Setenv("NEUROARB_ENCRYPTION_KEY", "another-passphrase")
	newAPI(t, db, &mockApplication{})
	if storedKeys(t, db)["bsc"] != sealed {
		t.Fatal("wrong passphrase modified the row")
	}
}
