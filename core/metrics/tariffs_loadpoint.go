package metrics

import (
	"slices"
	"sort"
	"time"

	"github.com/evcc-io/evcc/db"
	"github.com/evcc-io/evcc/tariff"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// loadpointTariff is a loadpoint's own grid price and meter level in a 15min slot. Without a
// row the loadpoint sits in the house branch and pays the slot's site grid price.
type loadpointTariff struct {
	Timestamp int64    `gorm:"column:ts;primaryKey;autoIncrement:false"`
	Meter     int      `gorm:"column:meter;primaryKey;autoIncrement:false"`
	Grid      *float64 `gorm:"column:grid"`
	Level     *int     `gorm:"column:level"` // nil for rows from before levels were stored
}

func (loadpointTariff) TableName() string {
	return "tariffs_loadpoints"
}

func init() {
	db.Register(func(_ *gorm.DB) error {
		return db.Instance.AutoMigrate(new(loadpointTariff))
	})
}

// PersistGridTariff stores the loadpoint's own grid price, nil for the site price, and its meter
// level at the given 15min boundary. Level 0 is the circuit with PV and battery.
func (c *Collector) PersistGridTariff(ts time.Time, price *float64, level int) error {
	return writeDays(ts, ts.Add(tariff.SlotDuration), func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&loadpointTariff{
			Timestamp: ts.Unix(),
			Meter:     c.entity.Id,
			Grid:      price,
			Level:     &level,
		}).Error
	})
}

// lpSlot is a loadpoint's own grid price and meter level in a slot
type lpSlot struct {
	grid  *float64 // nil for the site grid price
	level int      // circuit steps outside the circuit with PV and battery
}

// loadpointSlots returns the loadpoints' own grid prices and levels in [from,to) by slot and entity
func loadpointSlots(from, to time.Time) (map[int64]map[int]lpSlot, error) {
	var rows []loadpointTariff
	if err := db.Instance.Where("ts >= ? AND ts < ?", from.Unix(), to.Unix()).Find(&rows).Error; err != nil {
		return nil, err
	}

	res := make(map[int64]map[int]lpSlot)
	for _, r := range rows {
		if res[r.Timestamp] == nil {
			res[r.Timestamp] = make(map[int]lpSlot)
		}
		ls := lpSlot{grid: r.Grid}
		switch {
		case r.Level != nil:
			ls.level = *r.Level
		case r.Grid != nil:
			// older rows only exist for own prices, which sat in front of the house meter
			ls.level = 1
		}
		res[r.Timestamp][r.Meter] = ls
	}

	return res, nil
}

// gridCostDeltas returns per slot what the grid import costs on top of the site
// grid price where loadpoints have their own price. Nil without such prices.
func gridCostDeltas(from, to time.Time) (map[int64]float64, error) {
	var count int64
	if err := db.Instance.Model(new(loadpointTariff)).Where("ts >= ? AND ts < ? AND grid IS NOT NULL", from.Unix(), to.Unix()).Limit(1).Count(&count).Error; err != nil || count == 0 {
		return nil, err
	}

	acc, slots, perSlot, prices, err := loadSlots(from, to, batStock{})
	if err != nil {
		return nil, err
	}

	res := make(map[int64]float64)
	for _, s := range slots {
		if d := acc.addSlot(s, perSlot[s.Ts], prices[s.Ts]); d != 0 {
			res[s.Ts] = d
		}
	}

	return res, nil
}

// applyGridCostDeltas moves the loadpoints' own prices into the grid import cost
// of the buckets. The grid entity with the most import in a bucket carries it.
func applyGridCostDeltas(sums []energySum, buckets [][2]int64, perSlot bool) error {
	if len(sums) == 0 || len(buckets) == 0 {
		return nil
	}

	var grids []int
	if err := db.Instance.Model(new(entity)).Where(`"group" = ?`, Grid).Pluck("id", &grids).Error; err != nil || len(grids) == 0 {
		return err
	}

	deltas, err := gridCostDeltas(time.Unix(buckets[0][0], 0), time.Unix(buckets[len(buckets)-1][1], 0))
	if err != nil || len(deltas) == 0 {
		return err
	}

	// bucket start of a slot, buckets are sorted and disjoint
	start := func(ts int64) (int64, bool) {
		if perSlot {
			return ts, true
		}
		i := sort.Search(len(buckets), func(i int) bool { return buckets[i][1] > ts })
		if i < len(buckets) && ts >= buckets[i][0] {
			return buckets[i][0], true
		}
		return 0, false
	}

	carrier := make(map[int64]*energySum)
	for i := range sums {
		s := &sums[i]
		if !slices.Contains(grids, s.Meter) || s.Cost == nil {
			continue
		}
		if c := carrier[s.Start]; c == nil || s.Energy > c.Energy {
			carrier[s.Start] = s
		}
	}

	for ts, d := range deltas {
		if b, ok := start(ts); ok {
			if c := carrier[b]; c != nil {
				*c.Cost += d
			}
		}
	}

	return nil
}
