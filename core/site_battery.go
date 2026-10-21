package core

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/keys"
	"github.com/evcc-io/evcc/core/loadpoint"
	"github.com/evcc-io/evcc/core/types"
	"github.com/evcc-io/evcc/hems/hems"
	"github.com/evcc-io/evcc/util"
	"github.com/evcc-io/evcc/util/config"
	"github.com/evcc-io/evcc/util/grid"
)

// batteryLog is the dedicated "battery" log area for solar control and the fast loop,
// so battery lines can be filtered and level-controlled separately from "site".
var batteryLog = util.NewLogger("battery")

// chargeTaperRange is the SoC band (percentage points) before maxSoc in which the
// charge power is linearly tapered down to chargeMinFactor. This mimics the CC/CV
// profile that protects cells from stress near full charge. Some inverters enforce
// this internally; the software taper is a safety net when running in RS485 mode.
const (
	chargeTaperRange = 5.0  // begin tapering this many % below maxSoc
	chargeMinFactor  = 0.25 // taper down to 25% of requested power at maxSoc
	stopRefreshTicks = 10   // re-send stop to an already-stopped battery every N ticks (watchdog heartbeat)
	// batteryTierFraction sizes the tier count off a fraction of each battery's rated
	// charge/discharge power rather than the full rating, so load spreads onto more units
	// earlier (e.g. 2000W onto 2 of 3 at 50%). Spreading covers more phases (single-phase
	// inverters) and runs each unit at a more efficient partial load; the cost is each extra
	// inverter's standby draw. The per-battery power cap stays the full rating, so a unit can
	// still ramp to its limit when others drop out.
	batteryTierFraction = 0.5
)

// computeTier returns the number of batteries to activate given the current power target,
// per-battery rated power, the previously-used tier (for hysteresis), and the number
// of available batteries.
//
// Why tiering?
// Splitting a small target equally across all batteries often results in per-unit
// commands below the inverter's minimum effective power (e.g. Marstek ignores <50 W).
// Tiering uses the minimum number of batteries so each unit stays at or below its
// rated capacity — which also keeps each inverter at a more efficient operating point.
//
// Hysteresis (15% dead band):
// Without hysteresis the tier would flip on every tick when the target hovers near a
// boundary. The dead band means we switch up only when the target clearly exceeds the
// current tier's capacity (×1.15), and switch down only when it clearly falls below
// the previous tier's capacity (×0.85). Jumps of more than one tier skip the dead band
// and respond immediately.
func computeTier(target, maxPerBat float64, currentTier, maxTier int) int {
	if maxPerBat <= 0 || maxTier <= 1 {
		return maxTier
	}

	const hysteresis = 0.15

	// minimum batteries needed so each handles at most maxPerBat
	raw := int(math.Ceil(target / maxPerBat))
	if raw < 1 {
		raw = 1
	}
	if raw > maxTier {
		raw = maxTier
	}

	// first call: jump directly to the correct tier with no hysteresis
	if currentTier == 0 {
		return raw
	}

	diff := raw - currentTier
	if diff > 1 || diff < -1 {
		// large change (>1 tier): respond immediately without waiting for dead band
		return raw
	}

	// single-tier transitions: enforce hysteresis dead band
	if diff == 1 && target > float64(currentTier)*maxPerBat*(1+hysteresis) {
		return currentTier + 1 // clearly above current tier's capacity
	}
	if diff == -1 && target < float64(currentTier-1)*maxPerBat*(1-hysteresis) {
		return currentTier - 1 // clearly below previous tier's capacity
	}
	return currentTier
}

func batteryModeModified(mode api.BatteryMode) bool {
	return mode != api.BatteryUnknown && mode != api.BatteryNormal
}

func (site *Site) batteryConfigured() bool {
	return len(site.batteryMeters) > 0
}

func (site *Site) hasBatteryControl() bool {
	for _, dev := range site.batteryMeters {
		meter := dev.Instance()

		if api.HasCap[api.BatteryController](meter) {
			return true
		}
	}

	return false
}

// setBatteryMode sets the battery mode
func (site *Site) setBatteryMode(batMode api.BatteryMode) {
	site.batteryMode = batMode
	site.publish(keys.BatteryMode, batMode)
}

