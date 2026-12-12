package settings

import (
	"errors"
	"fmt"
	"slices"

	"github.com/evcc-io/evcc/db"
	"github.com/evcc-io/evcc/util"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// SetDurableFlag commits a recovery marker before exposing it to readers.
// Clearing the flag removes the marker.
func SetDurableFlag(key string, active bool) error {
	mu.Lock()
	defer mu.Unlock()

	idx := slices.IndexFunc(settings, equal(key))
	if !active && idx < 0 {
		return nil
	}
	if db.Instance == nil {
		return errors.New("recovery requires a file-backed database")
	}

	flag := setting{Key: key, Value: "true"}
	err := db.Instance.Connection(func(conn *gorm.DB) error {
		// SQLite's synchronous setting is per connection, outside the write transaction.
		conn = conn.Session(&gorm.Session{NewDB: true})
		var file, journal string
		if err := conn.Raw("SELECT file FROM pragma_database_list WHERE name = 'main'").Row().Scan(&file); err != nil {
			return err
		}
		if file == "" {
			return errors.New("recovery requires a file-backed database")
		}
		if err := conn.Raw("PRAGMA journal_mode").Row().Scan(&journal); err != nil {
			return err
		}
		if journal == "off" || journal == "memory" {
			return errors.New("recovery requires a persistent journal")
		}
		var previous int
		if err := conn.Raw("PRAGMA synchronous").Row().Scan(&previous); err != nil {
			return err
		}
		if previous < 2 {
			if err := conn.Exec("PRAGMA synchronous = FULL").Error; err != nil {
				return err
			}
			defer func() {
				// The committed marker must stay visible even if restoring the connection setting fails.
				if err := conn.Exec(fmt.Sprintf("PRAGMA synchronous = %d", previous)).Error; err != nil {
					util.NewLogger("db").ERROR.Println("restore SQLite synchronous setting:", err)
				}
			}()
		}

		if active {
			return conn.Clauses(clause.OnConflict{UpdateAll: true}).Create(&flag).Error
		}
		return conn.Delete(&flag).Error
	})
	if err != nil {
		return err
	}

	switch {
	case !active:
		settings = slices.Delete(settings, idx, idx+1)
	case idx < 0:
		settings = append(settings, flag)
	default:
		settings[idx] = flag
	}
	return nil
}
