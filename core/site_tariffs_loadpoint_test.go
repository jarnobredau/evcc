package core

import (
	"testing"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/loadpoint"
	"github.com/evcc-io/evcc/core/types"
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

// circuitStub is a circuit with a parent, a grid tariff and optionally PV and battery
type circuitStub struct {
	api.Circuit
	parent     api.Circuit
	ref        string
	generation bool
}

func (c *circuitStub) GetParent() api.Circuit { return c.parent }
func (c *circuitStub) GetTariffRef() string   { return c.ref }
func (c *circuitStub) HasGeneration() bool    { return c.generation }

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

	root := &circuitStub{ref: "heatpump"}
	own := &Loadpoint{TariffRef: "heatpump", circuit: &circuitStub{ref: "unknown"}}
	inherited := &Loadpoint{circuit: &circuitStub{parent: root}}
	plain := &Loadpoint{circuit: &circuitStub{}}
	missing := &Loadpoint{TariffRef: "unknown"}

	price := func(lp *Loadpoint, greenShare float64) float64 {
		p := site.effectivePrice(site.loadpointGridTariff(lp), greenShare)
		require.NotNil(t, p)
		return *p
	}

	// own tariff replaces the site grid price and wins over the circuit's, self-produced energy keeps the feed-in price
	assert.InDelta(t, 0.23, price(own, 0), 1e-9)
	assert.InDelta(t, 0.5*0.23+0.5*0.07, price(own, 0.5), 1e-9)

	// without an own tariff the nearest circuit with a tariff applies
	assert.InDelta(t, 0.23, price(inherited, 0), 1e-9)

	// without or with an unknown reference the site grid tariff applies, also in a circuit chain without tariff
	assert.InDelta(t, 0.35, price(plain, 0), 1e-9)
	assert.InDelta(t, 0.35, price(missing, 0), 1e-9)

	// Z1 bills heat pump and wallbox, the house with PV and battery behind Z2 keeps the site tariff
	house := &circuitStub{parent: root, generation: true}
	wallbox := &Loadpoint{circuit: root}
	inside := &Loadpoint{circuit: &circuitStub{parent: house}}
	assert.InDelta(t, 0.23, price(wallbox, 0), 1e-9)
	assert.Empty(t, loadpointTariffRef(inside))
	assert.InDelta(t, 0.35, price(inside, 0), 1e-9)

	// the published loadpoint price follows the charging loadpoint
	own.chargePower, plain.chargePower = 3000, 0
	site.loadpoints = []*Loadpoint{own, nil, plain} // nil marks a disabled loadpoint

	var grid map[loadpoint.API]float64
	lpPrice := func(shares map[loadpoint.API]float64, idle float64) float64 {
		p := site.loadpointsPrice(shares, idle)
		require.NotNil(t, p)
		return *p
	}
	assert.InDelta(t, 0.23, lpPrice(grid, 0), 1e-9)

	// both charging: weighted by charge power
	plain.chargePower = 1000
	assert.InDelta(t, (3000*0.23+1000*0.35)/4000, lpPrice(grid, 0), 1e-9)

	// each at its own green share, the plain one fully solar at the feed-in price
	solarPlain := map[loadpoint.API]float64{plain: 1}
	assert.InDelta(t, (3000*0.23+1000*0.07)/4000, lpPrice(solarPlain, 0), 1e-9)

	// without charging the site grid price, not an average of idle tariffs
	own.chargePower, plain.chargePower = 0, 0
	assert.InDelta(t, 0.35, lpPrice(grid, 0), 1e-9)
	assert.InDelta(t, 0.5*0.35+0.5*0.07, lpPrice(grid, 0.5), 1e-9)
}

func TestLoadpointGreenShares(t *testing.T) {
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
	shares := site.loadpointGreenShares(1000)
	assert.InDelta(t, 1, shares[wallbox], 1e-9)
	assert.InDelta(t, 0, shares[heatpump], 1e-9)

	// 3 kW pv left: the heat pump gets the rest
	site.pvPower = 4000
	shares = site.loadpointGreenShares(1000)
	assert.InDelta(t, 1, shares[wallbox], 1e-9)
	assert.InDelta(t, 0.5, shares[heatpump], 1e-9)

	// only own tariff loadpoints: as before, all share what home leaves
	wallbox.chargePower = 0
	shares = site.loadpointGreenShares(1000)
	assert.InDelta(t, 1, shares[heatpump], 1e-9)
}