// SetBatteryMode sets the battery mode
func (site *Site) SetBatteryMode(batMode api.BatteryMode) {
	site.Lock()
	defer site.Unlock()

	batteryLog.DEBUG.Println("set battery mode:", batMode)

	if site.batteryMode != batMode {
		site.setBatteryMode(batMode)
	}

	if site.batteryModeExternal == api.BatteryUnknown {
		site.batteryModeExternalTimer = time.Time{}
	}
}

// fromTo reports whether the battery is entering, holding or leaving mode m:
// either m is requested, or nothing is requested and the battery is already in m.
func (site *Site) fromTo(requested, m api.BatteryMode) bool {
	return requested == m || requested == api.BatteryUnknown && site.batteryMode == m
}

// updateBatteryMode applies the required battery mode and reports whether load managed grid charging started
func (site *Site) updateBatteryMode(batteryGridChargeActive, batteryGridDischargeActive bool, rate api.Rate) bool {
	site.expireBatteryModeExternal()

	previous := site.batteryMode
	batteryMode := site.requiredBatteryMode(batteryGridChargeActive, batteryGridDischargeActive, rate)

	// put battery into holddischarge mode when charging is active and HEMS dimmed
	if dimmed := hems.Dimmed(site.hems); site.fromTo(batteryMode, api.BatteryCharge) && dimmed != nil && *dimmed {
		batteryLog.DEBUG.Println("battery mode: HEMS dimmed")
		batteryMode = api.BatteryHoldDischarge
	}

	// stop discharging to grid when HEMS curtailed production, but keep self-consumption
	if curtailed := hems.Curtailed(site.hems); site.fromTo(batteryMode, api.BatteryDischarge) && curtailed != nil && *curtailed {
		batteryLog.DEBUG.Println("battery mode: HEMS curtailed")
		batteryMode = api.BatteryNormal
	}

	// load management: don't start grid charging without headroom, stop it when the circuit is over limit
	if site.fromTo(batteryMode, api.BatteryCharge) && site.batteryChargeExceedsCircuit() {
		batteryMode = api.BatteryHoldDischarge
	}

	applied := maps.Clone(site.batteryModeApplied)

	// called every cycle, even without a new mode, to validate max soc / min soc reserve and to repeat failed writes
	if err := site.applyBatteryMode(batteryMode); err != nil {
		batteryLog.ERROR.Println("battery mode:", err)
	}

	// store the requested mode even on error: applyBatteryMode tracks failed batteries and repeats the write
	if batteryMode != api.BatteryUnknown {
		site.SetBatteryMode(batteryMode)
	}

	// a pending battery starts charging later than the site mode changes
	started := previous != api.BatteryCharge || slices.ContainsFunc(site.batteryMeters, func(dev config.Device[api.Meter]) bool {
		name := dev.Config().Name
		return site.batteryModeApplied[name] == api.BatteryCharge && applied[name] != api.BatteryCharge
	})

	return site.batteryCircuitManaged() && site.batteryMode == api.BatteryCharge && started
}

// updateBatterySolarPower refreshes the fast loop's snapshot (SoC/limits/caps + config).
// The fast loop owns all power decisions off fresh grid/battery readings. When solar
// control is off - or a higher-precedence mode overrides it (grid charge, external/API
// control) - the snapshot is cleared so the fast loop parks and mode-based control owns
// the battery. Split out of updateBatteryMode so the refresh happens after the loadpoint
// headroom decision in Site.update (see the battery-priority comment there).
func (site *Site) updateBatterySolarPower(batteryGridChargeActive bool, rate api.Rate) {
	extMode := site.GetBatteryModeExternal()
	site.Lock()
	extModeReset := extMode == api.BatteryUnknown && !site.batteryModeExternalTimer.IsZero()
	site.Unlock()
	overridden := batteryGridChargeActive || extMode != api.BatteryUnknown || extModeReset
	if site.batterySolarControl && !overridden {
		site.buildBatterySnapshot(rate)
	} else {
		site.batteryPlanMu.Lock()
		// Switching solar control fully off: the last active battery still holds the setpoint
		// the fast loop commanded (Normal mode only flips the mode register, not the power
		// register), so stop every battery once before parking. Under batteryPlanMu the fast
		// tick can't run concurrently, so the fast loop stays the sole power writer. When a
		// higher-precedence controller takes over instead (grid charge, external) it re-commands
		// power every tick, so leave the setpoint to it rather than fighting with a stop.
		if snap := site.batterySnapshot; snap != nil && !overridden {
			if site.batteryStopped == nil {
				site.batteryStopped = make(map[string]int)
			}
			site.stopBatteries(fastEntriesAll(snap))
			site.batteryChargeActive, site.batteryDischargeActive = nil, nil
			site.batteryChargeTier, site.batteryDischargeTier = 0, 0
			site.batteryFastDirection = batteryPlanIdle
		}
		site.batterySnapshot = nil
		site.batteryPlanMu.Unlock()
	}
}

