package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"neuroarb/internal/api/handlers"
	"neuroarb/internal/txgate"
)

func invoke(h gin.HandlerFunc) int {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	h(c)
	return rec.Code
}

func TestEmergencyStopClosesGateAndRestartKeepsIt(t *testing.T) {
	if err := txgate.Init("auto", ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(txgate.Shutdown)

	app := &mockApplication{}
	control := handlers.NewControlHandler(app, nil, nil, nil)

	// The handler reports pending trades and needs an executor; the stop must
	// already be in force even if the rest of the handler fails.
	func() {
		defer func() { _ = recover() }()
		invoke(control.EmergencyStop)
	}()
	if err := txgate.Check(); !errors.Is(err, txgate.ErrClosed) {
		t.Fatalf("emergency stop left the gate open: %v", err)
	}

	if code := invoke(control.Restart); code != http.StatusOK {
		t.Fatalf("restart: %d", code)
	}
	if txgate.Check() == nil {
		t.Fatal("restart lifted the emergency stop")
	}
}

func TestSettingsModeDrivesGate(t *testing.T) {
	db := newTestDB(t)
	s := newAPI(t, db, &mockApplication{})
	_, owner := register(s, "owner@example.test")
	if err := txgate.Init("dry_run", ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(txgate.Shutdown)

	put := func(path string, body any) {
		t.Helper()
		if code, out := call(s, "PUT", path, owner, body); code != http.StatusOK {
			t.Fatalf("PUT %s: %d %s", path, code, out)
		}
	}

	// Saving other settings must not open a closed gate.
	put("/api/v1/settings/trading", map[string]any{"minProfitUsd": "3"})
	put("/api/v1/settings", map[string]any{"trading": map[string]any{"minProfitUsd": "4"}})
	if txgate.Mode() != "dry_run" {
		t.Fatalf("mode = %q after saving unrelated settings", txgate.Mode())
	}
	_, out := call(s, "GET", "/api/v1/settings", owner, nil)
	if !strings.Contains(out, `"mode":"dry_run"`) {
		t.Errorf("settings do not report the enforced mode: %s", out)
	}

	for _, path := range []string{"/api/v1/settings", "/api/v1/settings/trading"} {
		body := func(mode string) any {
			if path == "/api/v1/settings" {
				return map[string]any{"trading": map[string]any{"mode": mode}}
			}
			return map[string]any{"mode": mode}
		}
		put(path, body("auto"))
		if err := txgate.Check(); err != nil {
			t.Fatalf("%s auto: %v", path, err)
		}
		put(path, body("dry_run"))
		if txgate.Check() == nil {
			t.Fatalf("%s dry_run left the gate open", path)
		}
	}
}
