package meter

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/db"
	"github.com/stretchr/testify/require"
)

func TestEnphaseOverrideRecovery(t *testing.T) {
	var fail atomic.Bool
	commands := make(chan int, 8)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		commands <- cmd.Mode
		if fail.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}
	}))
	defer gateway.Close()

	dsn := filepath.Join(t.TempDir(), "evcc.db")
	require.NoError(t, db.NewInstance("sqlite", dsn))
	t.Cleanup(func() {
		require.NoError(t, db.Close())
		db.Instance = nil
	})
	config := map[string]any{
		"template": "enphase", "usage": "battery", "host": strings.TrimPrefix(gateway.URL, "http://"),
		"schema": "http", "battery_type": "iq", "batterycontrol": true,
	}
	newMeter := func() api.Meter {
		m, err := NewFromTemplateConfig(t.Context(), config)
		require.NoError(t, err)
		return m
	}

	m := newMeter()
	restore, ok := api.Cap[api.BatteryModeRestorer](m)
	require.True(t, ok)
	released, err := restore.RestoreBatteryMode()
	require.NoError(t, err)
	require.False(t, released)
	require.Empty(t, commands)

	ctrl, ok := api.Cap[api.BatteryController](m)
	require.True(t, ok)
	require.NoError(t, db.Instance.Exec(`CREATE TRIGGER fail_marker BEFORE INSERT ON settings
		BEGIN SELECT RAISE(ABORT, 'marker write failed'); END`).Error)
	require.ErrorContains(t, ctrl.SetBatteryMode(api.BatteryCharge), "marker write failed")
	require.NoError(t, db.Instance.Exec("DROP TRIGGER fail_marker").Error)
	released, err = restore.RestoreBatteryMode()
	require.NoError(t, err)
	require.False(t, released)
	require.Empty(t, commands)

	// A lost acknowledgement must leave enough information to release the override.
	fail.Store(true)
	require.Error(t, ctrl.SetBatteryMode(api.BatteryDischarge))
	require.Equal(t, 3, <-commands)

	require.NoError(t, db.Close())
	require.NoError(t, db.NewInstance("sqlite", dsn))
	restore, ok = api.Cap[api.BatteryModeRestorer](newMeter())
	require.True(t, ok)
	require.Empty(t, commands)
	released, err = restore.RestoreBatteryMode()
	require.Error(t, err)
	require.False(t, released)
	require.Equal(t, -1, <-commands)
	fail.Store(false)
	released, err = restore.RestoreBatteryMode()
	require.NoError(t, err)
	require.True(t, released)
	require.Equal(t, -1, <-commands)
	released, err = restore.RestoreBatteryMode()
	require.NoError(t, err)
	require.False(t, released)
	require.Empty(t, commands)

	require.NoError(t, ctrl.SetBatteryMode(api.BatteryCharge))
	require.Equal(t, 2, <-commands)
	require.NoError(t, db.Close())
	require.NoError(t, db.NewInstance("sqlite", dsn))
	config["batterycontrol"] = false
	disabled := newMeter()
	require.False(t, api.HasCap[api.BatteryController](disabled))
	restore, ok = api.Cap[api.BatteryModeRestorer](disabled)
	require.True(t, ok)
	require.Empty(t, commands)
	released, err = restore.RestoreBatteryMode()
	require.NoError(t, err)
	require.True(t, released)
	require.Equal(t, -1, <-commands)
	released, err = restore.RestoreBatteryMode()
	require.NoError(t, err)
	require.False(t, released)
	require.Empty(t, commands)

	config["batterycontrol"] = true
	config["battery_type"] = "ac"
	_, err = NewFromTemplateConfig(t.Context(), config)
	require.ErrorContains(t, err, "batterycontrol requires battery_type: iq")
	config["batterycontrol"] = false
	require.False(t, api.HasCap[api.BatteryController](newMeter()))

	require.NoError(t, db.Close())
	require.NoError(t, db.NewInstance("sqlite", ":memory:"))
	require.ErrorContains(t, ctrl.SetBatteryMode(api.BatteryDischarge), "file-backed")
	require.Empty(t, commands)
}