// buildBatterySnapshot reads the slow-moving per-battery state (SoC, limits, power caps) and
// the current config, then publishes a snapshot for the fast loop under batteryPlanMu. It
// commands no power and chooses no direction - those are the fast loop's job.
func (site *Site) buildBatterySnapshot(rate api.Rate) {
	// loadpointPower covers both EV chargers and heating loadpoints (heat pumps) - either
	// can draw real power the battery shouldn't unconditionally absorb, and both already
	// expose the same generic status/mode/plan accessors used below.
	var loadpointPower, loadpointPowerFast, boostPower float64
	for _, lp := range site.loadpoints {
		p := lp.GetChargePower()

		// active battery boost: the user explicitly wants the battery drained into
		// this loadpoint (down to the boost soc limit), so the fast loop covers it even
		// below bufferSoc / with discharge control. It is therefore NOT part of the
		// excluded power. boostHold (limit reached) stops pushing, so treat it as off.
		if b := lp.GetBatteryBoost(); b != boostDisabled && b != boostHold {
			boostPower += p
			continue
		}

		loadpointPower += p
		if lp.GetStatus() != api.StatusA && lp.IsFastChargingActive() {
			loadpointPowerFast += p
		}
	}

	// auto-disable calibration charge once aggregate SoC reaches 100 %
	if site.batteryCalibrationCharge && site.battery.Soc >= 100 {
		site.Lock()
		site.batteryCalibrationCharge = false
		site.Unlock()
		site.publish(keys.BatteryCalibrationCharge, false)
		batteryLog.DEBUG.Printf("battery calibration charge complete (soc %.0f%%)", site.battery.Soc)
	}

	// charge ignores residualPower below prioritySoc (the energy-balance surplus already
	// does); discharge excludes fast/planned loadpoint power (or all of it below bufferSoc)
	residual := site.GetResidualPower()
	chargeOffset := 0.0
	if site.battery.Soc >= site.prioritySoc {
		chargeOffset = residual
	}
	// boosting loadpoints are already excluded from loadpointPower/loadpointPowerFast above,
	// so the battery covers them; the boost soc floor is enforced loadpoint-side (boostHold,
	// #31922) and the fast loop's own minSoc fail-closed remains the hard floor.
	var dischargeExcluded float64
	if site.dischargeControlActive(rate) {
		dischargeExcluded = loadpointPowerFast
	} else if !(site.bufferSoc > 0 && site.battery.Soc > site.bufferSoc) {
		dischargeExcluded = loadpointPower
	}

	snap := &batterySnapshot{
		enabled:           true,
		pool:              site.batterySolarPool,
		tiering:           site.batterySolarTiering,
		sticky:            site.batterySolarSticky,
		tapering:          site.batterySolarTapering,
		chargeAllowed:     site.batterySolarChargeAllowed,
		dischargeAllowed:  site.batterySolarDischargeAllowed || site.batteryHighLoadProtectionActive(),
		calibration:       site.batteryCalibrationCharge,
		chargeOffset:      chargeOffset,
		dischargeOffset:   residual,
		dischargeExcluded: dischargeExcluded,
		threshold:         standbyPower + site.batteryControlDeadBand,
		created:           time.Now(),
	}

	for _, dev := range site.batteryMeters {
		ctrl, ok := api.Cap[api.BatteryPowerController](dev.Instance())
		if !ok {
			continue
		}
		e := batterySnapEntry{ctrl: ctrl, meter: dev.Instance(), name: dev.Config().Name}
		if bat, ok := api.Cap[api.Battery](dev.Instance()); ok {
			if soc, err := bat.Soc(); err == nil {
				e.soc, e.socOK = soc, true
			}
		}
		if limiter, ok := api.Cap[api.BatterySocLimiter](dev.Instance()); ok {
			if minSoc, maxSoc, err := limiter.GetSocLimits(); err == nil {
				e.hasSocLimit = true
				e.minSoc, e.maxSoc = minSoc, maxSoc
			} else {
				batteryLog.ERROR.Printf("battery %s soc limits: %v", dev.Config().Name, err)
			}
		}
		if limiter, ok := api.Cap[api.BatteryPowerLimiter](dev.Instance()); ok {
			if chargeCap, dischargeCap, err := limiter.GetPowerLimits(); err == nil {
				e.chargeCap, e.dischargeCap = chargeCap, dischargeCap
			} else {
				batteryLog.ERROR.Printf("battery %s power limits: %v", dev.Config().Name, err)
			}
		}
		snap.batteries = append(snap.batteries, e)
	}

	site.batteryPlanMu.Lock()
	site.batterySnapshot = snap
	site.batteryPlanMu.Unlock()

	batteryLog.TRACE.Printf("battery snapshot: %d batteries soc=%.0f%% chargeOff=%.0fW dischargeOff=%.0fW excl=%.0fW boost=%.0fW threshold=%.0fW",
		len(snap.batteries), site.battery.Soc, chargeOffset, residual, dischargeExcluded, boostPower, snap.threshold)
}

