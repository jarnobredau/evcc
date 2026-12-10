package core

import (
	"encoding/json"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/circuit"
	"github.com/evcc-io/evcc/core/keys"
	"github.com/evcc-io/evcc/core/loadpoint"
	"github.com/evcc-io/evcc/core/metrics"
	"github.com/evcc-io/evcc/tariff"
	"github.com/evcc-io/evcc/util"
	"github.com/evcc-io/evcc/util/config"
	"github.com/jinzhu/now"
	"github.com/samber/lo"
)

// forecastSeries and solarDetails implement BytesMarshaler so MQTT publishes one
// json message per forecast key instead of decomposing every slot into its own
// topic (several thousand messages per update).
type forecastSeries [][]float64

var _ api.BytesMarshaler = (*forecastSeries)(nil)

func (s forecastSeries) MarshalBytes() ([]byte, error) {
	return json.Marshal(s)
}

type solarDetails struct {
	Scale            float64      `json:"scale"`                // trailing percentile solar scale factor, 1 if unscaled
	Today            dailyDetails `json:"today"`                // tomorrow
	Tomorrow         dailyDetails `json:"tomorrow"`             // tomorrow
	DayAfterTomorrow dailyDetails `json:"dayAfterTomorrow"`     // day after tomorrow
	Timeseries       timeseries   `json:"timeseries,omitempty"` // timeseries of forecasted energy
}

var _ api.BytesMarshaler = (*solarDetails)(nil)

func (d solarDetails) MarshalBytes() ([]byte, error) {
	return json.Marshal(d)
}

type dailyDetails struct {
	Yield    float64 `json:"energy"`
	Complete bool    `json:"complete"`
}

// forecastRates publishes rates as [start, end, value] with the timestamps in
// unix seconds. The forecast is the largest payload evcc sends and RFC3339
// timestamps are two thirds of it. Estimates carry a trailing 1.
func forecastRates(rr api.Rates) forecastSeries {
	// keep nil for empty rates: shards are published without omitempty
	if len(rr) == 0 {
		return nil
	}

	return lo.Map(rr, func(r api.Rate, _ int) []float64 {
		res := []float64{float64(r.Start.Unix()), float64(r.End.Unix()), r.Value}
		if r.Estimate {
			res = append(res, 1)
		}
		return res
	})
}

// coveredShare returns the part of the consumption between powerFrom and powerTo that the
// available power covers. The consumption below powerFrom gets the available power first.
func coveredShare(available, powerFrom, powerTo float64) float64 {
	available = math.Max(0, available-powerFrom)

	power := powerTo - powerFrom
	share := math.Min(available, power) / power

	if math.IsNaN(share) {
		if available > 0 {
			share = 1
		} else {
			share = 0
		}
	}

	return share
}

// sourceShares returns the share of the consumption between powerFrom and powerTo that PV covers
// and the share the battery covers. PV comes before the battery, as in the energy attribution.
func (site *Site) sourceShares(powerFrom float64, powerTo float64) (pv, battery float64) {
	state := site.state()
	pvPower := math.Max(0, state.pvPower)

	pv = coveredShare(pvPower, powerFrom, powerTo)
	covered := coveredShare(pvPower+math.Max(0, state.battery.Power), powerFrom, powerTo)

	return pv, covered - pv
}

// autarky returns the share of a consumption covered by PV, directly or via the battery.
// stock is the PV share of the stored energy, an unknown stock counts as PV.
func autarky(pv, battery float64, stock *float64) float64 {
	if stock == nil {
		return pv + battery
	}
	return pv + battery**stock
}

// effectivePrice calculates the real energy price based on self-produced and grid-imported energy.
// Battery energy costs the price of the stored energy, or the feed-in price like PV while that is unknown.
func (site *Site) effectivePrice(gridTariff api.Tariff, pvShare, batteryShare float64, battery *float64) *float64 {
	grid, err := tariff.Now(gridTariff)
	if err != nil {
		return nil
	}

	feedin, err := tariff.Now(site.GetTariff(api.TariffUsageFeedIn))
	if err != nil {
		feedin = 0
	}

	batteryPrice := feedin
	if battery != nil {
		batteryPrice = *battery
	}

	effPrice := grid*(1-pvShare-batteryShare) + feedin*pvShare + batteryPrice*batteryShare
	return &effPrice
}

