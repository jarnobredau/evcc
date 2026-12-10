package core

import (
	"errors"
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

type circuitStub struct {
	api.Circuit
	parent     api.Circuit
	parentRef  string
	ref        string
	generation bool
}

func (c *circuitStub) GetParent() api.Circuit { return c.parent }
func (c *circuitStub) GetParentRef() string   { return c.parentRef }
func (c *circuitStub) GetTariffRef() string   { return c.ref }
func (c *circuitStub) HasGeneration() bool    { return c.generation }

// addCircuits registers circuits by name
func addCircuits(t *testing.T, cc map[string]api.Circuit) {
	t.Helper()
	for name, c := range cc {
		require.NoError(t, config.Circuits().Add(config.NewStaticDevice(config.Named{Name: name}, c)))
	}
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

	addCircuits(t, map[string]api.Circuit{
		"root":  &circuitStub{ref: "heatpump"},
		"child": &circuitStub{parentRef: "root"},
		"other": &circuitStub{ref: "unknown"},
		"plain": &circuitStub{},
	})

	own := &Loadpoint{TariffRef: "heatpump", CircuitRef: "other"}
	inherited := &Loadpoint{CircuitRef: "child"}
	plain := &Loadpoint{CircuitRef: "plain"}
	missing := &Loadpoint{TariffRef: "unknown"}

	price := func(lp *Loadpoint, pv, battery float64, stored *float64) float64 {
		p := site.effectivePrice(site.loadpointGridTariff(lp), pv, battery, stored)
		require.NotNil(t, p)
		return *p
	}

	// own tariff replaces the site grid price and wins over the circuit's, self-produced energy keeps the feed-in price
	assert.InDelta(t, 0.23, price(own, 0, 0, nil), 1e-9)
	assert.InDelta(t, 0.5*0.23+0.5*0.07, price(own, 0.5, 0, nil), 1e-9)

	// battery energy costs the price of the stored energy, not the own tariff
	assert.InDelta(t, 0.25*0.23+0.25*0.07+0.5*0.2, price(own, 0.25, 0.5, new(0.2)), 1e-9)

	// without an own tariff the nearest circuit with a tariff applies
	assert.InDelta(t, 0.23, price(inherited, 0, 0, nil), 1e-9)

	// without or with an unknown reference the site grid tariff applies, also in a circuit chain without tariff
	assert.InDelta(t, 0.35, price(plain, 0, 0, nil), 1e-9)
	assert.InDelta(t, 0.35, price(missing, 0, 0, nil), 1e-9)

	// the house with PV and battery behind Z2 keeps the site tariff
	addCircuits(t, map[string]api.Circuit{
		"house":  &circuitStub{parentRef: "root", generation: true},
		"inside": &circuitStub{parentRef: "house"},
	})
	inside := &Loadpoint{CircuitRef: "inside"}
	assert.InDelta(t, 0.35, price(inside, 0, 0, nil), 1e-9)

	// an edited circuit tariff applies before the restart, the running circuit keeps the old instance
	require.NoError(t, config.Circuits().Delete("root"))
	addCircuits(t, map[string]api.Circuit{"root": &circuitStub{}})
	assert.Nil(t, site.ownGridTariff(inherited))

	// the published loadpoint price follows the charging loadpoint
	own.chargePower, plain.chargePower = 3000, 0
	site.loadpoints = []*Loadpoint{own, nil, plain} // nil marks a disabled loadpoint

	lpPrice := func(shares map[loadpoint.API]sourceShare, idle sourceShare, stored *float64) float64 {
		p := site.loadpointsPrice(shares, idle, stored)
		require.NotNil(t, p)
		return *p
	}
	assert.InDelta(t, 0.23, lpPrice(nil, sourceShare{}, nil), 1e-9)

	// both charging: weighted by charge power
	plain.chargePower = 1000
	assert.InDelta(t, (3000*0.23+1000*0.35)/4000, lpPrice(nil, sourceShare{}, nil), 1e-9)

	// the same shares for both, battery energy at the stored price
	same := map[loadpoint.API]sourceShare{own: {0.5, 0.25}, plain: {0.5, 0.25}}
	assert.InDelta(t, 0.25*(3000*0.23+1000*0.35)/4000+0.5*0.07+0.25*0.2, lpPrice(same, sourceShare{}, new(0.2)), 1e-9)

	// each at its own share, the plain one fully solar at the feed-in price
	solarPlain := map[loadpoint.API]sourceShare{plain: {pv: 1}}
	assert.InDelta(t, (3000*0.23+1000*0.07)/4000, lpPrice(solarPlain, sourceShare{}, nil), 1e-9)

	// without charging the site price, not an average of idle tariffs
	own.chargePower, plain.chargePower = 0, 0
	assert.InDelta(t, 0.35, lpPrice(nil, sourceShare{}, nil), 1e-9)
	assert.InDelta(t, 0.25*0.35+0.5*0.07+0.25*0.2, lpPrice(nil, sourceShare{0.5, 0.25}, new(0.2)), 1e-9)
}

func TestLoadpointSourceShares(t *testing.T) {
	config.Reset()
	t.Cleanup(config.Reset)

	require.NoError(t, config.Tariffs().Add(config.NewStaticDevice(config.Named{Name: "heatpump"}, fixedTariff(t, 0.23))))

	site := &Site{
		log:     util.NewLogger("foo"),
		tariffs: &tariff.Tariffs{Grid: fixedTariff(t, 0.35)},
	}
	site.pvPower = 3000

	heatpump := &Loadpoint{TariffRef: "heatpump", chargePower: 2000}
	wallbox := &Loadpoint{chargePower: 2000}
	site.loadpoints = []*Loadpoint{heatpump, wallbox}

	// 1 kW home, 2 kW pv left: the wallbox on the site tariff first, the heat pump gets nothing
	shares := site.loadpointSourceShares(1000)
	assert.Equal(t, sourceShare{pv: 1}, shares[wallbox])
	assert.Equal(t, sourceShare{}, shares[heatpump])

	// 3 kW pv left: the heat pump gets the rest
	site.pvPower = 4000
	shares = site.loadpointSourceShares(1000)
	assert.Equal(t, sourceShare{pv: 1}, shares[wallbox])
	assert.InDelta(t, 0.5, shares[heatpump].pv, 1e-9)

	// battery after solar: home takes the pv, the wallbox the battery, the heat pump the rest of it and grid
	site.pvPower, site.battery.Power = 1000, 2000
	wallbox.chargePower = 1000
	shares = site.loadpointSourceShares(1000)
	assert.Equal(t, sourceShare{battery: 1}, shares[wallbox])
	assert.InDelta(t, 0, shares[heatpump].pv, 1e-9)
	assert.InDelta(t, 0.5, shares[heatpump].battery, 1e-9)

	// only own tariff loadpoints: as before, all share what home leaves
	site.pvPower, site.battery.Power = 4000, 0
	wallbox.chargePower = 0
	shares = site.loadpointSourceShares(1000)
	assert.InDelta(t, 1, shares[heatpump].pv, 1e-9)
}

func TestLoadpointLevelByCircuit(t *testing.T) {
	config.Reset()
	t.Cleanup(config.Reset)

	// Z1 at the grid connection feeds the house with PV and battery behind Z2 and a heat pump branch
	z1 := &circuitStub{}
	house := &circuitStub{parent: z1, generation: true}
	garage := &circuitStub{parent: house}
	heat := &circuitStub{parent: z1, ref: "heatpump"}
	for name, c := range map[string]api.Circuit{"z1": z1, "house": house, "garage": garage, "heat": heat} {
		require.NoError(t, config.Circuits().Add(config.NewStaticDevice(config.Named{Name: name}, c)))
	}

	site := &Site{log: util.NewLogger("foo")}

	gen := siteGenerationCircuit()
	require.Equal(t, api.Circuit(house), gen)

	heatpump := &Loadpoint{circuit: heat}
	wallbox := &Loadpoint{circuit: garage}
	sauna := &Loadpoint{circuit: z1}
	loose := &Loadpoint{}

	assert.Equal(t, 0, site.loadpointLevel(gen, wallbox))
	assert.Equal(t, 1, site.loadpointLevel(gen, heatpump))
	assert.Equal(t, 1, site.loadpointLevel(gen, sauna), "site tariff in front of the house meter")
	assert.Equal(t, 1, site.loadpointLevel(gen, loose), "outside the tree at its root")

	// marked root: everything is inside
	assert.Equal(t, 0, site.loadpointLevel(z1, heatpump))
	assert.Equal(t, 0, site.loadpointLevel(z1, loose))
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
	assert.Equal(t, api.TariffTypePriceStatic, site.loadpointPlannerTariff(own).Type())
	assert.Nil(t, site.loadpointRates(own, siteRates))

	// without own tariff the site planner and its rates apply
	assert.Equal(t, api.TariffTypePriceForecast, site.loadpointPlannerTariff(plain).Type())
	assert.Equal(t, siteRates, site.loadpointRates(plain, siteRates))

	// the planner proxy follows a reference changed at runtime
	proxy := &loadpointPlanner{site: site, lp: plain}
	assert.Equal(t, api.TariffTypePriceForecast, proxy.Type())
	plain.TariffRef = "heatpump"
	assert.Equal(t, api.TariffTypePriceStatic, proxy.Type())

	// a site planning by CO2 keeps doing so
	site.tariffs.Planner = rateTariff{typ: api.TariffTypeCo2, rates: siteRates}
	assert.Equal(t, siteRates, site.loadpointRates(own, siteRates))
}

// an own tariff that failed to start falls back to the site tariffs everywhere, like a missing one
func TestUnavailableOwnTariff(t *testing.T) {
	config.Reset()
	t.Cleanup(config.Reset)

	failed := tariff.NewWrapper(t.Context(), "fixed", nil, errors.New("startup failed"))
	require.NoError(t, config.Tariffs().Add(config.NewStaticDevice(config.Named{Name: "heatpump"}, failed)))

	planner := rateTariff{typ: api.TariffTypePriceForecast}
	site := &Site{
		log:     util.NewLogger("foo"),
		tariffs: &tariff.Tariffs{Grid: fixedTariff(t, 0.35), Planner: planner},
	}
	lp := &Loadpoint{TariffRef: "heatpump"}

	assert.Nil(t, site.ownGridTariff(lp))
	assert.Equal(t, site.GetTariff(api.TariffUsageGrid), site.loadpointGridTariff(lp))
	assert.Equal(t, api.Tariff(planner), site.loadpointPlannerTariff(lp))
}

func TestSmartCostActiveOwnTariff(t *testing.T) {
	config.Reset()
	t.Cleanup(config.Reset)

	require.NoError(t, config.Tariffs().Add(config.NewStaticDevice(config.Named{Name: "static"}, fixedTariff(t, 0.23))))

	now := time.Now().Truncate(tariff.SlotDuration)
	cheap := api.Rates{{Start: now, End: now.Add(tariff.SlotDuration), Value: 0.08}}
	expensive := api.Rates{{Start: now, End: now.Add(tariff.SlotDuration), Value: 0.15}}
	require.NoError(t, config.Tariffs().Add(config.NewStaticDevice[api.Tariff](config.Named{Name: "dynamic"}, rateTariff{typ: api.TariffTypePriceForecast, rates: expensive})))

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
		{"", true},         // site rate 8 ct below the limit
		{"static", false},  // own fixed 23 ct has no smart cost
		{"dynamic", false}, // own dynamic 15 ct above the limit
	} {
		lp := loadpoint.NewMockAPI(gomock.NewController(t))
		lp.EXPECT().GetMode().Return(api.ModeSmart).AnyTimes()
		lp.EXPECT().GetSmartCostLimit().Return(&limit).AnyTimes()
		lp.EXPECT().GetTariffRef().Return(tc.ref).AnyTimes()
		lp.EXPECT().GetCircuitRef().Return("").AnyTimes()

		assert.Equal(t, tc.active, site.smartCostActive(lp, siteRate), tc.ref)
	}
}