// batteryHighLoadProtectionActive reports whether the battery should be allowed to discharge
// to relieve the site's root circuit, overriding batterySolarDischargeAllowed when it is off.
// It piggybacks on the existing load-management circuit (the one the user already sized to
// their main fuse) rather than introducing a second, separate limit: true once the circuit's
// worst measured phase current is at or above its configured max current.
//
// This is intentionally the same "worst of three phases vs. one limit" model core/circuit
// already uses (see Circuit.updateMeters), not a genuinely per-phase one, and a global rather
// than a per-battery check: a single-phase battery only actually relieves the overloaded phase
// when it happens to be wired to it, which isn't tracked anywhere today. A future per-phase
// version would need each battery's wired phase before this check could target it specifically.
func (site *Site) batteryHighLoadProtectionActive() bool {
	if !site.batteryHighLoadProtection || site.circuit == nil || !site.circuit.HasMeter() {
		return false
	}
	maxCurrent := site.circuit.GetMaxCurrent()
	return maxCurrent > 0 && site.circuit.GetMaxPhaseCurrent() >= maxCurrent
}

// requiredBatteryMode determines required battery mode based on grid charge/discharge and rate
func (site *Site) requiredBatteryMode(batteryGridChargeActive, batteryGridDischargeActive bool, rate api.Rate) api.BatteryMode {
	var res api.BatteryMode
	batMode := site.GetBatteryMode()

	// mode and timer as one snapshot, a concurrent call sets both
	site.RLock()
	extMode := site.batteryModeExternal
	extModeReset := extMode == api.BatteryUnknown && !site.batteryModeExternalTimer.IsZero()
	site.RUnlock()

	keepUnlessModified := func(s api.BatteryMode) api.BatteryMode {
		return map[bool]api.BatteryMode{false: s, true: api.BatteryUnknown}[batMode == s]
	}

	switch {
	case !site.batteryConfigured():
		res = api.BatteryUnknown
	case extModeReset:
		// require normal mode to leave external control
		res = api.BatteryNormal
	case extMode != api.BatteryUnknown:
		// require external mode only once
		if extMode != batMode {
			res = extMode
		}
	case site.Automatic() && site.unmodelledCharging(rate):
		// the suggestion ignores loads the optimizer cannot model as storage;
		// grid charging cannot drain the battery into them, so only charge passes
		if mode, ok := site.batterySuggestionMode(); ok && mode == api.BatteryCharge {
			res = keepUnlessModified(mode)
		} else {
			res = keepUnlessModified(api.BatteryHoldDischarge)
		}
	case site.Automatic():
		// optimizer decides, replacing grid charge limit and discharge control
		if mode, ok := site.batterySuggestionMode(); ok {
			res = keepUnlessModified(mode)
		} else if batteryModeModified(batMode) {
			// no suggestion: release the battery
			res = api.BatteryNormal
		}
	case batteryGridChargeActive:
		// independent limits (buy vs feed-in rate) can both be active at once;
		// charge wins to avoid buying and immediately selling
		if batteryGridDischargeActive && batMode != api.BatteryCharge {
			batteryLog.WARN.Println("battery mode: grid charge and grid discharge both active, charge takes priority")
		}
		res = keepUnlessModified(api.BatteryCharge)
	case site.dischargeControlActive(rate) || (batteryGridDischargeActive && site.evFastChargingActive()):
		// holddischarge wins over feed-in discharge; fast charging holds even without
		// batteryDischargeControl, selling while an EV fast-charges is worse
		res = keepUnlessModified(api.BatteryHoldDischarge)
	case site.batterySolarControl:
		// fork solar control: keep RS485 enabled (HoldDischarge) so the fast loop owns power
		// every tick. Normal mode would disable RS485 between ticks and hand control back to
		// the inverter. Takes precedence over the upstream grid-discharge mode, an
		// incompatible whole-battery "sell" mode.
		res = keepUnlessModified(api.BatteryHoldDischarge)
	case batteryGridDischargeActive:
		res = keepUnlessModified(api.BatteryDischarge)
	case batteryModeModified(batMode):
		res = api.BatteryNormal
	}

	return res
}