// loadpointGridTariff returns the loadpoint's own grid tariff, or the site grid tariff if none is set.
func (site *Site) loadpointGridTariff(lp loadpoint.API) api.Tariff {
	if t := site.ownGridTariff(lp); t != nil {
		return t
	}
	return site.GetTariff(api.TariffUsageGrid)
}

// lookupTariff resolves a tariff reference, nil if unset or not available.
// Loadpoints are configured before tariffs, hence references are resolved on use.
// A tariff that failed to start has no type until a retry creates it.
func lookupTariff(ref string) api.Tariff {
	if dev, err := config.Tariffs().ByName(ref); err == nil && dev.Instance() != nil && dev.Instance().Type() != 0 {
		return dev.Instance()
	}
	return nil
}

// tariffCircuit is a circuit that can carry a grid tariff for its loadpoints or hold PV and battery
type tariffCircuit interface {
	GetTariffRef() string
	GetParentRef() string
	HasGeneration() bool
}

// tariffLoad is a loadpoint or consumer meter that can pay its own grid tariff
type tariffLoad interface {
	GetCircuit() api.Circuit
	GetCircuitRef() string
	GetTariffRef() string
}

// loadpointTariffRef returns the load's own tariff reference, else the one of its nearest circuit with a tariff.
// The circuit with PV and battery sits behind its own meter and inherits no tariff from outside.
// Circuits resolve from the stored config, so an edited tariff applies before a restart replaces the running circuits.
func loadpointTariffRef(lp tariffLoad) string {
	if ref := lp.GetTariffRef(); ref != "" {
		return ref
	}
	name := lp.GetCircuitRef()
	for range config.Circuits().Devices() { // bounded, an edit may store a parent loop
		dev, err := config.Circuits().ByName(name)
		if name == "" || err != nil {
			return ""
		}
		tc, ok := dev.Instance().(tariffCircuit)
		if !ok {
			return ""
		}
		if ref := tc.GetTariffRef(); ref != "" || tc.HasGeneration() {
			return ref
		}
		name = tc.GetParentRef()
	}
	return ""
}

// ownGridTariff returns the grid tariff of the load or its circuit, nil if none is set or available.
func (site *Site) ownGridTariff(lp tariffLoad) api.Tariff {
	ref := loadpointTariffRef(lp)
	if ref == "" {
		return nil
	}
	if t := lookupTariff(ref); t != nil {
		site.missingTariffs.Delete(ref)
		return t
	}
	if _, loaded := site.missingTariffs.LoadOrStore(ref, true); !loaded {
		site.log.WARN.Printf("tariff %s not available, using grid tariff", ref)
	}
	return nil
}

// ownPlannerTariff returns the loadpoint's own tariff for planning and smart cost, nil where the site's
// planner tariff applies. A site planning by CO2 keeps doing so, the own price does not matter there.
func (site *Site) ownPlannerTariff(lp loadpoint.API) api.Tariff {
	own := site.ownGridTariff(lp)
	if own == nil {
		return nil
	}
	if planner := site.GetTariff(api.TariffUsagePlanner); planner != nil && planner.Type() == api.TariffTypeCo2 {
		return nil
	}
	return own
}

// loadpointPlannerTariff returns the tariff the loadpoint plans and limits smart cost against
func (site *Site) loadpointPlannerTariff(lp loadpoint.API) api.Tariff {
	if own := site.ownPlannerTariff(lp); own != nil {
		return own
	}
	return site.GetTariff(api.TariffUsagePlanner)
}

// loadpointRates returns the smart cost rates of the loadpoint, the site's planner rates unless it has its own tariff
func (site *Site) loadpointRates(lp loadpoint.API, siteRates api.Rates) api.Rates {
	own := site.ownPlannerTariff(lp)
	if own == nil {
		return siteRates
	}
	rates, err := dynamicRates(own)
	if err != nil {
		site.log.DEBUG.Printf("loadpoint tariff rates: %v", err)
	}
	return rates
}

// loadpointPlanner resolves the loadpoint's planner tariff on every use, the reference can change at runtime
type loadpointPlanner struct {
	site *Site
	lp   loadpoint.API
}

var _ api.Tariff = (*loadpointPlanner)(nil)

