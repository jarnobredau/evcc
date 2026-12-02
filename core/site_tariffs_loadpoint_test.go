package core

import (
	"testing"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/tariff"
	"github.com/evcc-io/evcc/util"
	"github.com/evcc-io/evcc/util/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func TestMarkTariffMissing(t *testing.T) {
	site := new(Site)

	// reported once while missing, again after it was available in between
	assert.True(t, site.markTariffMissing("db:1", true))
	assert.False(t, site.markTariffMissing("db:1", true))
	assert.False(t, site.markTariffMissing("db:1", false))
	assert.True(t, site.markTariffMissing("db:1", true))
}