// unmodelledCharging reports a loadpoint charging at full power that the battery
// suggestion does not account for: a heater, a vehicle the request cannot model
// (see vehicleModelled), or min soc charging while only the
// battery is automatic. Like dischargeControlActive this includes charging on the
// smart cost limit, which is what keeps such a loadpoint running at cheap prices.
func (site *Site) unmodelledCharging(rate api.Rate) bool {
	for _, lp := range site.activeLoadpoints() {
		if lp.optimizerControlled() || lp.fixedDemandModelled() {
			continue
		}

		if lp.GetStatus() == api.StatusC && (site.smartCostActive(lp, rate) || lp.IsFastChargingActive()) {
			return true
		}
	}

	return false
}

// batterySuggestionMode returns the optimizer's mode for the first controllable battery.
// TODO apply per battery once the site tracks more than a single battery mode
func (site *Site) batterySuggestionMode() (api.BatteryMode, bool) {
	for _, dev := range site.batteryMeters {
		if dev == nil {
			continue
		}

		s := site.suggestion(batteryKey(dev.Config().Name), site.GetBatteryMode().String())
		if s == nil {
			continue
		}

		mode, err := api.BatteryModeString(s.Action)
		if err != nil {
			// unknown action, release the battery
			site.log.DEBUG.Printf("battery %s: cannot apply suggestion %s", deviceTitleOrName(dev), s.Action)
			return api.BatteryNormal, true
		}

		return mode, true
	}

	return api.BatteryUnknown, false
}

// batteryChargeExceedsCircuit reports whether grid charging exceeds the root circuit's limits: starting needs
// headroom for the batteries' charge limits, charging stops when over limit
func (site *Site) batteryChargeExceedsCircuit() bool {
	if !site.batteryCircuitManaged() {
		return false
	}

	maxPower, power := site.circuit.EffectiveMaxPower(), site.circuit.GetChargePower()
	maxCurrent, current := site.circuit.GetMaxCurrent(), site.circuit.GetMaxPhaseCurrent()
	if maxPower > 0 && power > maxPower || maxCurrent > 0 && current > maxCurrent {
		site.log.DEBUG.Printf("battery mode: circuit over limit (%.0fW/%.0fW, %.3gA/%.3gA), no charging", power, maxPower, current, maxCurrent)
		return true
	}

	// charging batteries are part of the measured power, pending ones are checked individually when applying the mode
	if site.batteryMode == api.BatteryCharge {
		return false
	}

	chargePower, err := site.batteryGridChargePower()
	if err != nil {
		site.log.ERROR.Printf("battery mode: don't start charging: %v", err)
		return true
	}

	return !site.batteryChargeHeadroom(chargePower)
}

// batteryChargeHeadroom reports whether the root circuit has headroom to start charging with the given power
func (site *Site) batteryChargeHeadroom(chargePower float64) bool {
	if chargePower == 0 {
		return true
	}

	// the circuit also takes over the load the batteries cover until they start charging
	chargePower += max(0, site.state().battery.Power)

	// a loadpoint switching phases pauses and resumes at a different current, measured headroom is not available
	for _, lp := range site.activeLoadpoints() {
		if !lp.phaseSwitchCompleted() {
			site.log.DEBUG.Printf("battery mode: %s switching phases, don't start charging", lp.GetTitle())
			return false
		}
	}

	if available := site.circuit.ValidatePower(0, chargePower); available < chargePower {
		site.log.DEBUG.Printf("battery mode: circuit headroom %.0fW < %.0fW, don't start charging", available, chargePower)
		return false
	}

	// assumes three-phase charging, battery phases are unknown
	chargeCurrent := grid.PowerToCurrent(chargePower, 3)
	if available := site.circuit.ValidateCurrent(0, chargeCurrent); available < chargeCurrent {
		site.log.DEBUG.Printf("battery mode: circuit headroom %.3gA < %.3gA, don't start charging", available, chargeCurrent)
		return false
	}

	return true
}

