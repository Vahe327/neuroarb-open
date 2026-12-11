package txgate

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func published(t *testing.T, path string) bool {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f := strings.Fields(string(raw))
	if len(f) == 1 && f[0] == "deny" {
		return false
	}
	if len(f) != 2 || f[0] != "allow" {
		t.Fatalf("unexpected gate file %q", raw)
	}
	expiry, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Until(time.Unix(expiry, 0)); d <= 0 || d > publishTTL+time.Second {
		t.Fatalf("expiry %v from now", d)
	}
	return true
}

func wantOpen(t *testing.T, path string, open bool) {
	t.Helper()
	err := Check()
	if open != (err == nil) {
		t.Fatalf("open=%v, Check()=%v", open, err)
	}
	if err != nil && !errors.Is(err, ErrClosed) {
		t.Fatalf("error does not wrap ErrClosed: %v", err)
	}
	if path != "" && published(t, path) != open {
		t.Fatalf("published state differs from open=%v", open)
	}
}

func initGate(t *testing.T, mode, path string) {
	t.Helper()
	if err := Init(mode, path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(Shutdown)
}

func TestClosedUntilInit(t *testing.T) {
	Shutdown()
	wantOpen(t, "", false)
	Resume()
	SetMode(ModeAuto)
	wantOpen(t, "", false)
}

func TestOnlyAutoModeOpens(t *testing.T) {
	for _, mode := range []string{"", "dry_run", "alert", "Auto", "auto "} {
		initGate(t, mode, "")
		wantOpen(t, "", false)
	}
	initGate(t, ModeAuto, "")
	wantOpen(t, "", true)
}

func TestStopsArePublishedAndSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gate")
	initGate(t, ModeAuto, path)
	wantOpen(t, path, true)

	for name, stop := range map[string]func(){
		"pause": Pause, "emergency": EmergencyStop, "dry_run": func() { SetMode("dry_run") },
	} {
		stop()
		wantOpen(t, path, false)
		Shutdown()
		if published(t, path) {
			t.Fatal("shutdown left the file open")
		}
		initGate(t, ModeAuto, path)
		if Check() == nil {
			t.Fatalf("%s was forgotten across a restart", name)
		}
		Resume()
		SetMode(ModeAuto)
		wantOpen(t, path, true)
	}
}

func TestRuntimeAutoDoesNotSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gate")
	initGate(t, "dry_run", path)
	SetMode(ModeAuto)
	wantOpen(t, path, true)
	initGate(t, "dry_run", path)
	wantOpen(t, path, false)
}

func TestResumeKeepsModeAndRestrictNeverOpens(t *testing.T) {
	initGate(t, "alert", "")
	Pause()
	Resume()
	wantOpen(t, "", false)
	Restrict(ModeAuto)
	wantOpen(t, "", false)
	initGate(t, ModeAuto, "")
	Restrict("dry_run")
	wantOpen(t, "", false)
}

func TestHoldKeepsStops(t *testing.T) {
	initGate(t, ModeAuto, "")
	release := Hold()
	wantOpen(t, "", false)
	EmergencyStop()
	release()
	release()
	wantOpen(t, "", false)
	Resume()
	wantOpen(t, "", true)
}

func TestUnreadableStateStaysStopped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gate")
	if err := os.WriteFile(path+stateSuffix, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Init(ModeAuto, path); err == nil {
		t.Fatal("expected an error")
	}
	t.Cleanup(Shutdown)
	wantOpen(t, path, false)
}

func TestHeartbeatRefreshesExpiry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gate")
	initGate(t, ModeAuto, path)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	time.Sleep(publishInterval + 500*time.Millisecond)
	wantOpen(t, path, true)
}
