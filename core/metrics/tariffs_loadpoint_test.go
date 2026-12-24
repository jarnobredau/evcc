package metrics

import (
	"testing"
	"time"

	"github.com/evcc-io/evcc/db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadpointGridPrice(t *testing.T) {
	require.NoError(t, db.NewInstance("sqlite", ":memory:"))
	require.NoError(t, SetupSchema())

	entities := make(map[string]entity)
	for _, group := range []string{PV, Grid, Home, Loadpoint} {
		e := entity{Name: group, Group: group}
		require.NoError(t, db.Instance.FirstOrCreate(&e, entity{Name: group}).Error)
		entities[group] = e
	}

	base := time.Date(2026, 9, 1, 12, 0, 0, 0, time.Now().Location())
	slot := func(i int) time.Time { return base.Add(time.Duration(i) * 15 * time.Minute) }
	price := func(v float64) *float64 { return &v }

	// slot 0: pv covers home, the heat pump runs from the grid at its own price
	require.NoError(t, persist(entities[PV], slot(0), 1, 0, nil, false))
	require.NoError(t, persist(entities[Home], slot(0), 1, 0, nil, false))
	require.NoError(t, persist(entities[Loadpoint], slot(0), 2, 0, nil, false))
	require.NoError(t, persist(entities[Grid], slot(0), 2, 0, nil, false))
	require.NoError(t, PersistTariffs(slot(0), price(0.35), price(0.07), nil, nil))
	require.NoError(t, (&Collector{entity: entities[Loadpoint]}).PersistGridTariff(slot(0), price(0.23), 1))

	// slot 1: no own price persisted, the site price applies
	require.NoError(t, persist(entities[Home], slot(1), 1, 0, nil, false))
	require.NoError(t, persist(entities[Loadpoint], slot(1), 1, 0, nil, false))
	require.NoError(t, persist(entities[Grid], slot(1), 2, 0, nil, false))
	require.NoError(t, PersistTariffs(slot(1), price(0.35), price(0.07), nil, nil))

	res, err := QueryFlow(slot(0), slot(2))
	require.NoError(t, err)

	flow := func(from, to string) Flow {
		for _, f := range res.Flows {
			if f.From == from && f.To == to {
				return f
			}
		}
		return Flow{}
	}

	// heat pump: 2 kWh at 0.23 plus 1 kWh at 0.35
	assert.InDelta(t, 2*0.23+1*0.35, flow(Grid, Loadpoint).Cost, 1e-9)
	// house: pv at the feed-in price, then 1 kWh grid at 0.35
	assert.InDelta(t, 1*0.35, flow(Grid, Home).Cost, 1e-9)
	assert.InDelta(t, 1*0.07, flow(PV, Home).Cost, 1e-9)

	// grid import cost follows the split
	require.NotNil(t, res.Cost)
	assert.InDelta(t, 2*0.23+1*0.35+1*0.35, res.Cost.Import, 1e-9)
	// savings reference: the heat pump's 2 kWh at 0.23 instead of 0.35, out of 5 kWh consumption
	assert.InDelta(t, 0.35+2*(0.23-0.35)/5, res.Cost.AvgGrid, 1e-9)

	// per entity
	for _, e := range res.Entities {
		if e.Group == Loadpoint {
			assert.InDelta(t, 2*0.23+1*0.35, e.Flows[0].Cost, 1e-9)
		}
	}

	// grid chart, per slot and per bucket
	gridCost := func(agg string) float64 {
		series, err := QueryEnergy(slot(0), slot(2), agg, false)
		require.NoError(t, err)
		var res float64
		for _, s := range series {
			for _, d := range s.Data {
				if s.Group == Grid && d.Cost != nil {
					res += *d.Cost
				}
			}
		}
		return res
	}
	for _, agg := range []string{"15m", "hour"} {
		assert.InDelta(t, 2*0.23+2*0.35, gridCost(agg), 1e-9, agg)
	}
}