func (t *loadpointPlanner) Rates() (api.Rates, error) {
	if tt := t.site.loadpointPlannerTariff(t.lp); tt != nil {
		return tt.Rates()
	}
	return nil, nil
}

func (t *loadpointPlanner) Type() api.TariffType {
	if tt := t.site.loadpointPlannerTariff(t.lp); tt != nil {
		return tt.Type()
	}
	return 0
}

// publishSmartCost publishes the loadpoint's smart cost availability, type and, for an own tariff,
// its rates. Without own rates the UI uses the site's planner forecast.
func (site *Site) publishSmartCost(lp *Loadpoint) {
	t := site.loadpointPlannerTariff(lp)
	lp.publish(keys.SmartCostAvailable, isDynamic(t))

	var typ any
	if t != nil {
		typ = t.Type()
	}
	lp.publish(keys.SmartCostType, typ)

	var rates forecastSeries
	if own := site.ownPlannerTariff(lp); own != nil {
		rates = forecastRates(tariff.Rates(own))
	}
	if !slices.EqualFunc(rates, lp.smartCostRates, slices.Equal) {
		lp.smartCostRates = rates
		lp.publish(keys.SmartCostRates, rates)
	}
}

// siteGenerationCircuit returns the circuit holding PV and battery, nil if none is marked
func siteGenerationCircuit() api.Circuit {
	return lo.FirstOrEmpty(circuit.GenerationCircuits())
}

// meterLevel counts the parent steps from gen, the circuit with PV and battery, to the nearest one containing c,
// the root for devices outside the tree. Without gen, an own grid tariff puts the device in front of the house meter.
func meterLevel(gen, c api.Circuit, ownTariff bool) int {
	if gen == nil {
		return lo.Ternary(ownTariff, 1, 0)
	}

	var outward []api.Circuit
	for g := gen; g != nil; g = g.GetParent() {
		outward = append(outward, g)
	}
	for ; c != nil; c = c.GetParent() {
		if i := slices.Index(outward, c); i >= 0 {
			return i
		}
	}
	return len(outward) - 1
}

// loadpointLevel returns the meter level of a loadpoint or consumer meter, see meterLevel
func (site *Site) loadpointLevel(gen api.Circuit, lp tariffLoad) int {
	return meterLevel(gen, lp.GetCircuit(), gen == nil && site.ownGridTariff(lp) != nil)
}

// sourceShare is the part of a consumption covered by PV and by the battery
type sourceShare struct {
	pv, battery float64
}

// loadpointSourceShares splits the PV and battery power left after nonChargePower between the loadpoints by meter
// level. Home and the circuit with PV and battery come first, each level further out gets what is left.
// Consumer meters in an outer circuit take their level's share, nonChargePower excludes them (innerHomePower).
func (site *Site) loadpointSourceShares(nonChargePower float64) map[loadpoint.API]sourceShare {
	gen := site.genCircuit
	levels := make(map[loadpoint.API]int)
	power := make(map[int]float64)

	for _, lp := range site.activeLoadpoints() {
		level := site.loadpointLevel(gen, lp)
		levels[lp] = level
		power[level] += max(0, lp.GetChargePower())
	}

	for level, p := range site.outerConsumerPower(gen) {
		power[level] += p
	}

	shares := make(map[int]sourceShare, len(power))
	from := max(0, nonChargePower)
	for _, level := range slices.Sorted(maps.Keys(power)) {
		pv, battery := site.sourceShares(from, from+power[level])
		shares[level] = sourceShare{pv, battery}
		from += power[level]
	}

	return lo.MapValues(levels, func(level int, _ loadpoint.API) sourceShare { return shares[level] })
}

// outerConsumerPower returns the power of the consumer meters in an outer circuit by meter level.
// A meter failing too long counts as home again, its held power is only a guess.
func (site *Site) outerConsumerPower(gen api.Circuit) map[int]float64 {
	res := make(map[int]float64)
	for _, c := range site.consumerLoads {
		if c.stale {
			continue
		}
		if level := site.loadpointLevel(gen, c); level > 0 {
			res[level] += c.power
		}
	}
	return res
}

// innerHomePower returns the home power without the consumer meters in an outer circuit
func (site *Site) innerHomePower(homePower float64) float64 {
	return max(0, homePower-lo.Sum(lo.Values(site.outerConsumerPower(site.genCircuit))))
}

