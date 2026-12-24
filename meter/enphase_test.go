package meter

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/db"
	"github.com/evcc-io/evcc/db/settings"
	"github.com/stretchr/testify/require"
)

const enphaseTestKey = batteryOverridePrefix + "123456789012"

// enphaseGateway simulates the local scheduler of an IQ gateway
type enphaseGateway struct {
	*httptest.Server
	mu     sync.Mutex
	status int  // response status of the scheduler, 0 is ok
	stuck  *int // mode reported regardless of the command
	modes  []int
}

func newEnphaseGateway(t *testing.T) *enphaseGateway {
	gw := new(enphaseGateway)
	gw.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/info" {
			fmt.Fprint(w, `<?xml version='1.0' encoding='UTF-8'?><envoy_info><time>1</time><device><sn>123456789012</sn><pn>800-1</pn></device></envoy_info>`)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/ivp/sc/sched" {
			http.NotFound(w, r)
			return
		}

		var cmd struct {
			Mode int `json:"acb_debug_mode"`
		}
		if err := json.NewDecoder(r.Body).Decode(&cmd); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		gw.mu.Lock()
		defer gw.mu.Unlock()
		gw.modes = append(gw.modes, cmd.Mode)
		if gw.status != 0 {
			http.Error(w, "failed", gw.status)
			return
		}
		if gw.stuck != nil {
			cmd.Mode = *gw.stuck
		}
		_ = json.NewEncoder(w).Encode(cmd)
	}))
	t.Cleanup(gw.Close)
	return gw
}

func (gw *enphaseGateway) respond(status int, stuck *int) {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	gw.status, gw.stuck = status, stuck
}

// commands returns the modes received since the last call
func (gw *enphaseGateway) commands() []int {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	res := gw.modes
	gw.modes = nil
	return res
}

func (gw *enphaseGateway) meter(t *testing.T, other map[string]any) api.Meter {
	config := map[string]any{
		"template": "enphase", "usage": "battery", "host": strings.TrimPrefix(gw.URL, "http://"),
		"schema": "http", "battery_type": "iq", "batterycontrol": true,
	}
	maps.Copy(config, other)
	m, err := NewFromTemplateConfig(t.Context(), config)
	require.NoError(t, err)
	return m
}

func enphaseTestDB(t *testing.T) string {
	dsn := filepath.Join(t.TempDir(), "evcc.db")
	require.NoError(t, db.NewInstance("sqlite", dsn))
	t.Cleanup(func() {
		require.NoError(t, settings.Delete(enphaseTestKey))
		require.NoError(t, db.Close())
		db.Instance = nil
	})
	return dsn
}

func reopenDB(t *testing.T, dsn string) {
	require.NoError(t, db.Close())
	require.NoError(t, db.NewInstance("sqlite", dsn))
}

func setMode(t *testing.T, m api.Meter, mode api.BatteryMode) error {
	ctrl, ok := api.Cap[api.BatteryController](m)
	require.True(t, ok)
	return ctrl.SetBatteryMode(mode)
}

func restoreMode(t *testing.T, m api.Meter) error {
	restorer, ok := api.Cap[api.BatteryModeRestorer](m)
	require.True(t, ok)
	return restorer.RestoreBatteryMode()
}

func TestEnphaseOverrideRecovery(t *testing.T) {
	gw := newEnphaseGateway(t)
	dsn := enphaseTestDB(t)

	m := gw.meter(t, nil)
	require.NoError(t, restoreMode(t, m))
	require.Empty(t, gw.commands())

	// without a stored marker nothing is sent
	require.NoError(t, db.Instance.Exec(`CREATE TRIGGER fail_marker BEFORE INSERT ON settings
		BEGIN SELECT RAISE(ABORT, 'marker write failed'); END`).Error)
	require.ErrorContains(t, setMode(t, m, api.BatteryCharge), "marker write failed")
	require.NoError(t, db.Instance.Exec("DROP TRIGGER fail_marker").Error)
	require.NoError(t, restoreMode(t, m))
	require.Empty(t, gw.commands())

	// A lost acknowledgement must leave enough information to release the override.
	gw.respond(http.StatusServiceUnavailable, nil)
	require.Error(t, setMode(t, m, api.BatteryDischarge))
	require.Equal(t, []int{3}, gw.commands())

	reopenDB(t, dsn)
	m = gw.meter(t, nil)
	require.Error(t, restoreMode(t, m))
	require.Equal(t, []int{-1}, gw.commands())
	gw.respond(0, nil)
	require.NoError(t, restoreMode(t, m))
	require.Equal(t, []int{-1}, gw.commands())
	require.NoError(t, restoreMode(t, m))
	require.Empty(t, gw.commands())

	require.ErrorContains(t, func() error {
		_, err := NewFromTemplateConfig(t.Context(), map[string]any{
			"template": "enphase", "usage": "battery", "host": "localhost", "battery_type": "ac", "batterycontrol": true,
		})
		return err
	}(), "batterycontrol requires battery_type: iq")

	require.NoError(t, db.Close())
	require.NoError(t, db.NewInstance("sqlite", ":memory:"))
	require.ErrorContains(t, setMode(t, m, api.BatteryDischarge), "file-backed")
	require.Empty(t, gw.commands())
}