// a loadpoint with an own tariff is compared with that tariff's average, not the site's
func TestOwnPriceReference(t *testing.T) {
	for _, tc := range []struct {
		own      [2]float64
		expAvg   float64
		expSaved float64
	}{
		{[2]float64{0.2, 0.2}, 0.2, 0},   // constant own tariff, a swinging site tariff saves nothing
		{[2]float64{0.1, 0.3}, 0.2, 0.1}, // charging in the cheaper own slot is load shifting
	} {
		require.NoError(t, db.NewInstance("sqlite", ":memory:"))
		require.NoError(t, SetupSchema())

		entities := make(map[string]entity)
		for _, group := range []string{Grid, Home, Loadpoint} {
			e := entity{Name: group, Group: group}
			require.NoError(t, db.Instance.FirstOrCreate(&e, entity{Name: group}).Error)
			entities[group] = e
		}

		base := time.Date(2026, 9, 1, 12, 0, 0, 0, time.Now().Location())
		for i, site := range []float64{0.1, 0.5} {
			ts := base.Add(time.Duration(i) * 15 * time.Minute)
			energy := float64(1 - i) // the heat pump runs in the first slot only
			require.NoError(t, persist(entities[Grid], ts, energy, 0, nil, false))
			require.NoError(t, persist(entities[Home], ts, 0, 0, nil, false))
			require.NoError(t, persist(entities[Loadpoint], ts, energy, 0, nil, false))
			require.NoError(t, PersistTariffs(ts, &site, nil, nil, nil))
			require.NoError(t, (&Collector{entity: entities[Loadpoint]}).PersistGridTariff(ts, new(tc.own[i]), 0))
		}

		res, err := QueryFlow(base, base.Add(30*time.Minute))
		require.NoError(t, err)
		require.NotNil(t, res.Cost)
		assert.InDelta(t, tc.expAvg, res.Cost.AvgGrid, 1e-9, "own %v", tc.own)
		assert.InDelta(t, tc.expSaved, res.Cost.AvgGrid*1-tc.own[0], 1e-9, "own %v", tc.own)
	}
}

// an own tariff's price counts on idle days too, also once they are rolled up
func TestOwnPriceReferenceRollup(t *testing.T) {
	require.NoError(t, db.NewInstance("sqlite", ":memory:"))
	require.NoError(t, SetupSchema())

	entities := make(map[string]entity)
	for _, group := range []string{Grid, Home, Loadpoint} {
		e := entity{Name: group, Group: group}
		require.NoError(t, db.Instance.FirstOrCreate(&e, entity{Name: group}).Error)
		entities[group] = e
	}

	from := time.Date(2026, 9, 1, 0, 0, 0, 0, time.Now().Location())
	for day, own := range []float64{0.15, 0.35} {
		ts := from.AddDate(0, 0, day).Add(12 * time.Hour)
		energy := float64(1 - day) // charging on the cheap day only
		require.NoError(t, persist(entities[Grid], ts, energy, 0, nil, false))
		require.NoError(t, persist(entities[Home], ts, 0, 0, nil, false))
		require.NoError(t, persist(entities[Loadpoint], ts, energy, 0, nil, false))
		require.NoError(t, PersistTariffs(ts, new(0.3), nil, nil, nil))
		require.NoError(t, (&Collector{entity: entities[Loadpoint]}).PersistGridTariff(ts, &own, 0))
	}

	to := from.AddDate(0, 0, 2)
	avg := func() float64 {
		res, err := QueryFlow(from, to)
		require.NoError(t, err)
		require.NotNil(t, res.Cost)
		return res.Cost.AvgGrid
	}
	require.InDelta(t, 0.25, avg(), 1e-9)

	require.NoError(t, rollupDays(to.AddDate(0, 0, 1)))
	require.Len(t, rolled(t), 2)
	assert.InDelta(t, 0.25, avg(), 1e-9)
}

func testEntity(t *testing.T, group, name string) entity {
	t.Helper()
	e := entity{Name: name, Group: group, Title: name}
	require.NoError(t, db.Instance.FirstOrCreate(&e, entity{Name: name}).Error)
	return e
}

func findFlow(res FlowResult, from, to string) Flow {
	for _, f := range res.Flows {
		if f.From == from && f.To == to {
			return f
		}
	}
	return Flow{}
}

func flowsByTitle(res FlowResult) map[string]EntityFlows {
	byTitle := make(map[string]EntityFlows)
	for _, e := range res.Entities {
		byTitle[e.Title] = e
	}
	return byTitle
}

