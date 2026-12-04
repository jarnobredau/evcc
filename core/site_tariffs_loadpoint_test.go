package core

import (
	"testing"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/loadpoint"
	"github.com/evcc-io/evcc/tariff"
	"github.com/evcc-io/evcc/util"
	"github.com/evcc-io/evcc/util/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func fixedTariff(t *testing.T, price float64) api.Tariff {
	t.Helper()
	tf, err := tariff.NewFixedFromConfig(map[string]any{"price": price})
	require.NoError(t, err)
	return tf
}

func TestLoadpointGridTariff(t *testing.T) {
	config.Reset()
	t.Cleanup(config.Reset)

	require.NoError(t, config.Tariffs().Add(config.NewStaticDevice(config.Named{Name: "heatpump"}, fixedTariff(t, 0.23))))

	site := &Site{
		log: util.NewLogger("foo"),
		tariffs: &tariff.Tariffs{
			Grid:   fixedTariff(t, 0.35),
			FeedIn: fixedTariff(t, 0.07),
		},
	}

	own := &Loadpoint{TariffRef: "heatpump"}
	plain := &Loadpoint{}
	missing := &Loadpoint{TariffRef: "unknown"}

	price := func(lp *Loadpoint, greenShare float64) float64 {
		p := site.effectivePrice(site.loadpointGridTariff(lp), greenShare)
		require.NotNil(t, p)
		return *p
	}

	// own tariff replaces the site grid price, self-produced energy keeps the feed-in price
	assert.InDelta(t, 0.23, price(own, 0), 1e-9)
	assert.InDelta(t, 0.5*0.23+0.5*0.07, price(own, 0.5), 1e-9)

	// without or with an unknown reference the site grid tariff applies
	assert.InDelta(t, 0.35, price(plain, 0), 1e-9)
	assert.InDelta(t, 0.35, price(missing, 0), 1e-9)

	// the published loadpoint price follows the charging loadpoint
	own.chargePower, plain.chargePower = 3000, 0
	site.loadpoints = []*Loadpoint{own, nil, plain} // nil marks a disabled loadpoint

	p, ok := site.loadpointsGridPrice()
	require.True(t, ok)
	assert.InDelta(t, 0.23, p, 1e-9)

	// both charging: weighted by charge power
	plain.chargePower = 1000
	p, ok = site.loadpointsGridPrice()
	require.True(t, ok)
	assert.InDelta(t, (3000*0.23+1000*0.35)/4000, p, 1e-9)

	// without charging the site grid price, not an average of idle tariffs
	own.chargePower, plain.chargePower = 0, 0
	p, ok = site.loadpointsGridPrice()
	require.True(t, ok)
	assert.InDelta(t, 0.35, p, 1e-9)
}

// rateTariff is a tariff with given rates and type
type rateTariff struct {
	typ   api.TariffType
	rates api.Rates
}

func (t rateTariff) Rates() (api.Rates, error) { return t.rates, nil }
func (t rateTariff) Type() api.TariffType      { return t.typ }

func TestLoadpointPlannerTariff(t *testing.T) {
	config.Reset()
	t.Cleanup(config.Reset)

	require.NoError(t, config.Tariffs().Add(config.NewStaticDevice(config.Named{Name: "heatpump"}, fixedTariff(t, 0.23))))

	now := time.Now().Truncate(tariff.SlotDuration)
	siteRates := api.Rates{{Start: now, End: now.Add(tariff.SlotDuration), Value: 0.10}}
	dynamic := rateTariff{typ: api.TariffTypePriceForecast, rates: siteRates}

	site := &Site{
		log:     util.NewLogger("foo"),
		tariffs: &tariff.Tariffs{Grid: fixedTariff(t, 0.35), Planner: dynamic},
	}

	own := &Loadpoint{TariffRef: "heatpump"}
	plain := &Loadpoint{}

	// own tariff replaces the site planner, static rates disable smart cost
	tf, isOwn := site.loadpointPlannerTariff(own)
	require.True(t, isOwn)
	assert.Equal(t, api.TariffTypePriceStatic, tf.Type())
	assert.Nil(t, site.loadpointRates(own, siteRates))

	// without own tariff the site planner and its rates apply
	tf, isOwn = site.loadpointPlannerTariff(plain)
	assert.False(t, isOwn)
	assert.Equal(t, api.TariffTypePriceForecast, tf.Type())
	assert.Equal(t, siteRates, site.loadpointRates(plain, siteRates))

	// the planner proxy follows a reference changed at runtime
	proxy := &loadpointPlanner{site: site, lp: plain}
	assert.Equal(t, api.TariffTypePriceForecast, proxy.Type())
	plain.TariffRef = "heatpump"
	assert.Equal(t, api.TariffTypePriceStatic, proxy.Type())

	// a site planning by CO2 keeps doing so
	site.tariffs.Planner = rateTariff{typ: api.TariffTypeCo2, rates: siteRates}
	_, isOwn = site.loadpointPlannerTariff(own)
	assert.False(t, isOwn)
	assert.Equal(t, siteRates, site.loadpointRates(own, siteRates))
}

func TestSmartCostActiveOwnTariff(t *testing.T) {
	config.Reset()
	t.Cleanup(config.Reset)

	require.NoError(t, config.Tariffs().Add(config.NewStaticDevice(config.Named{Name: "static"}, fixedTariff(t, 0.23))))

	now := time.Now().Truncate(tariff.SlotDuration)
	cheap := api.Rates{{Start: now, End: now.Add(tariff.SlotDuration), Value: 0.08}}
	require.NoError(t, config.Tariffs().Add(config.NewStaticDevice[api.Tariff](config.Named{Name: "dynamic"}, rateTariff{typ: api.TariffTypePriceForecast, rates: cheap})))

	site := &Site{
		log:     util.NewLogger("foo"),
		tariffs: &tariff.Tariffs{Grid: fixedTariff(t, 0.35), Planner: rateTariff{typ: api.TariffTypePriceForecast, rates: cheap}},
	}
	siteRate := cheap[0]
	limit := 0.10

	for _, tc := range []struct {
		ref    string
		active bool
	}{
		{"", true},        // site rate 8 ct below the limit
		{"static", false}, // own fixed 23 ct has no smart cost
		{"dynamic", true}, // own dynamic 8 ct below the limit
	} {
		lp := loadpoint.NewMockAPI(gomock.NewController(t))
		lp.EXPECT().GetMode().Return(api.ModeSmart).AnyTimes()
		lp.EXPECT().GetSmartCostLimit().Return(&limit).AnyTimes()
		lp.EXPECT().GetTariffRef().Return(tc.ref).AnyTimes()

		assert.Equal(t, tc.active, site.smartCostActive(lp, siteRate), tc.ref)
	}
}

func TestMarkTariffMissing(t *testing.T) {
	site := new(Site)

	// reported once while missing, again after it was available in between
	assert.True(t, site.markTariffMissing("db:1", true))
	assert.False(t, site.markTariffMissing("db:1", true))
	assert.False(t, site.markTariffMissing("db:1", false))
	assert.True(t, site.markTariffMissing("db:1", true))
}
