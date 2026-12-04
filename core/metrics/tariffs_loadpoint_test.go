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
	require.NoError(t, (&Collector{entity: entities[Loadpoint]}).PersistGridTariff(slot(0), 0.23))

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
	series, err := QueryEnergy(slot(0), slot(2), "15m", false)
	require.NoError(t, err)
	var gridCost float64
	for _, s := range series {
		for _, d := range s.Data {
			if s.Group == Grid && d.Cost != nil {
				gridCost += *d.Cost
			}
		}
	}
	assert.InDelta(t, 2*0.23+2*0.35, gridCost, 1e-9)

	series, err = QueryEnergy(slot(0), slot(2), "hour", false)
	require.NoError(t, err)
	gridCost = 0
	for _, s := range series {
		for _, d := range s.Data {
			if s.Group == Grid && d.Cost != nil {
				gridCost += *d.Cost
			}
		}
	}
	assert.InDelta(t, 2*0.23+2*0.35, gridCost, 1e-9)
}