// batteryCircuitManaged reports whether the root circuit sees the battery: a meterless circuit sums loadpoints only.
// Grid charging is only managed if a controllable battery is not exempt: the batteries share one mode,
// so an exempt battery is held like the others then, but needs no headroom to start.
func (site *Site) batteryCircuitManaged() bool {
	return site.circuit != nil && site.circuit.HasMeter() && slices.ContainsFunc(site.batteryMeters, func(dev config.Device[api.Meter]) bool {
		meter := dev.Instance()
		return api.HasCap[api.BatteryController](meter) && !batteryGridChargeExempt(meter)
	})
}

// batteryGridChargeExempt reports whether the battery's inverter limits its own grid import
func batteryGridChargeExempt(meter api.Meter) bool {
	e, ok := api.Cap[api.BatteryGridChargeExempt](meter)
	return ok && e.GridChargeExempt()
}

// batteryGridChargePower returns the summed grid charge power of the batteries, error if any is unknown
func (site *Site) batteryGridChargePower() (float64, error) {
	var res float64
	for _, dev := range site.batteryMeters {
		power, err := batteryDeviceGridChargePower(dev)
		if err != nil {
			return 0, err
		}
		res += power
	}

	return res, nil
}

// batteryDeviceGridChargePower returns the grid charge power if configured, otherwise the charge power limit.
// It is zero for a battery that is exempt or cannot be grid charged.
func batteryDeviceGridChargePower(dev config.Device[api.Meter]) (float64, error) {
	meter := dev.Instance()

	if ctrl, ok := api.Cap[api.BatteryController](meter); !ok || !slices.Contains(ctrl.BatteryModes(), api.BatteryCharge) || batteryGridChargeExempt(meter) {
		return 0, nil
	}

	var power float64
	var err error
	source := "charge power"
	if gcl, ok := api.Cap[api.BatteryGridChargeLimiter](meter); ok {
		source = "grid charge power"
		power, err = gcl.GetGridChargePower()
	} else if bpl, ok := api.Cap[api.BatteryPowerLimiter](meter); ok {
		power, _, err = bpl.GetPowerLimits()
	}

	if err != nil {
		return 0, fmt.Errorf("battery %s %s: %w", deviceTitleOrName(dev), source, err)
	}
	if power <= 0 {
		return 0, fmt.Errorf("battery %s %s unknown", deviceTitleOrName(dev), source)
	}

	return power, nil
}

// batterySocLimitReached reports whether the battery has reached the soc bound
// that should stop the requested mode: the max soc when charging, or the min
// soc reserve when discharging to grid. A configured limit of 0 disables the
// respective check (max is also disabled at 100).
func (site *Site) batterySocLimitReached(dev config.Device[api.Meter], m types.Measurement, discharge bool) (bool, error) {
	// Calibration charge bypasses the maxSoc limit so the battery charges to 100 %;
	// the min-soc reserve on discharge is never bypassed.
	if !discharge && site.batteryCalibrationCharge {
		return false, nil
	}

	if _, ok := api.Cap[api.BatterySocLimiter](dev.Instance()); !ok {
		return false, nil
	}

	if m.Soc == nil || m.MinSoc == nil || m.MaxSoc == nil {
		return false, errors.New("battery soc or soc limits not available")
	}

	soc, minSoc, maxSoc := *m.Soc, *m.MinSoc, *m.MaxSoc

	if discharge {
		if minSoc > 0 && soc <= minSoc {
			batteryLog.DEBUG.Printf("battery %s: reserve soc reached (%.0f <= %.0f)", deviceTitleOrName(dev), soc, minSoc)
			return true, nil
		}
		return false, nil
	}

	if maxSoc > 0 && maxSoc < 100 && soc >= maxSoc {
		batteryLog.DEBUG.Printf("battery %s: limit soc reached (%.0f >= %.0f)", deviceTitleOrName(dev), soc, maxSoc)
		return true, nil
	}

	return false, nil
}