func TestLoadpointLevelsByCircuit(t *testing.T) {
	require.NoError(t, db.NewInstance("sqlite", ":memory:"))
	require.NoError(t, SetupSchema())

	pv, grid, home := testEntity(t, PV, PV), testEntity(t, Grid, Grid), testEntity(t, Home, Home)
	inner, outer, legacy := testEntity(t, Loadpoint, "inner"), testEntity(t, Loadpoint, "outer"), testEntity(t, Loadpoint, "legacy")

	slot := time.Date(2026, 9, 1, 12, 0, 0, 0, time.Now().Location())

	// pv covers home and two loadpoints: the inner one, then the outer one on the site price, the legacy
	// row with an own price but no level counts as outer and is served last
	require.NoError(t, persist(pv, slot, 3, 0, nil, false))
	require.NoError(t, persist(home, slot, 1, 0, nil, false))
	require.NoError(t, persist(inner, slot, 1, 0, nil, false))
	require.NoError(t, persist(outer, slot, 1, 0, nil, false))
	require.NoError(t, persist(legacy, slot, 1, 0, nil, false))
	require.NoError(t, persist(grid, slot, 1, 0, nil, false))
	require.NoError(t, PersistTariffs(slot, new(0.35), new(0.07), nil, nil))
	require.NoError(t, (&Collector{entity: outer}).PersistGridTariff(slot, nil, 1))
	require.NoError(t, db.Instance.Create(&loadpointTariff{Timestamp: slot.Unix(), Meter: legacy.Id, Grid: new(0.23)}).Error)

	res, err := QueryFlow(slot, slot.Add(15*time.Minute))
	require.NoError(t, err)
	byTitle := flowsByTitle(res)

	require.Len(t, byTitle["inner"].Flows, 1)
	assert.Equal(t, PV, byTitle["inner"].Flows[0].From)

	// the outer loadpoint and the legacy one share the last pv kWh and the grid kWh
	for _, name := range []string{"outer", "legacy"} {
		require.Len(t, byTitle[name].Flows, 2, name)
	}

	// legacy pays its own price for its half of the grid kWh, outer the site price
	require.NotNil(t, res.Cost)
	assert.InDelta(t, 0.5*0.23+0.5*0.35, res.Cost.Import, 1e-9)

	// deleting the grid prices keeps the levels
	_, err = DeleteTariffs(slot, slot.Add(15*time.Minute), "grid")
	require.NoError(t, err)
	res, err = QueryFlow(slot, slot.Add(15*time.Minute))
	require.NoError(t, err)
	byTitle = flowsByTitle(res)
	require.Len(t, byTitle["inner"].Flows, 1)
	assert.Equal(t, PV, byTitle["inner"].Flows[0].From)
}

func TestConsumerLevelsByCircuit(t *testing.T) {
	require.NoError(t, db.NewInstance("sqlite", ":memory:"))
	require.NoError(t, SetupSchema())

	pv, grid, home := testEntity(t, PV, PV), testEntity(t, Grid, Grid), testEntity(t, Home, Home)
	wallbox, sauna := testEntity(t, Loadpoint, "wallbox"), testEntity(t, Consumer, "sauna")

	slot := time.Date(2026, 9, 1, 12, 0, 0, 0, time.Now().Location())
	price := func(v float64) *float64 { return &v }

	// home includes the sauna in an outer circuit: pv serves the rest of home, then the
	// wallbox inside, the sauna behind the outer meter gets grid at its circuit price
	require.NoError(t, persist(pv, slot, 2, 0, nil, false))
	require.NoError(t, persist(home, slot, 2, 0, nil, false))
	require.NoError(t, persist(wallbox, slot, 1, 0, nil, false))
	require.NoError(t, persist(sauna, slot, 1, 0, nil, false))
	require.NoError(t, persist(grid, slot, 1, 0, nil, false))
	require.NoError(t, PersistTariffs(slot, price(0.35), price(0.07), nil, nil))
	require.NoError(t, (&Collector{entity: sauna}).PersistGridTariff(slot, price(0.23), 1))

	res, err := QueryFlow(slot, slot.Add(15*time.Minute))
	require.NoError(t, err)
	byTitle := flowsByTitle(res)

	require.Len(t, byTitle["wallbox"].Flows, 1)
	assert.Equal(t, PV, byTitle["wallbox"].Flows[0].From)
	require.Len(t, byTitle["sauna"].Flows, 1)
	assert.Equal(t, Grid, byTitle["sauna"].Flows[0].From)

	require.NotNil(t, res.Cost)
	assert.InDelta(t, 0.23, res.Cost.Import, 1e-9)

	// the home and loadpoint flows follow the levels and carry the sauna's own price
	assert.InDelta(t, 1, findFlow(res, PV, Loadpoint).Energy, 1e-9)
	assert.InDelta(t, 1, findFlow(res, Grid, Home).Energy, 1e-9)
	var cost float64
	for _, f := range res.Flows {
		if f.To == Home || f.To == Loadpoint {
			cost += f.Cost
		}
	}
	assert.InDelta(t, 2*0.07+0.23, cost, 1e-9)
	assert.InDelta(t, 0.35-0.12/3, res.Cost.AvgGrid, 1e-9)
}

