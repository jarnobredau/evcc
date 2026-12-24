package meter

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/db/settings"
	"github.com/evcc-io/evcc/util/request"
)

const batteryOverridePrefix = "battery.override."

// a getter without match returns the entire response instead of the device identity
var batteryOverrideID = regexp.MustCompile(`^[\w.:-]+$`)

type persistentBatteryController struct {
	api.BatteryController
	idG func() (string, error) // identity of the device holding the override
	mu  sync.Mutex
	key string
}

// overrideKey returns the settings key of the device's override. The identity is read once.
func (c *persistentBatteryController) overrideKey() (string, error) {
	if c.key == "" {
		id, err := c.idG()
		if err != nil {
			return "", fmt.Errorf("battery identity: %w", err)
		}
		if !batteryOverrideID.MatchString(id) {
			return "", errors.New("battery identity: invalid response")
		}
		c.key = batteryOverridePrefix + id
	}
	return c.key, nil
}

func (c *persistentBatteryController) SetBatteryMode(mode api.BatteryMode) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if mode == api.BatteryNormal {
		return c.release()
	}

	key, err := c.overrideKey()
	if err != nil {
		return err
	}

	owned, _ := settings.Bool(key)

	// Record ownership before sending: the gateway may apply a command even if the request times out.
	if err := settings.SetDurableFlag(key, true); err != nil {
		return fmt.Errorf("persist battery override: %w", err)
	}

	if err := c.BatteryController.SetBatteryMode(mode); err != nil {
		// a refused command leaves nothing to release
		if !owned && requestRefused(err) {
			err = errors.Join(err, settings.SetDurableFlag(key, false))
		}
		return err
	}

	return nil
}

func (c *persistentBatteryController) release() error {
	if err := c.BatteryController.SetBatteryMode(api.BatteryNormal); err != nil {
		return err
	}

	if !batteryOverrideExists() {
		return nil
	}

	key, err := c.overrideKey()
	if err != nil {
		return err
	}
	return settings.SetDurableFlag(key, false)
}

func (c *persistentBatteryController) RestoreBatteryMode() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	// don't query the device if there is nothing to release
	if !batteryOverrideExists() {
		return nil
	}

	key, err := c.overrideKey()
	if err != nil {
		return err
	}
	if owned, _ := settings.Bool(key); !owned {
		return nil
	}
	return c.release()
}

// batteryOverrideExists reports whether any device has an override to release
func batteryOverrideExists() bool {
	for _, s := range settings.All() {
		if strings.HasPrefix(s.Key, batteryOverridePrefix) {
			return true
		}
	}
	return false
}

// requestRefused reports whether the device definitely did not execute the request
func requestRefused(err error) bool {
	se, ok := errors.AsType[*request.StatusError](err)
	return ok && slices.Contains([]int{
		http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed,
	}, se.StatusCode())
}