// batteryModeFallbacks lists the modes applied instead of an unsupported mode, most to least aligned with its intent
var batteryModeFallbacks = map[api.BatteryMode][]api.BatteryMode{
	api.BatteryCharge:        {api.BatteryHoldDischarge, api.BatteryNormal}, // keep the energy while grid power is cheap
	api.BatteryDischarge:     {api.BatteryHoldCharge, api.BatteryNormal},    // don't store pv, feed the house instead
	api.BatteryHoldDischarge: {api.BatteryNormal},
	api.BatteryHoldCharge:    {api.BatteryNormal},
}

// supportedBatteryMode returns the requested mode if supported, otherwise the first supported fallback or unknown
func supportedBatteryMode(supported []api.BatteryMode, mode api.BatteryMode) api.BatteryMode {
	for _, m := range append([]api.BatteryMode{mode}, batteryModeFallbacks[mode]...) {
		if slices.Contains(supported, m) {
			return m
		}
	}
	return api.BatteryUnknown
}

// batteryDevicePending reports whether the battery still needs the requested mode: the last write failed,
// its soc was not available or it waits for circuit headroom
func (site *Site) batteryDevicePending(dev config.Device[api.Meter]) bool {
	mode, ok := site.batteryModeApplied[dev.Config().Name]
	return ok && mode == api.BatteryUnknown
}

// batteryModePending reports whether any battery is pending
func (site *Site) batteryModePending() bool {
	return slices.ContainsFunc(site.batteryMeters, site.batteryDevicePending)
}

// revertBatteryMode returns the batteries to normal mode. A pending battery may still be in
// a modified mode although normal mode is already requested.
func (site *Site) revertBatteryMode() {
	if !batteryModeModified(site.GetBatteryMode()) && !site.batteryModePending() {
		return
	}

	if err := site.applyBatteryMode(api.BatteryNormal); err != nil {
		site.log.ERROR.Println("battery mode:", err)
	}
}

// applyBatteryMode applies the mode to each battery. A failed write may still have reached the battery,
// so its mode is unknown. It stays pending and the requested mode is written again on the next call.
//
// A battery that reached the soc bound of the requested mode is held instead:
// the max soc when charging, the min soc reserve when discharging to grid. This
// is decided per device, so one battery reaching its bound does not force the
// others into holddischarge.
//
// A pending battery that starts charging later than the others needs circuit headroom.
// It is held and stays pending until then, without affecting the batteries already charging.
func (site *Site) applyBatteryMode(mode api.BatteryMode) error {
	fromToCharge := site.fromTo(mode, api.BatteryCharge)
	fromToDischarge := site.fromTo(mode, api.BatteryDischarge)

	if site.batteryModeApplied == nil {
		site.batteryModeApplied = make(map[string]api.BatteryMode)
	}

	devices := site.state().battery.Devices

	var errs []error
	var startPower float64 // charge power of the pending batteries started in this cycle
	for i, dev := range site.batteryMeters {
		meter := dev.Instance()

		batCtrl, ok := api.Cap[api.BatteryController](meter)
		if !ok {
			continue
		}

		// per-device mode so one battery reaching its soc bound does not affect the others
		name := dev.Config().Name
		deviceMode := mode
		if mode == api.BatteryUnknown && site.batteryDevicePending(dev) {
			deviceMode = site.batteryMode
		}

		// hold at the soc bound of the requested mode (max soc for charge, min soc reserve for grid discharge)
		if (fromToCharge || fromToDischarge) && deviceMode != api.BatteryHoldDischarge {
			var m types.Measurement
			if i < len(devices) {
				m = devices[i]
			}

			hold, err := site.batterySocLimitReached(dev, m, fromToDischarge)
			if err != nil && !errors.Is(err, api.ErrNotAvailable) {
				errs = append(errs, err)
				if deviceMode != api.BatteryUnknown && deviceMode != site.batteryModeApplied[name] {
					site.batteryModeApplied[name] = api.BatteryUnknown
				}
				continue
			}
			if hold {
				deviceMode = api.BatteryHoldDischarge
			}
		}

		if deviceMode == api.BatteryUnknown {
			continue
		}

		// headroom was checked for all batteries if charging is requested anew, a full battery needs none
		var waiting bool
		if mode == api.BatteryUnknown && deviceMode == api.BatteryCharge && site.batteryCircuitManaged() {
			power, err := batteryDeviceGridChargePower(dev)
			if err != nil {
				errs = append(errs, err)
			}

			if err == nil && site.batteryChargeHeadroom(startPower+power) {
				startPower += power
			} else {
				waiting = true
				deviceMode = api.BatteryHoldDischarge
			}
		}

		// an unsupported mode falls back to the closest supported one instead of leaving the battery in the mode applied before
		applyMode := supportedBatteryMode(batCtrl.BatteryModes(), deviceMode)
		if applyMode == api.BatteryUnknown {
			batteryLog.DEBUG.Printf("battery %s does not support mode: %s", deviceTitleOrName(dev), deviceMode)
			continue
		}

		// don't re-apply the mode the battery is already in
		if applyMode == site.batteryModeApplied[name] {
			continue
		}

		if applyMode != deviceMode {
			site.log.WARN.Printf("battery %s does not support mode %s, using %s", deviceTitleOrName(dev), deviceMode, applyMode)
		}
		deviceMode = applyMode

		if err := batCtrl.SetBatteryMode(deviceMode); err != nil {
			if !errors.Is(err, api.ErrNotAvailable) {
				errs = append(errs, fmt.Errorf("battery %s: %w", deviceTitleOrName(dev), err))
				site.batteryModeApplied[name] = api.BatteryUnknown
			} else if site.batteryDevicePending(dev) {
				// don't repeat a rejected mode
				delete(site.batteryModeApplied, name)
			}
			continue
		}

		// a waiting battery stays pending
		if !waiting {
			site.batteryModeApplied[name] = deviceMode
		}
		batteryLog.DEBUG.Printf("set battery %s mode: %s", deviceTitleOrName(dev), deviceMode)
	}

	return errors.Join(errs...)
}

