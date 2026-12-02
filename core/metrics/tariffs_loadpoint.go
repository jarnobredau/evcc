package metrics

import (
	"slices"
	"time"

	"github.com/evcc-io/evcc/db"
	"github.com/evcc-io/evcc/tariff"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// loadpointTariff is a loadpoint's own grid price in a 15min slot. Without a
// row the loadpoint's grid energy is priced at the slot's site grid price.
type loadpointTariff struct {
	Timestamp int64   `gorm:"column:ts;primaryKey;autoIncrement:false"`
	Meter     int     `gorm:"column:meter;primaryKey;autoIncrement:false"`
	Grid      float64 `gorm:"column:grid"`
}

func (loadpointTariff) TableName() string {
	return "tariffs_loadpoints"
}

func init() {
	db.Register(func(_ *gorm.DB) error {
		return db.Instance.AutoMigrate(new(loadpointTariff))
	})
}

// PersistGridTariff stores the loadpoint's own grid price at the given 15min boundary
func (c *Collector) PersistGridTariff(ts time.Time, price float64) error {
	return writeDays(ts, ts.Add(tariff.SlotDuration), func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&loadpointTariff{
			Timestamp: ts.Unix(),
			Meter:     c.entity.Id,
			Grid:      price,
		}).Error
	})
}

// loadpointPrices returns the loadpoints' own grid prices in [from,to) by slot and entity
func loadpointPrices(from, to time.Time) (map[int64]map[int]float64, error) {
	var rows []loadpointTariff
	if err := db.Instance.Where("ts >= ? AND ts < ?", from.Unix(), to.Unix()).Find(&rows).Error; err != nil {
		return nil, err
	}

	res := make(map[int64]map[int]float64)
	for _, r := range rows {
		if res[r.Timestamp] == nil {
			res[r.Timestamp] = make(map[int]float64)
		}
		res[r.Timestamp][r.Meter] = r.Grid
	}

	return res, nil
}

// gridCostDeltas returns per slot what the grid import costs on top of the site
// grid price where loadpoints have their own price. Nil without such prices.
func gridCostDeltas(from, to time.Time) (map[int64]float64, error) {
	var count int64
	if err := db.Instance.Model(new(loadpointTariff)).Where("ts >= ? AND ts < ?", from.Unix(), to.Unix()).Limit(1).Count(&count).Error; err != nil || count == 0 {
		return nil, err
	}

	acc, slots, perSlot, prices, err := loadSlots(from, to)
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

	// bucket start of a slot
	start := func(ts int64) (int64, bool) {
		if perSlot {
			return ts, true
		}
		for _, b := range buckets {
			if ts >= b[0] && ts < b[1] {
				return b[0], true
			}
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