// TestEnphaseOverrideRecoveryConfigChange guards that the override is found again after a configuration change
func TestEnphaseOverrideRecoveryConfigChange(t *testing.T) {
	for name, other := range map[string]map[string]any{
		"control disabled": {"batterycontrol": false},
		"battery type":     {"batterycontrol": false, "battery_type": "ac"},
		"host":             {"host": "localhost"},
	} {
		t.Run(name, func(t *testing.T) {
			gw := newEnphaseGateway(t)
			dsn := enphaseTestDB(t)

			if host, ok := other["host"]; ok {
				_, port, _ := strings.Cut(strings.TrimPrefix(gw.URL, "http://"), ":")
				other["host"] = fmt.Sprintf("%s:%s", host, port)
			}

			require.NoError(t, setMode(t, gw.meter(t, nil), api.BatteryCharge))
			require.Equal(t, []int{2}, gw.commands())
			reopenDB(t, dsn)

			m := gw.meter(t, other)
			require.Equal(t, other["batterycontrol"] == nil, api.HasCap[api.BatteryController](m))
			require.NoError(t, restoreMode(t, m))
			require.Equal(t, []int{-1}, gw.commands())
			require.NoError(t, restoreMode(t, m))
			require.Empty(t, gw.commands())
		})
	}
}

func TestEnphaseRefusedCommand(t *testing.T) {
	gw := newEnphaseGateway(t)
	enphaseTestDB(t)
	m := gw.meter(t, nil)

	gw.respond(http.StatusUnauthorized, nil)
	require.Error(t, setMode(t, m, api.BatteryCharge))
	require.Equal(t, []int{2}, gw.commands())
	require.NoError(t, restoreMode(t, m))
	require.Empty(t, gw.commands(), "nothing to release")

	// an override that was set before must still be released
	gw.respond(0, nil)
	require.NoError(t, setMode(t, m, api.BatteryCharge))
	gw.respond(http.StatusUnauthorized, nil)
	require.Error(t, setMode(t, m, api.BatteryHoldDischarge))
	gw.respond(0, nil)
	gw.commands()
	require.NoError(t, restoreMode(t, m))
	require.Equal(t, []int{-1}, gw.commands())
}

func TestEnphaseUnconfirmedCommand(t *testing.T) {
	gw := newEnphaseGateway(t)
	enphaseTestDB(t)
	m := gw.meter(t, nil)

	gw.respond(0, new(-1))
	require.ErrorContains(t, setMode(t, m, api.BatteryCharge), "not confirmed")

	gw.respond(0, new(2))
	require.ErrorContains(t, setMode(t, m, api.BatteryNormal), "not confirmed")
	gw.commands()

	gw.respond(0, nil)
	require.NoError(t, restoreMode(t, m), "release is repeated")
	require.Equal(t, []int{-1}, gw.commands())
}

// TestEnphaseGatewayRestart guards that an override dropped by the gateway is set again until it is released
func TestEnphaseGatewayRestart(t *testing.T) {
	gw := newEnphaseGateway(t)
	enphaseTestDB(t)
	m := gw.meter(t, map[string]any{"watchdog": "20ms"})

	require.NoError(t, setMode(t, m, api.BatteryHoldDischarge))
	require.Eventually(t, func() bool {
		gw.mu.Lock()
		defer gw.mu.Unlock()
		return len(gw.modes) > 2
	}, 5*time.Second, 5*time.Millisecond)

	require.NoError(t, setMode(t, m, api.BatteryNormal))
	modes := gw.commands()
	require.Equal(t, -1, modes[len(modes)-1])
	require.Never(t, func() bool { return len(gw.commands()) > 0 }, 100*time.Millisecond, 10*time.Millisecond)
}