func (site *Site) tariffRates(usage api.TariffUsage) (api.Rates, error) {
	tariff := site.GetTariff(usage)
	if tariff == nil || tariff.Type() == api.TariffTypePriceStatic {
		return nil, nil
	}

	return tariff.Rates()
}

// smartCostActive reports whether the loadpoint charges on its smart cost limit.
// The limit only acts in smart mode (see Loadpoint.Update), other modes ignore it.
func (site *Site) smartCostActive(lp loadpoint.API, rate api.Rate) bool {
	if lp.GetMode() != api.ModeSmart {
		return false
	}
	limit := lp.GetSmartCostLimit()
	return limit != nil && !rate.IsZero() && rate.Value <= *limit
}

func (site *Site) batteryGridChargeActive(rate api.Rate) bool {
	limit := site.GetBatteryGridChargeLimit()
	return limit != nil && !rate.IsZero() && rate.Value <= *limit
}

// batteryGridDischargeActive reports whether the feed-in rate has reached the
// grid discharge limit; the opt-in gates both this and the optimizer's planning
func (site *Site) batteryGridDischargeActive(rate api.Rate) bool {
	if !site.GetBatteryGridDischarge() {
		return false
	}

	limit := site.GetBatteryGridDischargeLimit()
	return limit != nil && !rate.IsZero() && rate.Value >= *limit
}

func (site *Site) dischargeControlActive(rate api.Rate) bool {
	if !site.GetBatteryDischargeControl() {
		return false
	}

	for _, lp := range site.activeLoadpoints() {
		// fast/plan charging: car must be connected (StatusB+) but StatusC not required
		// so phase negotiation / ramp-up transitions don't momentarily re-enable discharge
		if lp.GetStatus() != api.StatusA && lp.IsFastChargingActive() {
			return true
		}
		// smart cost: only prevent discharge when current is actually flowing
		if lp.GetStatus() == api.StatusC && site.smartCostActive(lp, rate) {
			return true
		}
	}

	return false
}

// evFastChargingActive reports whether any loadpoint is fast charging,
// regardless of the batteryDischargeControl opt-in
func (site *Site) evFastChargingActive() bool {
	for _, lp := range site.activeLoadpoints() {
		if lp.GetStatus() == api.StatusC && lp.IsFastChargingActive() {
			return true
		}
	}

	return false
}
