package server

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/site"
	"github.com/evcc-io/evcc/db"
	"github.com/evcc-io/evcc/util/auth"
	"github.com/evcc-io/evcc/util/config"
	"github.com/evcc-io/evcc/util/templates"
	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type deleteCircuitTestSite struct {
	site.API
	gridMeterRef string
	circuits     map[string]string
}

func (s deleteCircuitTestSite) GetGridMeterRef() string {
	return s.gridMeterRef
}

func (s deleteCircuitTestSite) GetPVMeterRefs() []string       { return nil }
func (s deleteCircuitTestSite) GetBatteryMeterRefs() []string  { return nil }
func (s deleteCircuitTestSite) GetAuxMeterRefs() []string      { return nil }
func (s deleteCircuitTestSite) GetExtMeterRefs() []string      { return nil }
func (s deleteCircuitTestSite) GetConsumerMeterRefs() []string { return nil }

func (s deleteCircuitTestSite) GetConsumerCircuits() map[string]string { return maps.Clone(s.circuits) }

func (s deleteCircuitTestSite) SetConsumerCircuits(c map[string]string) {
	clear(s.circuits)
	maps.Copy(s.circuits, c)
}

// deleting a circuit deletes its dedicated meter and its tariff, replacing the tariff deletes the old one
func TestDeleteCircuitMeter(t *testing.T) {
	tests := []struct {
		name         string
		gridMeterRef bool
		wantMeter    bool
		update       bool // update the circuit instead of deleting it
		keepTariff   bool // the update keeps the tariff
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
		{name: "tariff replaced", update: true, wantMeter: true},
		{name: "tariff kept", update: true, keepTariff: true, wantMeter: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, db.NewInstance("sqlite", ":memory:"))
			config.Reset()

			meterConfig, err := config.AddConfig(templates.Meter, map[string]any{"type": "custom"})
			require.NoError(t, err)
			var meterInstance api.Meter
			require.NoError(t, config.Meters().Add(config.NewConfigurableDevice(&meterConfig, meterInstance)))

			tariffConfig, err := config.AddConfig(templates.Tariff, map[string]any{"type": "fixed"})
			require.NoError(t, err)
			require.NoError(t, config.Tariffs().Add(config.NewConfigurableDevice[api.Tariff](&tariffConfig, nil)))
			tariffRef := config.NameForID(tariffConfig.ID)

			circuitConfig, err := config.AddConfig(templates.Circuit, map[string]any{
				"template": "static",
				"meter":    config.NameForID(meterConfig.ID),
				"tariff":   tariffRef,
			}, config.WithProperties(config.Properties{Type: "template"}))
			require.NoError(t, err)
			var circuitInstance api.Circuit
			require.NoError(t, config.Circuits().Add(config.NewConfigurableDevice(&circuitConfig, circuitInstance)))

			gridMeterRef := ""
			if tt.gridMeterRef {
				gridMeterRef = config.NameForID(meterConfig.ID)
			}
			testSite := deleteCircuitTestSite{gridMeterRef: gridMeterRef}
			handler, req := deleteDeviceHandler(testSite), httptest.NewRequest(http.MethodDelete, "/", nil)
			if tt.update {
				otherConfig, err := config.AddConfig(templates.Tariff, map[string]any{"type": "fixed"})
				require.NoError(t, err)
				require.NoError(t, config.Tariffs().Add(config.NewConfigurableDevice[api.Tariff](&otherConfig, nil)))

				body := `{"template":"static","tariff":"` + config.NameForID(otherConfig.ID) + `"}`
				if tt.keepTariff {
					body = `{"template":"static","tariff":"` + tariffRef + `"}`
				}
				handler, req = updateDeviceHandler(testSite, fakeAuth{mode: auth.Disabled}), httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body))
			}
			req = mux.SetURLVars(req, map[string]string{"class": "circuit", "id": strconv.Itoa(circuitConfig.ID)})
			rec := httptest.NewRecorder()

			handler(rec, req)

			assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			_, err = config.Circuits().ByName(config.NameForID(circuitConfig.ID))
			assert.Equal(t, tt.update, err == nil)
			_, err = config.Tariffs().ByName(tariffRef)
			assert.Equal(t, tt.keepTariff, err == nil)
			_, err = config.Meters().ByName(config.NameForID(meterConfig.ID))
			if tt.wantMeter {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestUpdateCircuitUnknownTariff(t *testing.T) {
	require.NoError(t, db.NewInstance("sqlite", ":memory:"))
	config.Reset()

	circuitConfig, err := config.AddConfig(templates.Circuit, map[string]any{"template": "static"},
		config.WithProperties(config.Properties{Type: "template"}))
	require.NoError(t, err)
	var circuitInstance api.Circuit
	require.NoError(t, config.Circuits().Add(config.NewConfigurableDevice(&circuitConfig, circuitInstance)))

	req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"template":"static","tariff":"db:999"}`))
	req = mux.SetURLVars(req, map[string]string{"class": "circuit", "id": strconv.Itoa(circuitConfig.ID)})
	rec := httptest.NewRecorder()

	updateDeviceHandler(deleteCircuitTestSite{}, fakeAuth{mode: auth.Disabled})(rec, req)

	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

type consumerCircuitsTestSite struct {
	deleteCircuitTestSite
	consumers []string
}

func (s consumerCircuitsTestSite) GetConsumerMeterRefs() []string { return s.consumers }

// an entry for a meter that is no longer a consumer is dropped instead of failing the whole update
func TestUpdateConsumerCircuitsPrunesStale(t *testing.T) {
	require.NoError(t, db.NewInstance("sqlite", ":memory:"))
	config.Reset()

	circuitConfig, err := config.AddConfig(templates.Circuit, map[string]any{"template": "static"},
		config.WithProperties(config.Properties{Type: "template"}))
	require.NoError(t, err)
	var circuitInstance api.Circuit
	require.NoError(t, config.Circuits().Add(config.NewConfigurableDevice(&circuitConfig, circuitInstance)))
	circuit := config.NameForID(circuitConfig.ID)

	site := consumerCircuitsTestSite{deleteCircuitTestSite{circuits: map[string]string{}}, []string{"db:2"}}
	body := `{"consumerCircuits":{"db:1":"` + circuit + `","db:2":"` + circuit + `"}}`
	rec := httptest.NewRecorder()
	updateSiteHandler(site)(rec, httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body)))

	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.Equal(t, map[string]string{"db:2": circuit}, site.circuits)
}

func TestCleanupConsumerCircuits(t *testing.T) {
	site := deleteCircuitTestSite{circuits: map[string]string{"db:1": "db:5", "db:2": "db:6", "db:3": "db:5"}}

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

// a custom circuit exposes the tariff from its yaml for the ui
func TestDeviceConfigMapCustomCircuitTariff(t *testing.T) {
	dev := config.NewConfigurableDevice[api.Circuit](&config.Config{
		ID:         1,
		Class:      templates.Circuit,
		Properties: config.Properties{Type: "custom"},
		Data:       map[string]any{"yaml": "title: Heat pump\ntariff: db:7\n"},
	}, nil)

	dc, err := deviceConfigMap(templates.Circuit, dev, true)
	require.NoError(t, err)
	assert.Equal(t, "db:7", dc["config"].(map[string]any)["tariff"])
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

// discarding a dialog's new tariff keeps it once a circuit uses it, deleting it refuses a reference in custom yaml
func TestDeleteUsedTariff(t *testing.T) {
	for _, tc := range []struct {
		name    string
		circuit func(ref string) map[string]any
		keep    bool
		refuse  bool
	}{
		{"unused", nil, false, false},
		{"circuit", func(ref string) map[string]any { return map[string]any{"template": "static", "tariff": ref} }, true, false},
		{"custom yaml", func(ref string) map[string]any { return map[string]any{"yaml": "tariff: " + ref} }, true, true},
	} {
		for _, target := range []string{"/?unused=1", "/"} {
			t.Run(tc.name+target, func(t *testing.T) {
				require.NoError(t, db.NewInstance("sqlite", ":memory:"))
				config.Reset()

				tariffConfig, err := config.AddConfig(templates.Tariff, map[string]any{"type": "fixed"})
				require.NoError(t, err)
				require.NoError(t, config.Tariffs().Add(config.NewConfigurableDevice[api.Tariff](&tariffConfig, nil)))
				ref := config.NameForID(tariffConfig.ID)

				if tc.circuit != nil {
					circuitConfig, err := config.AddConfig(templates.Circuit, tc.circuit(ref))
					require.NoError(t, err)
					require.NoError(t, config.Circuits().Add(config.NewConfigurableDevice[api.Circuit](&circuitConfig, nil)))
				}

				req := httptest.NewRequest(http.MethodDelete, target, nil)
				req = mux.SetURLVars(req, map[string]string{"class": "tariff", "id": strconv.Itoa(tariffConfig.ID)})
				rec := httptest.NewRecorder()
				deleteDeviceHandler(deleteCircuitTestSite{})(rec, req)

				_, err = config.Tariffs().ByName(ref)
				assert.Equal(t, tc.refuse || tc.keep && target != "/", err == nil)
			})
		}
	}
}