func TestSmartCostSlotsOwnTariff(t *testing.T) {
	config.Reset()
	t.Cleanup(config.Reset)

	slot := time.Now().Truncate(tariff.SlotDuration)
	at := func(i int) time.Time { return slot.Add(time.Duration(i) * tariff.SlotDuration) }

	// starts before and ends after the site's rates, without a price for slot 2
	dynamic := rateTariff{typ: api.TariffTypePriceForecast, rates: api.Rates{
		{Start: at(-4), End: at(0), Value: 0.10},
		{Start: at(0), End: at(1), Value: 0.30},
		{Start: at(1), End: at(2), Value: 0.18},
		{Start: at(3), End: at(5), Value: 0.18},
	}}
	require.NoError(t, config.Tariffs().Add(config.NewStaticDevice[api.Tariff](config.Named{Name: "dynamic"}, dynamic)))
	require.NoError(t, config.Tariffs().Add(config.NewStaticDevice(config.Named{Name: "static"}, fixedTariff(t, 0.10))))

	var planner api.Rates
	for i, v := range []float64{0.35, 0.35, 0.35, 0.10} {
		planner = append(planner, api.Rate{Start: at(i), End: at(i + 1), Value: v})
	}
	site := &Site{log: util.NewLogger("foo"), tariffs: &tariff.Tariffs{Grid: rateTariff{typ: api.TariffTypePriceForecast, rates: planner}}}

	limit := 0.20
	for _, tc := range []struct {
		ref    string
		demand []float32
	}{
		{"", []float32{0, 0, 0, 1000}},
		{"dynamic", []float32{0, 1000, 0, 1000}},
		{"static", nil}, // a leftover limit plans no demand
	} {
		lp := loadpoint.NewMockAPI(gomock.NewController(t))
		lp.EXPECT().GetSmartCostLimit().Return(&limit).AnyTimes()
		lp.EXPECT().EffectiveMaxPower().Return(4000.0).AnyTimes()
		lp.EXPECT().GetTariffRef().Return(tc.ref).AnyTimes()
		lp.EXPECT().GetCircuitRef().Return("").AnyTimes()

		assert.Equal(t, tc.demand, applySmartCostLimit(lp, nil, site.smartCostSlots(lp, planner, 4), 4), tc.ref)
	}
}
