package server

import (
	"cmp"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/api/globalconfig"
	"github.com/evcc-io/evcc/core/circuit"
	"github.com/evcc-io/evcc/core/keys"
	"github.com/evcc-io/evcc/core/loadpoint"
	"github.com/evcc-io/evcc/db"
	"github.com/evcc-io/evcc/db/settings"
	"github.com/evcc-io/evcc/util/config"
	"github.com/evcc-io/evcc/util/templates"
	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// TestLoadpointConfigDisabledNilInstance ensures loadpointConfig does not panic
// for a disabled loadpoint whose instance was never created (nil loadpoint.API).
func TestLoadpointConfigDisabledNilInstance(t *testing.T) {
	conf := config.Config{
		Class:      templates.Loadpoint,
		Properties: config.Properties{Disable: true},
		Data: map[string]any{
			"charger": "wallbox",
			"meter":   "lp-meter",
			"title":   "Garage",
			"mode":    "pv", // runtime setting persisted by the settings adapter
		},
	}

	var instance loadpoint.API // nil: disabled loadpoint has no live instance
	dev := config.NewConfigurableDevice(&conf, instance)

	var res loadpointFullConfig
	require.NotPanics(t, func() {
		var err error
		res, err = loadpointConfig(dev)
		require.NoError(t, err)
	})

	assert.True(t, res.Disable)
	assert.Equal(t, "wallbox", res.Charger)
	assert.Equal(t, "lp-meter", res.Meter)
}

// TestDeleteLoadpointDisabledNilInstance ensures deleteLoadpointHandler does not
// dereference a nil instance when deleting a disabled loadpoint.
func TestDeleteLoadpointDisabledNilInstance(t *testing.T) {
	require.NoError(t, db.NewInstance("sqlite", ":memory:"))

	conf, err := config.AddConfig(templates.Loadpoint,
		map[string]any{"charger": "wallbox", "title": "Garage"},
		config.WithProperties(config.Properties{Disable: true}),
	)
	require.NoError(t, err)

	var instance loadpoint.API // nil: disabled loadpoint has no live instance
	dev := config.NewConfigurableDevice(&conf, instance)
	require.NoError(t, config.Loadpoints().Add(dev))
	t.Cleanup(func() { _ = config.Loadpoints().Delete(config.NameForID(conf.ID)) })

	req := httptest.NewRequest(http.MethodDelete, "/", nil)
	req = mux.SetURLVars(req, map[string]string{"id": strconv.Itoa(conf.ID)})
	rec := httptest.NewRecorder()

	require.NotPanics(t, func() {
		deleteLoadpointHandler(deleteCircuitTestSite{})(rec, req)
	})
	assert.Equal(t, http.StatusOK, rec.Code)
}

// deleting a loadpoint deletes its charger and the devices the charger owns through template params
func TestDeleteLoadpointCascadesChargerRefs(t *testing.T) {
	require.NoError(t, db.NewInstance("sqlite", ":memory:"))
	config.Reset()

	relay, err := config.AddConfig(templates.Charger, map[string]any{"template": "demo-switch"}, config.WithProperties(config.Properties{Type: "template"}))
	require.NoError(t, err)
	require.NoError(t, config.Chargers().Add(config.NewConfigurableDevice[api.Charger](&relay, nil)))

	charger, err := config.AddConfig(templates.Charger, map[string]any{
		"template": "sgready-relays",
		"boost":    config.NameForID(relay.ID),
	}, config.WithProperties(config.Properties{Type: "template"}))
	require.NoError(t, err)
	require.NoError(t, config.Chargers().Add(config.NewConfigurableDevice[api.Charger](&charger, nil)))

	lpConf, err := config.AddConfig(templates.Loadpoint, map[string]any{"charger": config.NameForID(charger.ID), "title": "Heat pump"})
	require.NoError(t, err)
	lp := loadpoint.NewMockAPI(gomock.NewController(t))
	lp.EXPECT().GetChargerRef().Return(config.NameForID(charger.ID)).AnyTimes()
	lp.EXPECT().GetMeterRef().Return("").AnyTimes()
	lp.EXPECT().GetTempSensorRef().Return("").AnyTimes()
	lp.EXPECT().SetChargerRef("").AnyTimes()
	require.NoError(t, config.Loadpoints().Add(config.NewConfigurableDevice[loadpoint.API](&lpConf, lp)))

	req := httptest.NewRequest(http.MethodDelete, "/", nil)
	req = mux.SetURLVars(req, map[string]string{"id": strconv.Itoa(lpConf.ID)})
	rec := httptest.NewRecorder()
	deleteLoadpointHandler(deleteCircuitTestSite{})(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	for _, id := range []int{charger.ID, relay.ID} {
		_, err := config.Chargers().ByName(config.NameForID(id))
		assert.ErrorIs(t, err, config.ErrNotFound)
	}
}

// deleting a loadpoint or replacing its tariff deletes the old tariff unless the site, another loadpoint or a combined tariff still uses it
func TestDeleteLoadpointOwnTariff(t *testing.T) {
	for _, tc := range []struct {
		name    string
		shared  bool   // another loadpoint references the tariff
		site    bool   // the site uses the tariff as grid tariff
		merged  bool   // a combined tariff references the tariff
		circuit bool   // a circuit uses the tariff for its loadpoints
		update  string // update payload instead of deleting the loadpoint
		status  int    // expected response, 200 if unset
		deleted bool
	}{
		{name: "own", deleted: true},
		{name: "shared with loadpoint", shared: true},
		{name: "site grid tariff", site: true},
		{name: "part of combined tariff", merged: true},
		{name: "circuit tariff", circuit: true},
		{name: "cleared", update: `{"tariff":""}`, deleted: true},
		{name: "unknown tariff", update: `{"tariff":"db:999"}`, status: http.StatusBadRequest},
		{name: "kept on update", update: `{"title":"Garage"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, db.NewInstance("sqlite", ":memory:"))
			config.Reset()
			t.Cleanup(func() { _ = settings.Delete(keys.TariffRefs) })

			tariff, err := config.AddConfig(templates.Tariff, map[string]any{"template": "fixed", "price": 0.23}, config.WithProperties(config.Properties{Type: "template"}))
			require.NoError(t, err)
			require.NoError(t, config.Tariffs().Add(config.NewConfigurableDevice[api.Tariff](&tariff, nil)))
			ref := config.NameForID(tariff.ID)

			if tc.site {
				require.NoError(t, settings.SetJson(keys.TariffRefs, globalconfig.TariffRefs{Grid: ref}))
			}

			if tc.merged {
				merged, err := config.AddConfig(templates.Tariff, map[string]any{"template": "merged", "primary": ref, "secondary": "db:999"}, config.WithProperties(config.Properties{Type: "template"}))
				require.NoError(t, err)
				require.NoError(t, config.Tariffs().Add(config.NewConfigurableDevice[api.Tariff](&merged, nil)))
			}

			if tc.circuit {
				circuit, err := config.AddConfig(templates.Circuit, map[string]any{"template": "static", "tariff": ref}, config.WithProperties(config.Properties{Type: "template"}))
				require.NoError(t, err)
				require.NoError(t, config.Circuits().Add(config.NewConfigurableDevice[api.Circuit](&circuit, nil)))
			}

			addLoadpoint := func(title string) config.Config {
				conf, err := config.AddConfig(templates.Loadpoint, map[string]any{"title": title, "tariff": ref})
				require.NoError(t, err)
				require.NoError(t, config.Loadpoints().Add(config.NewConfigurableDevice[loadpoint.API](&conf, nil)))
				return conf
			}

			lpConf := addLoadpoint("Heat pump")
			if tc.shared {
				addLoadpoint("Garage")
			}

			handler, req := deleteLoadpointHandler(deleteCircuitTestSite{}), httptest.NewRequest(http.MethodDelete, "/", nil)
			if tc.update != "" {
				handler, req = updateLoadpointHandler(deleteCircuitTestSite{}), httptest.NewRequest(http.MethodPut, "/", strings.NewReader(tc.update))
			}
			req = mux.SetURLVars(req, map[string]string{"id": strconv.Itoa(lpConf.ID)})
			rec := httptest.NewRecorder()
			handler(rec, req)
			require.Equal(t, cmp.Or(tc.status, http.StatusOK), rec.Code, rec.Body.String())

			_, err = config.Tariffs().ByName(ref)
			if tc.deleted {
				assert.ErrorIs(t, err, config.ErrNotFound)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// a live loadpoint keeps its tariff when the update payload omits it
func TestUpdateLoadpointKeepsTariff(t *testing.T) {
	require.NoError(t, db.NewInstance("sqlite", ":memory:"))
	config.Reset()

	const ref = "db:7"
	conf, err := config.AddConfig(templates.Loadpoint, map[string]any{"title": "Heat pump", "tariff": ref})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	lp := loadpoint.NewMockAPI(ctrl)
	lp.EXPECT().SetTariffRef(ref)
	for _, m := range []string{"SetAlwaysCharge", "SetBatteryBoostLimit", "SetDefaultMode", "SetDemandPredictor", "SetLimitEnergy", "SetLimitSoc", "SetMaxCurrent", "SetMinCurrent", "SetMinSoc", "SetPhasesConfigured", "SetPlanStrategy", "SetPriority", "SetSmartCostLimit", "SetSmartFeedInPriorityLimit", "SetSocConfig", "SetSolarShare", "SetThresholds", "SetTitle", "SetUI"} {
		ctrl.RecordCall(lp, m, gomock.Any()).AnyTimes()
	}
	ctrl.RecordCall(lp, "SetPlanEnergy", gomock.Any(), gomock.Any()).AnyTimes()
	lp.EXPECT().GetMaxCurrent().AnyTimes()
	require.NoError(t, config.Loadpoints().Add(config.NewConfigurableDevice[loadpoint.API](&conf, lp)))

	req := mux.SetURLVars(httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"title":"Heat pump","defaultMode":"pv"}`)), map[string]string{"id": strconv.Itoa(conf.ID)})
	rec := httptest.NewRecorder()
	updateLoadpointHandler(deleteCircuitTestSite{})(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// deleting a tariff refuses a yaml loadpoint's reference, which no cleanup can remove
func TestDeleteTariffYamlLoadpoint(t *testing.T) {
	require.NoError(t, db.NewInstance("sqlite", ":memory:"))
	config.Reset()

	tariff, err := config.AddConfig(templates.Tariff, map[string]any{"template": "fixed", "price": 0.23}, config.WithProperties(config.Properties{Type: "template"}))
	require.NoError(t, err)
	require.NoError(t, config.Tariffs().Add(config.NewConfigurableDevice[api.Tariff](&tariff, nil)))
	ref := config.NameForID(tariff.ID)

	yaml := config.Named{Name: "lp-1", Other: map[string]any{"title": "Heat pump", "tariff": ref}}
	require.NoError(t, config.Loadpoints().Add(config.NewStaticDevice[loadpoint.API](yaml, nil)))

	req := mux.SetURLVars(httptest.NewRequest(http.MethodDelete, "/", nil), map[string]string{"class": "tariff", "id": strconv.Itoa(tariff.ID)})
	rec := httptest.NewRecorder()
	deleteDeviceHandler(deleteCircuitTestSite{})(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "Heat pump")

	_, err = config.Tariffs().ByName(ref)
	assert.NoError(t, err)
}

// deleting a tariff clears it from loadpoints, a disabled one keeps it in its stored config
func TestCleanupLoadpointTariffRef(t *testing.T) {
	require.NoError(t, db.NewInstance("sqlite", ":memory:"))
	config.Reset()

	const ref = "db:42"

	enabled, err := config.AddConfig(templates.Loadpoint, map[string]any{"title": "Heat pump", "tariff": ref})
	require.NoError(t, err)
	lp := loadpoint.NewMockAPI(gomock.NewController(t))
	lp.EXPECT().SetTariffRef("")
	require.NoError(t, config.Loadpoints().Add(config.NewConfigurableDevice[loadpoint.API](&enabled, lp)))

	disabled, err := config.AddConfig(templates.Loadpoint, map[string]any{"title": "Garage", "tariff": ref}, config.WithProperties(config.Properties{Disable: true}))
	require.NoError(t, err)
	require.NoError(t, config.Loadpoints().Add(config.NewConfigurableDevice[loadpoint.API](&disabled, nil)))

	cleanupLoadpointTariffRef(ref)

	dev, err := config.Loadpoints().ByName(config.NameForID(disabled.ID))
	require.NoError(t, err)
	assert.NotContains(t, dev.Config().Other, "tariff")
	assert.Equal(t, "Garage", dev.Config().Other["title"])
	assert.True(t, dev.(config.ConfigurableDevice[loadpoint.API]).Properties().Disable)
}

// deleting a tariff clears it from circuits
func TestCleanupCircuitTariffRef(t *testing.T) {
	require.NoError(t, db.NewInstance("sqlite", ":memory:"))
	config.Reset()

	const ref = "db:42"

	conf, err := config.AddConfig(templates.Circuit, map[string]any{"template": "static", "tariff": ref}, config.WithProperties(config.Properties{Type: "template"}))
	require.NoError(t, err)
	instance, err := circuit.NewConfigurableFromConfig(t.Context(), map[string]any{"tariff": ref})
	require.NoError(t, err)
	require.NoError(t, config.Circuits().Add(config.NewConfigurableDevice(&conf, instance)))

	cleanupCircuitRef("tariff", ref)

	dev, err := config.Circuits().ByName(config.NameForID(conf.ID))
	require.NoError(t, err)
	assert.NotContains(t, dev.Config().Other, "tariff")
	assert.Empty(t, instance.(*circuit.Circuit).GetTariffRef(), "running circuit")
}
