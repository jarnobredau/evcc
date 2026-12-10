package server

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/site"
	"github.com/evcc-io/evcc/db"
	"github.com/evcc-io/evcc/util/config"
	"github.com/evcc-io/evcc/util/templates"
	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type deleteCircuitTestSite struct {
	site.API
	gridMeterRef string
}

func (s deleteCircuitTestSite) GetGridMeterRef() string {
	return s.gridMeterRef
}

func (s deleteCircuitTestSite) GetPVMeterRefs() []string               { return nil }
func (s deleteCircuitTestSite) GetBatteryMeterRefs() []string          { return nil }
func (s deleteCircuitTestSite) GetAuxMeterRefs() []string              { return nil }
func (s deleteCircuitTestSite) GetExtMeterRefs() []string              { return nil }
func (s deleteCircuitTestSite) GetConsumerMeterRefs() []string         { return nil }
func (s deleteCircuitTestSite) GetConsumerCircuits() map[string]string { return nil }

func TestDeleteCircuitMeter(t *testing.T) {
	tests := []struct {
		name         string
		gridMeterRef bool
		wantMeter    bool
	}{
		{
			name:      "dedicated meter",
			wantMeter: false,
		},
		{
			name:         "grid meter",
			gridMeterRef: true,
			wantMeter:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, db.NewInstance("sqlite", ":memory:"))
			config.Reset()

			meterConfig, err := config.AddConfig(templates.Meter, map[string]any{"type": "custom"})
			require.NoError(t, err)
			var meterInstance api.Meter
			require.NoError(t, config.Meters().Add(config.NewConfigurableDevice(&meterConfig, meterInstance)))

			circuitConfig, err := config.AddConfig(templates.Circuit, map[string]any{
				"meter": config.NameForID(meterConfig.ID),
			})
			require.NoError(t, err)
			var circuitInstance api.Circuit
			require.NoError(t, config.Circuits().Add(config.NewConfigurableDevice(&circuitConfig, circuitInstance)))

			gridMeterRef := ""
			if tt.gridMeterRef {
				gridMeterRef = config.NameForID(meterConfig.ID)
			}
			testSite := deleteCircuitTestSite{gridMeterRef: gridMeterRef}
			req := httptest.NewRequest(http.MethodDelete, "/", nil)
			req = mux.SetURLVars(req, map[string]string{"class": "circuit", "id": strconv.Itoa(circuitConfig.ID)})
			rec := httptest.NewRecorder()

			deleteDeviceHandler(testSite)(rec, req)

			assert.Equal(t, http.StatusOK, rec.Code)
			_, err = config.Circuits().ByName(config.NameForID(circuitConfig.ID))
			assert.Error(t, err)
			_, err = config.Meters().ByName(config.NameForID(meterConfig.ID))
			if tt.wantMeter {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

// a circuit tariff goes with the circuit unless something else still uses it
func TestDeleteCircuitTariff(t *testing.T) {
	require.NoError(t, db.NewInstance("sqlite", ":memory:"))
	config.Reset()

	addTariff := func() string {
		conf, err := config.AddConfig(templates.Tariff, map[string]any{"type": "fixed"})
		require.NoError(t, err)
		require.NoError(t, config.Tariffs().Add(config.NewConfigurableDevice[api.Tariff](&conf, nil)))
		return config.NameForID(conf.ID)
	}
	addCircuit := func(tariff string) int {
		conf, err := config.AddConfig(templates.Circuit, map[string]any{"tariff": tariff})
		require.NoError(t, err)
		require.NoError(t, config.Circuits().Add(config.NewConfigurableDevice[api.Circuit](&conf, nil)))
		return conf.ID
	}
	deleteCircuit := func(id int) {
		req := httptest.NewRequest(http.MethodDelete, "/", nil)
		req = mux.SetURLVars(req, map[string]string{"class": "circuit", "id": strconv.Itoa(id)})
		rec := httptest.NewRecorder()
		deleteDeviceHandler(deleteCircuitTestSite{})(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}

	own, shared := addTariff(), addTariff()
	heat := addCircuit(own)
	sauna := addCircuit(shared)
	addCircuit(shared)

	deleteCircuit(heat)
	_, err := config.Tariffs().ByName(own)
	assert.Error(t, err, "unused tariff deleted")

	deleteCircuit(sauna)
	_, err = config.Tariffs().ByName(shared)
	assert.NoError(t, err, "tariff of another circuit kept")
}

type consumerCircuitsTestSite struct {
	deleteCircuitTestSite
	circuits map[string]string
}

func (s *consumerCircuitsTestSite) GetConsumerCircuits() map[string]string {
	return maps.Clone(s.circuits)
}
func (s *consumerCircuitsTestSite) SetConsumerCircuits(c map[string]string) { s.circuits = c }

func TestCleanupConsumerCircuits(t *testing.T) {
	site := &consumerCircuitsTestSite{circuits: map[string]string{"db:1": "db:5", "db:2": "db:6", "db:3": "db:5"}}

	cleanupConsumerCircuits(site, "db:5")
	assert.Equal(t, map[string]string{"db:2": "db:6"}, site.circuits, "deleted circuit")

	cleanupConsumerCircuits(site, "db:2")
	assert.Empty(t, site.circuits, "deleted meter")
}

func TestDeviceConfigMapCustomYamlRedacted(t *testing.T) {
	const yamlStr = "type: template\ntemplate: foo\nmaxPower: 2760\npassword: secret123\n"

	dev := config.NewConfigurableDevice[api.Charger](&config.Config{
		ID:         1,
		Class:      templates.Charger,
		Properties: config.Properties{Type: "custom"},
		Data:       map[string]any{"yaml": yamlStr, "password": "secret123"},
	}, nil)

	for hidePrivate, want := range map[bool]string{false: "secret123", true: "*****"} {
		dc, err := deviceConfigMap(templates.Charger, dev, hidePrivate)
		require.NoError(t, err)

		conf := dc["config"].(map[string]any)
		assert.Contains(t, conf["yaml"], "password: "+want)
		assert.Contains(t, conf["yaml"], "maxPower: 2760")
		assert.Equal(t, want, conf["password"])
	}
}

// a device referencing other devices through template params owns them:
// they are deleted together with it, and deleting one of them clears the reference
func TestDeleteDeviceRefs(t *testing.T) {
	setup := func(t *testing.T) (relay, parent config.Config) {
		require.NoError(t, db.NewInstance("sqlite", ":memory:"))
		config.Reset()

		relay, err := config.AddConfig(templates.Charger, map[string]any{"template": "demo-switch"}, config.WithProperties(config.Properties{Type: "template"}))
		require.NoError(t, err)
		require.NoError(t, config.Chargers().Add(config.NewConfigurableDevice[api.Charger](&relay, nil)))

		parent, err = config.AddConfig(templates.Charger, map[string]any{
			"template": "sgready-relays",
			"boost":    config.NameForID(relay.ID),
		}, config.WithProperties(config.Properties{Type: "template"}))
		require.NoError(t, err)
		require.NoError(t, config.Chargers().Add(config.NewConfigurableDevice[api.Charger](&parent, nil)))

		return relay, parent
	}

	deleteCharger := func(t *testing.T, id int) {
		req := httptest.NewRequest(http.MethodDelete, "/", nil)
		req = mux.SetURLVars(req, map[string]string{"class": "charger", "id": strconv.Itoa(id)})
		rec := httptest.NewRecorder()
		deleteDeviceHandler(deleteCircuitTestSite{})(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}

	t.Run("parent delete cascades", func(t *testing.T) {
		relay, parent := setup(t)
		deleteCharger(t, parent.ID)

		_, err := config.Chargers().ByName(config.NameForID(parent.ID))
		assert.ErrorIs(t, err, config.ErrNotFound)
		_, err = config.Chargers().ByName(config.NameForID(relay.ID))
		assert.ErrorIs(t, err, config.ErrNotFound)
		_, err = config.ConfigByID(relay.ID)
		assert.Error(t, err, "relay row removed")
	})

	t.Run("sub-device delete clears reference", func(t *testing.T) {
		relay, parent := setup(t)
		deleteCharger(t, relay.ID)

		dev, err := config.Chargers().ByName(config.NameForID(parent.ID))
		require.NoError(t, err)
		assert.Nil(t, dev.Config().Property("boost"))

		stored, err := config.ConfigByID(parent.ID)
		require.NoError(t, err)
		assert.NotContains(t, stored.Data, "boost")
	})
}