// loadpointsShare returns the charging loadpoints' source share weighted by charge power, idle without charging.
// Outer consumers shift the levels, so it can differ from the share of all charge power after nonChargePower.
func (site *Site) loadpointsShare(shares map[loadpoint.API]sourceShare, idle sourceShare) sourceShare {
	var res sourceShare
	var weights float64

	for _, lp := range site.activeLoadpoints() {
		power := max(0, lp.GetChargePower())
		res.pv += shares[lp].pv * power
		res.battery += shares[lp].battery * power
		weights += power
	}

	if weights == 0 {
		return idle
	}

	return sourceShare{res.pv / weights, res.battery / weights}
}

// loadpointsPrice returns the effective price of the charging loadpoints, weighted by their
// charge power. Without charging it is the site price, an average of idle tariffs nobody pays.
func (site *Site) loadpointsPrice(shares map[loadpoint.API]sourceShare, idle sourceShare, battery *float64) *float64 {
	var sum, weights float64

	for _, lp := range site.activeLoadpoints() {
		power := max(0, lp.GetChargePower())
		if power == 0 {
			continue
		}
		if v := site.effectivePrice(site.loadpointGridTariff(lp), shares[lp].pv, shares[lp].battery, battery); v != nil {
			sum += *v * power
			weights += power
		}
	}

	if weights > 0 {
		return new(sum / weights)
	}

	return site.effectivePrice(site.GetTariff(api.TariffUsageGrid), idle.pv, idle.battery, battery)
}

// effectiveCo2 calculates the amount of emitted co2 based on self-produced and grid-imported energy.
// Battery energy carries the CO2 of the stored energy, or none like PV while that is unknown.
func (site *Site) effectiveCo2(pvShare, batteryShare float64, battery *float64) *float64 {
	co2, err := tariff.Now(site.GetTariff(api.TariffUsageCo2))
	if err != nil {
		return nil
	}

	effCo2 := co2 * (1 - pvShare - batteryShare)
	if battery != nil {
		effCo2 += *battery * batteryShare
	}
	return &effCo2
}

func (site *Site) publishTariffs(pvShareHome, batteryShareHome, pvShareLoadpoints, batteryShareLoadpoints float64, shares map[loadpoint.API]sourceShare) {
	battery := site.state().battery
	site.publish(keys.AutarkyHome, autarky(pvShareHome, batteryShareHome, battery.PvShare))
	site.publish(keys.AutarkyLoadpoints, autarky(pvShareLoadpoints, batteryShareLoadpoints, battery.PvShare))

	if v, err := tariff.Now(site.GetTariff(api.TariffUsageGrid)); err == nil {
		site.publish(keys.TariffGrid, v)
	}
	if v, err := tariff.Now(site.GetTariff(api.TariffUsageFeedIn)); err == nil {
		site.publish(keys.TariffFeedIn, v)
	}
	if v, err := tariff.Now(site.GetTariff(api.TariffUsageCo2)); err == nil {
		site.publish(keys.TariffCo2, v)
	}
	if v, err := tariff.Now(site.GetTariff(api.TariffUsageSolar)); err == nil {
		site.publish(keys.TariffSolar, v)
	}
	if v, err := tariff.Now(site.GetTariff(api.TariffUsageTemperature)); err == nil {
		site.publish(keys.TariffTemperature, v)
	}
	if v := site.effectivePrice(site.GetTariff(api.TariffUsageGrid), pvShareHome, batteryShareHome, battery.Price); v != nil {
		site.publish(keys.TariffPriceHome, v)
	}
	if v := site.effectiveCo2(pvShareHome, batteryShareHome, battery.Co2); v != nil {
		site.publish(keys.TariffCo2Home, v)
	}
	if v := site.loadpointsPrice(shares, sourceShare{pvShareLoadpoints, batteryShareLoadpoints}, battery.Price); v != nil {
		site.publish(keys.TariffPriceLoadpoints, v)
	}
	if v := site.effectiveCo2(pvShareLoadpoints, batteryShareLoadpoints, battery.Co2); v != nil {
		site.publish(keys.TariffCo2Loadpoints, v)
	}

	fc := struct {
		Co2         forecastSeries `json:"co2,omitempty"`
		FeedIn      forecastSeries `json:"feedin,omitempty"`
		Grid        forecastSeries `json:"grid,omitempty"`
		Planner     forecastSeries `json:"planner,omitempty"`
		Solar       *solarDetails  `json:"solar,omitempty"`
		Temperature forecastSeries `json:"temperature,omitempty"`
	}{
		Co2:         forecastRates(tariff.Rates(site.GetTariff(api.TariffUsageCo2))),
		FeedIn:      forecastRates(tariff.Rates(site.GetTariff(api.TariffUsageFeedIn))),
		Planner:     forecastRates(tariff.Rates(site.GetTariff(api.TariffUsagePlanner))),
		Grid:        forecastRates(tariff.Rates(site.GetTariff(api.TariffUsageGrid))),
		Temperature: forecastRates(tariff.Rates(site.GetTariff(api.TariffUsageTemperature))),
	}

	// calculate adjusted solar rates
	if solar := tariff.Rates(site.GetTariff(api.TariffUsageSolar)); len(solar) > 0 {
		fc.Solar = new(site.solarDetails(solar))
	}

	site.publish(keys.Forecast, util.NewSharder(keys.Forecast, fc))

	site.persistTariffs()
}