func TestLoadpointLevelByCircuit(t *testing.T) {
	config.Reset()
	t.Cleanup(config.Reset)

	// Z1 at the grid connection, the house branch behind Z2 holds PV and battery, a heat pump branch and
	// a sub circuit inside the house for load management only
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

	// the marked circuit decides, not the tariff: an own tariff inside the house branch stays inner
	wallbox.TariffRef = "heatpump"
	assert.Equal(t, 0, site.loadpointLevel(gen, wallbox))

	// marked root: everything is inside
	assert.Equal(t, 0, site.loadpointLevel(z1, heatpump))
	assert.Equal(t, 0, site.loadpointLevel(z1, loose))
}

func TestConsumerInCircuit(t *testing.T) {
	config.Reset()
	t.Cleanup(config.Reset)

	require.NoError(t, config.Tariffs().Add(config.NewStaticDevice(config.Named{Name: "heatpump"}, fixedTariff(t, 0.23))))

	z1 := &circuitStub{}
	house := &circuitStub{parent: z1, generation: true}
	garage := &circuitStub{parent: house}
	heat := &circuitStub{parent: z1, ref: "heatpump"}
	for name, c := range map[string]api.Circuit{"z1": z1, "house": house, "garage": garage, "heat": heat} {
		require.NoError(t, config.Circuits().Add(config.NewStaticDevice(config.Named{Name: name}, c)))
	}

	site := &Site{
		log:     util.NewLogger("foo"),
		tariffs: &tariff.Tariffs{Grid: fixedTariff(t, 0.35)},
	}
	site.Meters.ConsumerCircuits = map[string]string{"sauna": "heat", "fridge": "garage", "gone": "missing"}

	// only meters with an existing circuit count, the current is the highest phase
	loads := site.consumerCircuitLoads([]types.Measurement{
		{Name: "sauna", Power: 1500, Currents: []float64{2, -6, 3}},
		{Name: "fridge", Power: 500},
		{Name: "gone", Power: 9},
		{Name: "free", Power: 9},
	})
	require.Len(t, loads, 2)
	assert.Equal(t, consumerLoad{ref: "sauna", circuit: heat, power: 1500, current: 6}, loads[0])
	assert.Equal(t, api.Circuit(garage), loads[1].circuit)

	assert.NotNil(t, site.ownGridTariff(loads[0]))

	// the outer sauna leaves the home power: 2 kW pv after the rest of home cover the wallbox
	wallbox := &Loadpoint{circuit: garage, chargePower: 2000}
	site.pvPower = 3000
	site.loadpoints = []*Loadpoint{wallbox}
	site.consumerLoads = loads
	assert.InDelta(t, 1, site.loadpointGreenShares(2500)[wallbox], 1e-9)

	// circuits sum the consumers with the loadpoints
	assert.Len(t, site.circuitLoads(), 3)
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
	assert.NotNil(t, site.ownPlannerTariff(own))
	assert.Equal(t, api.TariffTypePriceStatic, site.loadpointPlannerTariff(own).Type())
	assert.Nil(t, site.loadpointRates(own, siteRates))

	// without own tariff the site planner and its rates apply
	assert.Nil(t, site.ownPlannerTariff(plain))
	assert.Equal(t, api.TariffTypePriceForecast, site.loadpointPlannerTariff(plain).Type())
	assert.Equal(t, siteRates, site.loadpointRates(plain, siteRates))

	// the planner proxy follows a reference changed at runtime
	proxy := &loadpointPlanner{site: site, lp: plain}
	assert.Equal(t, api.TariffTypePriceForecast, proxy.Type())
	plain.TariffRef = "heatpump"
	assert.Equal(t, api.TariffTypePriceStatic, proxy.Type())

	// a site planning by CO2 keeps doing so
	site.tariffs.Planner = rateTariff{typ: api.TariffTypeCo2, rates: siteRates}
	assert.Nil(t, site.ownPlannerTariff(own))
	assert.Equal(t, siteRates, site.loadpointRates(own, siteRates))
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
		lp.EXPECT().GetCircuit().Return(nil).AnyTimes()

		assert.Equal(t, tc.active, site.smartCostActive(lp, siteRate), tc.ref)
	}
}
