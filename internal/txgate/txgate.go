// Package txgate is the single switch every transaction signature and broadcast
// must pass. It is closed until Init is called with trading mode "auto".
//
// When Init gets a path, the gate also publishes its state to that file for
// other processes (Rust bots, Python executors) and persists operator stops
// next to it.
package txgate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"neuroarb/pkg/logger"
)

const (
	// ModeAuto is the only trading mode in which the gate can be open.
	ModeAuto = "auto"

	// FileEnv overrides the location of the published gate file.
	FileEnv = "NEUROARB_TXGATE_FILE"

	stateSuffix = ".state"

	publishInterval = 2 * time.Second
	publishTTL      = 10 * time.Second
)

// ErrClosed is wrapped by every error returned while the gate is closed.
var ErrClosed = errors.New("transaction gate closed")

type persisted struct {
	Paused    bool   `json:"paused"`
	Emergency bool   `json:"emergency"`
	Mode      string `json:"mode,omitempty"` // non-auto mode chosen at runtime
}

var gate struct {
	mu          sync.RWMutex
	initialized bool
	mode        string
	override    string
	paused      bool
	emergency   bool
	holds       int
	epoch       uint64
	path        string
	stop        chan struct{}
}

// DefaultPath returns the gate file shared by all processes of one user.
func DefaultPath() string {
	if p := os.Getenv(FileEnv); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".neuroarb", "txgate")
}

// Init configures the gate from the configured trading mode. Stops persisted by
// an earlier run are restored. An empty path disables publishing and persistence.
func Init(mode, path string) error {
	gate.mu.Lock()
	defer gate.mu.Unlock()

	stopPublisherLocked()
	gate.initialized = true
	gate.mode = mode
	gate.override = ""
	gate.paused = false
	gate.emergency = false
	gate.holds = 0
	gate.path = path
	gate.epoch++

	if path == "" {
		return nil
	}

	var errs []error
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		errs = append(errs, err)
	}

	raw, err := os.ReadFile(path + stateSuffix)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		gate.emergency = true
		errs = append(errs, fmt.Errorf("read gate state, staying stopped: %w", err))
	default:
		var st persisted
		if err := json.Unmarshal(raw, &st); err != nil {
			gate.emergency = true
			errs = append(errs, fmt.Errorf("parse gate state, staying stopped: %w", err))
		} else {
			gate.paused, gate.emergency = st.Paused, st.Emergency
			if st.Mode != "" && st.Mode != ModeAuto {
				gate.override, gate.mode = st.Mode, st.Mode
			}
		}
	}

	if err := publishLocked(); err != nil {
		errs = append(errs, err)
	}
	gate.stop = make(chan struct{})
	go heartbeat(gate.stop)

	return errors.Join(errs...)
}

// Shutdown closes the gate until the next Init.
func Shutdown() {
	gate.mu.Lock()
	defer gate.mu.Unlock()

	stopPublisherLocked()
	gate.initialized = false
	gate.epoch++
	logPublishError(publishLocked())
	gate.path = ""
}

// Check returns nil only if transactions may be signed and sent now.
func Check() error {
	gate.mu.RLock()
	defer gate.mu.RUnlock()
	return checkLocked()
}

func checkLocked() error {
	var reason string
	switch {
	case !gate.initialized:
		reason = "not initialized"
	case gate.emergency:
		reason = "emergency stop"
	case gate.paused:
		reason = "operator stop"
	case gate.holds > 0:
		reason = "restart in progress"
	case gate.mode != ModeAuto:
		reason = fmt.Sprintf("trading mode is %q", gate.mode)
	default:
		return nil
	}
	return fmt.Errorf("%w: %s", ErrClosed, reason)
}

// Mode returns the effective trading mode.
func Mode() string {
	gate.mu.RLock()
	defer gate.mu.RUnlock()
	return gate.mode
}

// Stopped reports whether a pause or emergency stop is active.
func Stopped() bool {
	gate.mu.RLock()
	defer gate.mu.RUnlock()
	return gate.paused || gate.emergency
}

// Epoch changes every time the gate is closed, so cached nonces can be dropped.
func Epoch() uint64 {
	gate.mu.RLock()
	defer gate.mu.RUnlock()
	return gate.epoch
}

// SetMode applies a trading mode chosen by the operator at runtime. A non-auto
// choice survives a process restart.
func SetMode(mode string) {
	change(true, func() {
		gate.mode = mode
		if mode == ModeAuto {
			gate.override = ""
		} else {
			gate.override = mode
			gate.epoch++
		}
	})
}

// Restrict applies a reloaded configuration mode. It can close the gate but
// never open it.
func Restrict(mode string) {
	if mode == ModeAuto {
		return
	}
	change(false, func() {
		gate.mode = mode
		gate.epoch++
	})
}

// Pause closes the gate until Resume.
func Pause() {
	change(true, func() {
		gate.paused = true
		gate.epoch++
	})
}

// EmergencyStop closes the gate until Resume.
func EmergencyStop() {
	change(true, func() {
		gate.emergency = true
		gate.epoch++
	})
}

// Resume clears pause and emergency stop. It does not change the trading mode.
func Resume() {
	change(true, func() {
		gate.paused = false
		gate.emergency = false
	})
}

// Hold closes the gate until the returned function is called, without touching
// pause or emergency state.
func Hold() (release func()) {
	change(false, func() {
		gate.holds++
		gate.epoch++
	})
	var once sync.Once
	return func() {
		once.Do(func() {
			change(false, func() {
				if gate.holds > 0 {
					gate.holds--
				}
			})
		})
	}
}

// Transport refuses HTTP requests while the gate is closed. Clients that submit
// signed transactions to relays must use it.
func Transport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return transport{base}
}

type transport struct{ base http.RoundTripper }

func (t transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := Check(); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return t.base.RoundTrip(req)
}

func change(persist bool, apply func()) {
	gate.mu.Lock()
	defer gate.mu.Unlock()

	apply()
	if persist {
		if err := persistLocked(); err != nil {
			logger.Error("Transaction gate state not persisted; it will be lost on restart", logger.Err(err))
		}
	}
	logPublishError(publishLocked())
}

func persistLocked() error {
	if gate.path == "" {
		return nil
	}
	st := persisted{Paused: gate.paused, Emergency: gate.emergency, Mode: gate.override}
	if st == (persisted{}) {
		err := os.Remove(gate.path + stateSuffix)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return writeAtomic(gate.path+stateSuffix, raw)
}

// publishLocked writes "allow <unix expiry>" or "deny". Readers treat anything
// else, including a missing or expired file, as closed.
func publishLocked() error {
	if gate.path == "" {
		return nil
	}
	line := "deny\n"
	if checkLocked() == nil {
		line = fmt.Sprintf("allow %d\n", time.Now().Add(publishTTL).Unix())
	}
	if err := writeAtomic(gate.path, []byte(line)); err != nil {
		_ = os.Remove(gate.path)
		return fmt.Errorf("publish gate state: %w", err)
	}
	return nil
}

func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".txgate-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())

	_, werr := tmp.Write(data)
	if err := errors.Join(werr, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func heartbeat(stop <-chan struct{}) {
	ticker := time.NewTicker(publishInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			gate.mu.Lock()
			select {
			case <-stop:
			default:
				logPublishError(publishLocked())
			}
			gate.mu.Unlock()
		}
	}
}

func stopPublisherLocked() {
	if gate.stop != nil {
		close(gate.stop)
		gate.stop = nil
	}
}

func logPublishError(err error) {
	if err != nil {
		logger.Error("Transaction gate file not updated", logger.Err(err))
	}
}