// persistTariffs stores tariff values once per 15min boundary. Like the meter
// collectors it is driven by the update loop, skipping the partial boot slot.
func (site *Site) persistTariffs() {
	slot := time.Now().Truncate(tariff.SlotDuration)

	last := site.tariffSlot
	site.tariffSlot = slot

	// skip repeat ticks within the slot and the partial boot slot
	if last.IsZero() || !slot.After(last) {
		return
	}

	value := func(u api.TariffUsage) *float64 {
		if r, err := tariff.At(site.GetTariff(u), slot); err == nil {
			return &r.Value
		}
		return nil
	}

	if err := metrics.PersistTariffs(slot,
		value(api.TariffUsageGrid),
		value(api.TariffUsageFeedIn),
		value(api.TariffUsageCo2),
		value(api.TariffUsageTemperature),
	); err != nil {
		site.log.ERROR.Printf("persist tariffs: %v", err)
	}

	gen := site.genCircuit
	persist := func(col *metrics.Collector, load tariffLoad) {
		own := site.ownGridTariff(load)
		var price *float64
		if r, err := tariff.At(own, slot); err == nil {
			price = &r.Value
		}

		// loads in the house branch on the site price need no row
		if level := meterLevel(gen, load.GetCircuit(), own != nil); price != nil || level > 0 {
			if err := col.PersistGridTariff(slot, price, level); err != nil {
				site.log.ERROR.Printf("persist load tariff: %v", err)
			}
		}
	}

	for _, lp := range site.activeLoadpoints() {
		if lp.chargeEnergy != nil {
			persist(lp.chargeEnergy, lp)
		}
	}
	for _, c := range site.consumerLoads {
		if col := site.collectors[c.ref]; col != nil {
			persist(col, c)
		}
	}
}

// forecastSlotEnergy is the energy expected in the slot covering now, integrated
// the same way as the published forecast so the persisted history matches the
// curve the UI draws. Beyond the forecast horizon it is zero.
func forecastSlotEnergy(solar api.Rates, now time.Time) float64 {
	slot := now.Truncate(tariff.SlotDuration)
	return solarEnergy(solar, slot, slot.Add(tariff.SlotDuration)) / 1e3
}

func (site *Site) solarDetails(solar api.Rates) solarDetails {
	res := solarDetails{
		Timeseries: solarTimeseries(solar),
	}

	last := solar[len(solar)-1].Start

	bod := now.BeginningOfDay()
	eod := bod.AddDate(0, 0, 1)
	eot := eod.AddDate(0, 0, 1)

	remainingToday := solarEnergy(solar, time.Now(), eod)
	tomorrow := solarEnergy(solar, eod, eot)
	dayAfterTomorrow := solarEnergy(solar, eot, eot.AddDate(0, 0, 1))

	res.Today = dailyDetails{
		Yield:    remainingToday,
		Complete: !last.Before(eod),
	}
	res.Tomorrow = dailyDetails{
		Yield:    tomorrow,
		Complete: !last.Before(eot),
	}
	res.DayAfterTomorrow = dailyDetails{
		Yield:    dayAfterTomorrow,
		Complete: !last.Before(eot.AddDate(0, 0, 1)),
	}

	if err := site.collectors[metrics.Forecast].SetEnergy(forecastSlotEnergy(solar, time.Now())); err != nil {
		site.log.ERROR.Printf("solar forecast collector: %v", err)
	}

	if r, err := tariff.At(site.GetTariff(api.TariffUsageTemperature), time.Now()); err == nil {
		if err := site.collectors[metrics.Temperature].SetSocTemp(r.Value, true); err != nil {
			site.log.ERROR.Printf("temperature collector soc_temp: %v", err)
		}
	}

	res.Scale = site.solarScale()

	return res
}

