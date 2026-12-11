package app

import (
	"testing"

	"neuroarb/internal/txgate"
)

func TestPauseAndResumeDriveGate(t *testing.T) {
	if err := txgate.Init("auto", ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(txgate.Shutdown)

	a := &App{}
	a.Pause()
	if txgate.Check() == nil || !a.IsPaused() {
		t.Fatal("pause left the gate open")
	}
	a.Resume()
	if err := txgate.Check(); err != nil || a.IsPaused() {
		t.Fatalf("resume: %v", err)
	}
	txgate.EmergencyStop()
	if !a.IsPaused() {
		t.Fatal("emergency stop not reported")
	}
}