// overlapping consumer meters with an own price never price more energy than home took from the grid
func TestOverlappingConsumersOwnPrice(t *testing.T) {
	for _, own := range []float64{0.05, -0.05} {
		require.NoError(t, db.NewInstance("sqlite", ":memory:"))
		require.NoError(t, SetupSchema())

		grid, home := testEntity(t, Grid, Grid), testEntity(t, Home, Home)
		a, b := testEntity(t, Consumer, "a"), testEntity(t, Consumer, "b")

		slot := time.Date(2026, 9, 1, 12, 0, 0, 0, time.Now().Location())
		require.NoError(t, persist(grid, slot, 0.5, 0, nil, false))
		require.NoError(t, persist(home, slot, 0.5, 0, nil, false))
		require.NoError(t, persist(a, slot, 0.4, 0, nil, false))
		require.NoError(t, persist(b, slot, 0.4, 0, nil, false))
		require.NoError(t, PersistTariffs(slot, new(0.2), nil, nil, nil))
		for _, e := range []entity{a, b} {
			require.NoError(t, (&Collector{entity: e}).PersistGridTariff(slot, new(own), 0))
		}

		res, err := QueryFlow(slot, slot.Add(15*time.Minute))
		require.NoError(t, err)
		require.NotNil(t, res.Cost)
		assert.InDelta(t, 0.5*own, res.Cost.Import, 1e-9, "own %v", own)
		assert.InDelta(t, 0.5*own, findFlow(res, Grid, Home).Cost, 1e-9, "own %v", own)

		// each consumer on its own pays its own price
		byTitle := flowsByTitle(res)
		assert.InDelta(t, 0.4*own, byTitle["a"].Flows[0].Cost, 1e-9, "own %v", own)
	}
}

func TestOuterConsumerAfterBattery(t *testing.T) {
	require.NoError(t, db.NewInstance("sqlite", ":memory:"))
	require.NoError(t, SetupSchema())

	pv, grid, battery, home := testEntity(t, PV, PV), testEntity(t, Grid, Grid), testEntity(t, Battery, Battery), testEntity(t, Home, Home)
	wallbox, sauna := testEntity(t, Loadpoint, "wallbox"), testEntity(t, Consumer, "sauna")

	slot := time.Date(2026, 9, 1, 12, 0, 0, 0, time.Now().Location())

	// the battery inside charges from pv, the sauna and the wallbox outside get grid
	require.NoError(t, persist(pv, slot, 1, 0, nil, false))
	require.NoError(t, persist(battery, slot, 1, 0, nil, false))
	require.NoError(t, persist(home, slot, 1, 0, nil, false))
	require.NoError(t, persist(sauna, slot, 1, 0, nil, false))
	require.NoError(t, persist(wallbox, slot, 1, 0, nil, false))
	require.NoError(t, persist(grid, slot, 2, 0, nil, false))
	require.NoError(t, PersistTariffs(slot, new(0.35), new(0.07), nil, nil))
	for _, e := range []entity{sauna, wallbox} {
		require.NoError(t, (&Collector{entity: e}).PersistGridTariff(slot, new(0.23), 1))
	}

	res, err := QueryFlow(slot, slot.Add(15*time.Minute))
	require.NoError(t, err)
	assert.InDelta(t, 1, findFlow(res, PV, Battery).Energy, 1e-9)
	require.NotNil(t, res.Cost)
	assert.InDelta(t, 2*0.23, res.Cost.Import, 1e-9)

	stock, err := stockAt(slot.Add(15 * time.Minute))
	require.NoError(t, err)
	assert.InDelta(t, 0.9, stock.Pv, 1e-9)
}

func TestSplitSink(t *testing.T) {
	// own energy first, scaled to the covered part of the metered energy
	res := splitSink([3]float64{1, 0, 0.5}, map[int]float64{0: 1, 1: 1})
	assert.Equal(t, [3]float64{0.75, 0, 0}, res[0])
	assert.Equal(t, [3]float64{0.25, 0, 0.5}, res[1])

	// inner loadpoints beyond the own energy take grid
	res = splitSink([3]float64{0.5, 0.5, 1}, map[int]float64{0: 1.5, 1: 0.5})
	assert.Equal(t, [3]float64{0.5, 0.5, 0.5}, res[0])
	assert.Equal(t, [3]float64{0, 0, 0.5}, res[1])

	// three levels, the outermost gets grid only
	res = splitSink([3]float64{1, 1, 1}, map[int]float64{0: 1, 1: 1, 2: 1})
	assert.Equal(t, [3]float64{1, 0, 0}, res[0])
	assert.Equal(t, [3]float64{0, 1, 0}, res[1])
	assert.Equal(t, [3]float64{0, 0, 1}, res[2])

	// nothing metered
	assert.Empty(t, splitSink([3]float64{}, nil))
}