// effectiveSolarScale returns the solar forecast scale used to adjust the
// optimizer's solar input if forecast adjustment is enabled, 1 otherwise.
func (site *Site) effectiveSolarScale() float64 {
	if !site.GetSolarAdjusted() {
		return 1
	}
	return site.solarScale()
}

const (
	solarScaleWindow     = 30  // trailing window of days to consider
	solarScaleMinSamples = 14  // minimum daily ratios before applying a scale
	solarScalePercentile = 0.5 // percentile of the daily ratio distribution to use
	solarScaleMinEnergy  = 0.5 // kWh, skip days where either side is too small for a meaningful ratio
)

// solarScale computes a scale factor for the solar forecast by sorting the daily
// produced/forecasted solar ratio over a trailing window of completed days and
// picking the value at a configured percentile (window: solarScaleWindow,
// percentile: solarScalePercentile). This captures the installation's systematic
// bias (soiling, shading, model error) instead of a single day's weather noise.
// The current (partial) day is excluded; returns 1 when there is not enough history.
//
// Depends only on completed days, so it's cached instead of recomputed per run.
//
// The result only depends on completed days, so it cannot change within a day. It is
// cached accordingly instead of being recomputed on every optimizer run.
func (site *Site) solarScale() float64 {
	scale, err := site.solarScaleCached()
	if err != nil {
		return 1
	}
	return scale
}

// querySolarScale does the actual metrics query and percentile calculation
// for solarScale, given the current beginning-of-day boundary.
func (site *Site) querySolarScale(bod time.Time) (float64, error) {
	from := bod.AddDate(0, 0, -solarScaleWindow)
	series, err := metrics.QueryEnergy(from, time.Now(), "day", true)
	if err != nil {
		return 0, err
	}

	pv := make(map[string]float64, solarScaleWindow)
	fcst := make(map[string]float64, solarScaleWindow)
	for _, s := range series {
		var m map[string]float64
		switch s.Group {
		case metrics.PV:
			m = pv
		case metrics.Forecast:
			m = fcst
		default:
			continue
		}
		for _, d := range s.Data {
			m[d.Start.Format("2006-01-02")] = d.Energy
		}
	}

	today := bod.Format("2006-01-02")
	ratios := make([]float64, 0, len(fcst))
	for day, f := range fcst {
		// skip today (partial) and dark days where the ratio is noise. The threshold
		// applies to production as well: a near-zero yield against a healthy forecast
		// is a fault (snow, soiling, inverter or metering outage), not a bias that
		// should be projected onto the next solarScaleWindow days.
		if p := pv[day]; day != today && f > solarScaleMinEnergy && p > solarScaleMinEnergy {
			ratios = append(ratios, p/f)
		}
	}

	scale, ok := percentileOf(ratios, solarScalePercentile, solarScaleMinSamples)
	if !ok {
		return 1, nil
	}
	site.log.DEBUG.Printf("solar scale P%.0f over %d days = %.3f", solarScalePercentile*100, len(ratios), scale)
	return scale, nil
}

// percentileOf returns the p-th percentile (0..1) of values by nearest-rank on the
// sorted series, or false when fewer than minSamples are present.
func percentileOf(values []float64, p float64, minSamples int) (float64, bool) {
	if len(values) < minSamples {
		return 0, false
	}
	s := slices.Clone(values)
	slices.Sort(s)
	return s[int(p*float64(len(s)-1))], true
}

func (site *Site) isDynamicTariff(usage api.TariffUsage) bool {
	return isDynamic(site.GetTariff(usage))
}

// isDynamic returns whether the tariff exists and its price varies
func isDynamic(t api.Tariff) bool {
	return t != nil && t.Type() != api.TariffTypePriceStatic
}
