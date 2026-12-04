package meter

import (
	"errors"
	"fmt"
	"sync"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/db"
	"github.com/evcc-io/evcc/db/settings"
)

type persistentBatteryController struct {
	api.BatteryController
	key string
	mu  sync.Mutex
}

func (c *persistentBatteryController) SetBatteryMode(mode api.BatteryMode) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.setBatteryMode(mode)
}

func (c *persistentBatteryController) setBatteryMode(mode api.BatteryMode) error {
	if mode != api.BatteryNormal {
		if db.Instance == nil {
			return errors.New("battery mode recovery requires a database")
		}
		// Record ownership before sending: the gateway may apply a command even if the request times out.
		settings.SetBool(c.key, true)
		if err := settings.Persist(); err != nil {
			return fmt.Errorf("persist battery override: %w", err)
		}
	}

	if err := c.BatteryController.SetBatteryMode(mode); err != nil {
		return err
	}
	if mode == api.BatteryNormal {
		return settings.Delete(c.key)
	}
	return nil
}

func (c *persistentBatteryController) RestoreBatteryMode() (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	owned, err := settings.Bool(c.key)
	if errors.Is(err, settings.ErrNotFound) || err == nil && !owned {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	err = c.setBatteryMode(api.BatteryNormal)
	return err == nil, err
}
