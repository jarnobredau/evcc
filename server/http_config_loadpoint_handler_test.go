package server

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/api/globalconfig"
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
	lp.EXPECT().GetTariffRef().Return("").AnyTimes()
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

// deleting a loadpoint deletes its own tariff unless the site, another loadpoint or a combined tariff still uses it
func TestDeleteLoadpointOwnTariff(t *testing.T) {
	for _, tc := range []struct {
		name     string
		shared   bool // another loadpoint references the tariff
		site     bool // the site uses the tariff as grid tariff
		merged   bool // a combined tariff references the tariff
		circuit  bool // a circuit uses the tariff for its loadpoints
		disabled bool // the deleted loadpoint has no instance
		deleted  bool
	}{
		{name: "own", deleted: true},
		{name: "own of disabled loadpoint", disabled: true, deleted: true},
		{name: "shared with loadpoint", shared: true},
		{name: "site grid tariff", site: true},
		{name: "part of combined tariff", merged: true},
		{name: "circuit tariff", circuit: true},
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

			addLoadpoint := func(title string, disabled bool) config.Config {
				conf, err := config.AddConfig(templates.Loadpoint, map[string]any{"title": title, "tariff": ref})
				require.NoError(t, err)
				if disabled {
					require.NoError(t, config.Loadpoints().Add(config.NewConfigurableDevice[loadpoint.API](&conf, nil)))
					return conf
				}
				lp := loadpoint.NewMockAPI(gomock.NewController(t))
				lp.EXPECT().GetChargerRef().Return("").AnyTimes()
				lp.EXPECT().GetMeterRef().Return("").AnyTimes()
				lp.EXPECT().GetTempSensorRef().Return("").AnyTimes()
				lp.EXPECT().GetTariffRef().Return(ref).AnyTimes()
				require.NoError(t, config.Loadpoints().Add(config.NewConfigurableDevice[loadpoint.API](&conf, lp)))
				return conf
			}

			lpConf := addLoadpoint("Heat pump", tc.disabled)
			if tc.shared {
				addLoadpoint("Garage", false)
			}

			req := httptest.NewRequest(http.MethodDelete, "/", nil)
			req = mux.SetURLVars(req, map[string]string{"id": strconv.Itoa(lpConf.ID)})
			rec := httptest.NewRecorder()
			deleteLoadpointHandler(deleteCircuitTestSite{})(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			_, err = config.Tariffs().ByName(ref)
			if tc.deleted {
				assert.ErrorIs(t, err, config.ErrNotFound)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// deleting a tariff clears it from loadpoints, a disabled one keeps it in its stored config
func TestCleanupLoadpointTariffRef(t *testing.T) {
	require.NoError(t, db.NewInstance("sqlite", ":memory:"))
	config.Reset()

	const ref = "db:42"

	enabled, err := config.AddConfig(templates.Loadpoint, map[string]any{"title": "Heat pump", "tariff": ref})
	require.NoError(t, err)
	lp := loadpoint.NewMockAPI(gomock.NewController(t))
	lp.EXPECT().GetTariffRef().Return(ref)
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

	conf, err := config.AddConfig(templates.Circuit, map[string]any{"template": "static", "maxpower": 24000, "tariff": ref}, config.WithProperties(config.Properties{Type: "template"}))
	require.NoError(t, err)
	require.NoError(t, config.Circuits().Add(config.NewConfigurableDevice[api.Circuit](&conf, nil)))

	assert.True(t, tariffInUse(ref, ""))

	cleanupCircuitRef("tariff", ref)

	dev, err := config.Circuits().ByName(config.NameForID(conf.ID))
	require.NoError(t, err)
	assert.NotContains(t, dev.Config().Other, "tariff")
	assert.EqualValues(t, 24000, dev.Config().Other["maxpower"])
	assert.False(t, tariffInUse(ref, ""))
}
