package core

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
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
	// sitePower is not yet known at this point in the cycle (see updateBatterySolarPower)
	// and unused by the mode decision below, so 0 is a safe placeholder
	batteryMode := site.requiredBatteryMode(batteryGridChargeActive, batteryGridDischargeActive, rate, 0)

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

// updateBatterySolarPower drives watt-level power setters on capable battery meters
// once this tick's site power is known. Split out of updateBatteryMode because the
// fresh site power is only available after updatePower runs, which itself must run
// after updateBatteryMode decides whether the loadpoint keeps this tick's headroom
// (see the battery-priority comment in Site.update).
func (site *Site) updateBatterySolarPower(rate api.Rate, sitePower float64, sitePowerValid bool) {
	if !site.batterySolarControl {
		return
	}

	// skip on failed meter read: a zero sitePower would be mistaken for "balanced" and
	// stop all batteries for a tick — holding the last setpoints is the safe behavior.
	if sitePowerValid {
		site.applyBatterySolarPower(rate, sitePower)
	} else {
		// Holding the last setpoints would keep a discharging battery running
		// with no min-soc re-check. Enforce the hard floor instead so a stuck
		// meter read can never drain the pack below min.
		batteryLog.DEBUG.Println("solar power: skipping tick, site power unavailable")
		site.enforceBatteryMinSoc()
	}
}

// enforceBatteryMinSoc is the hard discharge floor. It runs on every tick where
// the normal solar control loop does not (e.g. site power unavailable),
// guaranteeing that no battery discharges below its configured minimum soc
// regardless of meter or read failures. Charging is left untouched so solar can
// still recover the pack. SoC that cannot be read fails closed (discharge
// stopped).
func (site *Site) enforceBatteryMinSoc() {
	for _, dev := range site.batteryMeters {
		ctrl, ok := api.Cap[api.BatteryPowerController](dev.Instance())
		if !ok {
			continue
		}

		atFloor := true // fail closed: unknown soc → stop discharge
		if bat, hasBat := api.Cap[api.Battery](dev.Instance()); hasBat {
			if soc, err := bat.Soc(); err == nil {
				var minSoc float64
				if limiter, hasLimiter := api.Cap[api.BatterySocLimiter](dev.Instance()); hasLimiter {
					minSoc, _, _ = limiter.GetSocLimits()
				}
				atFloor = soc <= minSoc
			}
		}

		if atFloor {
			if err := ctrl.SetBatteryDischargePower(0); err != nil {
				batteryLog.ERROR.Printf("battery min-soc floor: %v", err)
			}
		}
	}
}

// applyBatterySolarPower calls SetBatteryChargePower / SetBatteryDischargePower on each battery
// meter that implements BatteryPowerController, proportional to the solar surplus or deficit.
func (site *Site) applyBatterySolarPower(rate api.Rate, sitePower float64) {
	// serialize against the fast loop and publish the control plan for it on exit;
	// paths that don't fill the plan leave it idle, which parks the fast loop
	site.batteryPlanMu.Lock()
	defer site.batteryPlanMu.Unlock()

	// seed the fast loop's meter consistency guard from this tick's readings so the
	// first fast tick after the plan swap is guarded as well
	plan := &batteryControlPlan{
		created:   time.Now(),
		lastWrite: time.Now(),
		lastGrid:  site.gridPower,
		lastBatt:  site.battery.Power,
		lastValid: true,
	}
	var planWrote bool
	defer func() {
		// carry the heartbeat reference over plan swaps when this tick didn't write
		if old := site.batteryPlan; old != nil && !planWrote && plan.direction == old.direction {
			plan.lastWrite = old.lastWrite
		}
		site.batteryPlan = plan
		site.batteryLastDirection = plan.direction
	}()

	// Single-writer: while the fast loop is active it owns the power values of
	// already-active batteries. The main loop only issues power commands on
	// activation (battery was stopped), direction change, or swap handling -
	// re-commanding steady-state batteries from the main loop's meter snapshot
	// injects sampling-skew phantoms that the fast loop then has to correct.
	fastLoopActive := site.gridMeter != nil

	// measured per-battery power for seeding plan.total of write-skipped batteries
	devPower := make(map[string]float64, len(site.batteryMeters))
	if len(site.battery.Devices) == len(site.batteryMeters) {
		for i, dev := range site.batteryMeters {
			devPower[dev.Config().Name] = site.battery.Devices[i].Power
		}
	}

	var evPower, evPowerFast float64
	for _, lp := range site.loadpoints {
		if !lp.IsHeating() {
			p := lp.GetChargePower()
			evPower += p
			if lp.GetStatus() != api.StatusA && lp.IsFastChargingActive() {
				evPowerFast += p
			}
		}
	}
	// When battery has priority (soc below threshold), use the raw grid reading as the
	// surplus signal so the battery charges from actual solar export regardless of the
	// sitePower adjustment that throttles loadpoints. In normal mode sitePower is used
	// directly (negative = exporting = surplus available for battery).
	// Auto-disable calibration charge once aggregate SoC reaches 100 %.
	// If the battery BMS never reports exactly 100 %, the toggle can be turned off manually.
	if site.batteryCalibrationCharge && site.battery.Soc >= 100 {
		site.Lock()
		site.batteryCalibrationCharge = false
		site.Unlock()
		site.publish(keys.BatteryCalibrationCharge, false)
		batteryLog.DEBUG.Printf("battery calibration charge complete (soc %.0f%%)", site.battery.Soc)
	}

	surplus := -sitePower // positive = exporting (solar surplus)
	if site.battery.Soc < site.prioritySoc {
		// Derive true solar surplus via energy balance, independent of battery sign
		// convention (standard: positive=charging, or inverted: negative=charging):
		//   pvPower - housePower - EV = -(batteryPower + gridPower)
		// Converges to the correct setpoint within 1-2 ticks for all battery states.
		surplus = -(site.battery.Power + site.gridPower)
	}

	type entry struct {
		ctrl api.BatteryPowerController
		dev  config.Device[api.Meter]
	}

	// collect all capable controllers
	var all []entry
	for _, dev := range site.batteryMeters {
		if ctrl, ok := api.Cap[api.BatteryPowerController](dev.Instance()); ok {
			all = append(all, entry{ctrl, dev})
		}
	}
	if len(all) == 0 {
		return
	}

	if site.batteryStopped == nil {
		site.batteryStopped = make(map[string]int)
	}

	// stop the given batteries; skip units already stopped, re-sending the stop only
	// every stopRefreshTicks as a watchdog heartbeat to keep RS485 control alive
	stopAll := func(entries []entry) {
		for _, e := range entries {
			name := e.dev.Config().Name
			if n, ok := site.batteryStopped[name]; ok && n < stopRefreshTicks {
				site.batteryStopped[name] = n + 1
				continue
			}
			failed := false
			if err := e.ctrl.SetBatteryChargePower(0); err != nil {
				batteryLog.ERROR.Printf("battery charge power: %v", err)
				failed = true
			}
			if err := e.ctrl.SetBatteryDischargePower(0); err != nil {
				batteryLog.ERROR.Printf("battery discharge power: %v", err)
				failed = true
			}
			if failed {
				// retry next tick
				delete(site.batteryStopped, name)
			} else {
				site.batteryStopped[name] = 0
			}
		}
	}

	// read each battery's SoC once per cycle; selection loops and sort comparators
	// hit this cache instead of issuing repeated Modbus reads
	type socReading struct {
		soc float64
		ok  bool
	}
	socCache := make(map[string]socReading, len(all))
	for _, e := range all {
		if bat, ok := api.Cap[api.Battery](e.dev.Instance()); ok {
			soc, err := bat.Soc()
			socCache[e.dev.Config().Name] = socReading{soc, err == nil}
		}
	}

	// per-device SoC from cache; returns 0 and ok=false when not available
	deviceSoc := func(dev config.Device[api.Meter]) (float64, bool) {
		r := socCache[dev.Config().Name]
		return r.soc, r.ok
	}

	// Dead band: require surplus/deficit to exceed standbyPower + configurable dead band
	// before starting or continuing charge/discharge. Prevents the control loop from
	// reacting to small measurement noise around the zero-grid setpoint.
	threshold := standbyPower + site.batteryControlDeadBand

	// Direction-agnostic grid setpoints, computed once so the active branch and the
	// fast loop's opposite-direction crossing detector stay consistent. Charge ignores
	// residualPower below prioritySoc (energy-balance surplus already does); discharge
	// excludes fast/planned EV power that the battery must not cover.
	residual := site.GetResidualPower()
	chargeOffset := 0.0
	if site.battery.Soc >= site.prioritySoc {
		chargeOffset = residual
	}
	dischargeOffset := residual
	// mirrors the discharge branch's EV-exclusion exactly (kept in sync by construction):
	// discharge control excludes only fast/planned EV; below bufferSoc excludes all EV
	var dischargeEvExcluded float64
	if site.dischargeControlActive(rate) {
		dischargeEvExcluded = evPowerFast
	} else if !(site.bufferSoc > 0 && site.battery.Soc > site.bufferSoc) {
		dischargeEvExcluded = evPower
	}
	plan.threshold = threshold

	batteryLog.TRACE.Printf("battery decision: surplus=%.0fW sitePower=%.0fW threshold=%.0fW soc=%.0f%% evPower=%.0fW",
		surplus, sitePower, threshold, site.battery.Soc, evPower)

	switch {
	case surplus > threshold:
		// filter to batteries that have not yet reached their max SoC.
		// When LFP calibration is active, skip the maxSoc check so all batteries
		// can charge to 100 % regardless of their configured upper limit.
		var active, full []entry
		var chargeSwapIn, chargeSwapOut entry
		var hasChargeSwap bool
		// stops are deferred until after the active batteries received their commands,
		// keeping the Modbus writes for inactive batteries off the critical path
		var deferStop []entry
		// eligible batteries excluded from the current tier; published as fast-loop
		// standby so it can engage them on saturation (tier-up)
		var standby []entry
		for _, e := range all {
			soc, ok := deviceSoc(e.dev)
			if !site.batteryCalibrationCharge {
				if limiter, hasLimiter := api.Cap[api.BatterySocLimiter](e.dev.Instance()); ok && hasLimiter {
					if _, maxSoc, _ := limiter.GetSocLimits(); maxSoc > 0 && soc >= maxSoc {
						full = append(full, e)
						continue
					}
				}
			}
			_ = ok
			active = append(active, e)
		}
		deferStop = append(deferStop, full...)
		if len(active) == 0 {
			stopAll(all)
			break
		}

		if !site.batterySolarPool {
			// Per-battery mode: optionally activate minimum number of batteries (tiering)
			// and optionally keep selection stable across ticks (sticky).
			var maxChargePerBat float64
			for _, e := range active {
				if limiter, ok := api.Cap[api.BatteryPowerLimiter](e.dev.Instance()); ok {
					if c, _, _ := limiter.GetPowerLimits(); c > 0 && (maxChargePerBat == 0 || c < maxChargePerBat) {
						maxChargePerBat = c
					}
				}
			}

			if maxChargePerBat > 0 && site.batterySolarTiering {
				tierPerBat := maxChargePerBat * batteryTierFraction
				site.batteryChargeTier = computeTier(surplus, tierPerBat, site.batteryChargeTier, len(active))
				needed := site.batteryChargeTier

				if needed < len(active) {
					if site.batterySolarSticky {
						// Sticky selection: keep current set, swap only on significant SoC divergence.
						const socSwitchThreshold = 3.0
						prevSet := make(map[string]bool, len(site.batteryChargeActive))
						for _, n := range site.batteryChargeActive {
							prevSet[n] = true
						}
						var sel, cand []entry
						for _, e := range active {
							if prevSet[e.dev.Config().Name] {
								sel = append(sel, e)
							} else {
								cand = append(cand, e)
							}
						}
						if len(sel) != needed {
							sort.Slice(active, func(i, j int) bool {
								si, _ := deviceSoc(active[i].dev)
								sj, _ := deviceSoc(active[j].dev)
								return si < sj
							})
							sel = active[:needed]
							cand = active[needed:]
						} else {
							worstIdx, worstSoc := 0, 0.0
							for i, s := range sel {
								if soc, ok := deviceSoc(s.dev); ok && (i == 0 || soc > worstSoc) {
									worstSoc, worstIdx = soc, i
								}
							}
							for ci, c := range cand {
								if socC, ok := deviceSoc(c.dev); ok && worstSoc-socC > socSwitchThreshold {
									batteryLog.DEBUG.Printf("solar power: charge swap %s (%.0f%%) → %s (%.0f%%)",
										sel[worstIdx].dev.Config().Name, worstSoc,
										c.dev.Config().Name, socC)
									chargeSwapIn = c
									chargeSwapOut = sel[worstIdx]
									hasChargeSwap = true
									sel[worstIdx], cand[ci] = c, sel[worstIdx]
									break
								}
							}
						}
						site.batteryChargeActive = make([]string, len(sel))
						for i, e := range sel {
							site.batteryChargeActive[i] = e.dev.Config().Name
						}
						if hasChargeSwap {
							for _, c := range cand {
								if c.dev.Config().Name != chargeSwapOut.dev.Config().Name {
									deferStop = append(deferStop, c)
									standby = append(standby, c)
								}
							}
						} else {
							deferStop = append(deferStop, cand...)
							standby = append(standby, cand...)
						}
						active = sel
					} else {
						// No sticky: sort by SoC each tick, pick the N most depleted.
						sort.Slice(active, func(i, j int) bool {
							si, _ := deviceSoc(active[i].dev)
							sj, _ := deviceSoc(active[j].dev)
							return si < sj
						})
						deferStop = append(deferStop, active[needed:]...)
						standby = append(standby, active[needed:]...)
						active = active[:needed]
					}
					batteryLog.DEBUG.Printf("solar power: charge tier %d/%d — %.0fW surplus, %.0fW/bat tier target (%.0fW rated)", needed, len(all)-len(full), surplus, tierPerBat, maxChargePerBat)
				} else {
					site.batteryChargeActive = nil
				}
			} else if maxChargePerBat == 0 {
				// No BatteryPowerLimiter: concentrate on most-depleted battery if share is too small.
				const minEffectiveShare = 50.0
				share := surplus / float64(len(active))
				if share < minEffectiveShare && len(active) > 1 {
					bestIdx, bestSoc := 0, 101.0
					for i, e := range active {
						if soc, ok := deviceSoc(e.dev); ok && soc < bestSoc {
							bestSoc, bestIdx = soc, i
						}
					}
					var others []entry
					for i, e := range active {
						if i != bestIdx {
							others = append(others, e)
						}
					}
					deferStop = append(deferStop, others...)
					active = active[bestIdx : bestIdx+1]
					batteryLog.DEBUG.Printf("solar power: charge share %.0fW below %.0fW min, concentrating on lowest-soc battery (%.0f%%)", surplus/float64(len(all)-len(full)), minEffectiveShare, bestSoc)
				}
			}
			// if tiering is off but BatteryPowerLimiter is available: use all active batteries equally
		}
		// pool mode: use all active batteries equally (no selection)

		share := surplus / float64(len(active))
		var chargeSwapInFailed bool
		for _, e := range active {
			chargePower := share

			var capW float64
			if limiter, ok := api.Cap[api.BatteryPowerLimiter](e.dev.Instance()); ok {
				if maxCharge, _, _ := limiter.GetPowerLimits(); maxCharge > 0 {
					capW = maxCharge
					if chargePower > maxCharge {
						chargePower = maxCharge
					}
				}
			}

			taper := 1.0
			if site.batterySolarTapering && !site.batteryCalibrationCharge {
				if limiter, ok := api.Cap[api.BatterySocLimiter](e.dev.Instance()); ok {
					if _, maxSoc, _ := limiter.GetSocLimits(); maxSoc > 0 {
						if soc, ok := deviceSoc(e.dev); ok && soc > maxSoc-chargeTaperRange {
							factor := (maxSoc - soc) / chargeTaperRange
							if factor < chargeMinFactor {
								factor = chargeMinFactor
							}
							chargePower *= factor
							taper = factor
						}
					}
				}
			}

			name := e.dev.Config().Name
			_, wasStopped := site.batteryStopped[name]
			isSwapIn := hasChargeSwap && name == chargeSwapIn.dev.Config().Name
			delete(site.batteryStopped, name)

			if fastLoopActive && !wasStopped && !isSwapIn && site.batteryLastDirection == batteryPlanCharge {
				// already active in the same direction: the fast loop owns the power
				// value; seed the plan total from the measured power instead
				plan.entries = append(plan.entries, batteryPlanEntry{e.ctrl, e.dev.Instance(), name, capW * taper})
				plan.total += math.Max(0, -devPower[name])
				continue
			}

			if err := e.ctrl.SetBatteryChargePower(chargePower); err != nil {
				batteryLog.ERROR.Printf("battery charge power: %v", err)
				if isSwapIn {
					chargeSwapInFailed = true
				}
			} else {
				planWrote = true
				plan.entries = append(plan.entries, batteryPlanEntry{e.ctrl, e.dev.Instance(), name, capW * taper})
				plan.total += chargePower
			}
		}
		// On swap ticks the plan stays idle for one main tick: inverter ramps make the
		// fast loop's commanded-power proxy unreliable until the handoff settles.
		if !hasChargeSwap {
			plan.direction = batteryPlanCharge
			plan.gridOffset = chargeOffset
			plan.oppositeGridOffset = dischargeOffset
			plan.oppositeEvExcluded = dischargeEvExcluded
		}
		if hasChargeSwap {
			if chargeSwapInFailed {
				batteryLog.WARN.Printf("solar power: charge swap failed, keeping %s", chargeSwapOut.dev.Config().Name)
				delete(site.batteryStopped, chargeSwapOut.dev.Config().Name)
				if err := chargeSwapOut.ctrl.SetBatteryChargePower(share); err != nil {
					batteryLog.ERROR.Printf("battery charge power fallback: %v", err)
				} else {
					planWrote = true
				}
			} else {
				deferStop = append(deferStop, chargeSwapOut)
			}
		}
		// publish standby candidates (lowest SoC engaged first) for fast-loop tier-up;
		// skipped on swap ticks where the plan stays idle
		if !hasChargeSwap && len(standby) > 0 {
			sort.Slice(standby, func(i, j int) bool {
				si, _ := deviceSoc(standby[i].dev)
				sj, _ := deviceSoc(standby[j].dev)
				return si < sj
			})
			for _, e := range standby {
				var capW float64
				if limiter, ok := api.Cap[api.BatteryPowerLimiter](e.dev.Instance()); ok {
					if c, _, _ := limiter.GetPowerLimits(); c > 0 {
						capW = c
					}
				}
				plan.standby = append(plan.standby, batteryPlanEntry{e.ctrl, e.dev.Instance(), e.dev.Config().Name, capW})
			}
		}
		batteryLog.DEBUG.Printf("solar power: charge %.0fW across %d/%d batteries", share*float64(len(active)), len(active), len(all))
		stopAll(deferStop)

	case sitePower > threshold:
		// Compute discharge target by subtracting EV power the battery should NOT cover.
		// When discharge control is active (toggle on + fast/planned charger), only fast-charging
		// EV power is excluded — other chargers and house loads remain battery-covered.
		// When battery SoC is below bufferSoc, all EV power is excluded regardless.
		batteryBufferedEv := site.bufferSoc > 0 && site.battery.Soc > site.bufferSoc
		dischargeTarget := sitePower
		var evExcluded float64
		if site.dischargeControlActive(rate) {
			dischargeTarget -= evPowerFast
			evExcluded = evPowerFast
		} else if !batteryBufferedEv {
			dischargeTarget -= evPower
			evExcluded = evPower
		}
		if dischargeTarget <= standbyPower {
			stopAll(all)
			batteryLog.DEBUG.Printf("solar power: discharge prevented (EV deficit only), stop")
			break
		}
		var active, empty []entry
		var dischargeSwapIn, dischargeSwapOut entry
		var hasDischargeSwap bool
		// stops are deferred until after the active batteries received their commands,
		// keeping the Modbus writes for inactive batteries off the critical path
		var deferStop []entry
		// eligible batteries excluded from the current tier; published as fast-loop
		// standby so it can engage them on saturation (tier-up)
		var standby []entry
		for _, e := range all {
			soc, ok := deviceSoc(e.dev)
			// Hard min-soc floor: never discharge below the configured minimum.
			// Fail closed — if the SoC read failed this cycle, treat the battery as
			// empty so a transient read glitch can never drain the pack below min.
			if !ok {
				empty = append(empty, e)
				continue
			}
			if limiter, hasLimiter := api.Cap[api.BatterySocLimiter](e.dev.Instance()); hasLimiter {
				if minSoc, _, _ := limiter.GetSocLimits(); soc <= minSoc {
					empty = append(empty, e)
					continue
				}
			}
			active = append(active, e)
		}
		deferStop = append(deferStop, empty...)
		if len(active) == 0 {
			stopAll(all)
			break
		}

		if !site.batterySolarPool {
			var maxDischargePerBat float64
			for _, e := range active {
				if limiter, ok := api.Cap[api.BatteryPowerLimiter](e.dev.Instance()); ok {
					if _, d, _ := limiter.GetPowerLimits(); d > 0 && (maxDischargePerBat == 0 || d < maxDischargePerBat) {
						maxDischargePerBat = d
					}
				}
			}

			if maxDischargePerBat > 0 && site.batterySolarTiering {
				tierPerBat := maxDischargePerBat * batteryTierFraction
				site.batteryDischargeTier = computeTier(dischargeTarget, tierPerBat, site.batteryDischargeTier, len(active))
				needed := site.batteryDischargeTier

				if needed < len(active) {
					if site.batterySolarSticky {
						const socSwitchThreshold = 3.0
						prevSet := make(map[string]bool, len(site.batteryDischargeActive))
						for _, n := range site.batteryDischargeActive {
							prevSet[n] = true
						}
						var sel, cand []entry
						for _, e := range active {
							if prevSet[e.dev.Config().Name] {
								sel = append(sel, e)
							} else {
								cand = append(cand, e)
							}
						}
						if len(sel) != needed {
							sort.Slice(active, func(i, j int) bool {
								si, _ := deviceSoc(active[i].dev)
								sj, _ := deviceSoc(active[j].dev)
								return si > sj
							})
							sel = active[:needed]
							cand = active[needed:]
						} else {
							worstIdx, worstSoc := 0, 101.0
							for i, s := range sel {
								if soc, ok := deviceSoc(s.dev); ok && (i == 0 || soc < worstSoc) {
									worstSoc, worstIdx = soc, i
								}
							}
							for ci, c := range cand {
								if socC, ok := deviceSoc(c.dev); ok && socC-worstSoc > socSwitchThreshold {
									batteryLog.DEBUG.Printf("solar power: discharge swap %s (%.0f%%) → %s (%.0f%%)",
										sel[worstIdx].dev.Config().Name, worstSoc,
										c.dev.Config().Name, socC)
									dischargeSwapIn = c
									dischargeSwapOut = sel[worstIdx]
									hasDischargeSwap = true
									sel[worstIdx], cand[ci] = c, sel[worstIdx]
									break
								}
							}
						}
						site.batteryDischargeActive = make([]string, len(sel))
						for i, e := range sel {
							site.batteryDischargeActive[i] = e.dev.Config().Name
						}
						if hasDischargeSwap {
							for _, c := range cand {
								if c.dev.Config().Name != dischargeSwapOut.dev.Config().Name {
									deferStop = append(deferStop, c)
									standby = append(standby, c)
								}
							}
						} else {
							deferStop = append(deferStop, cand...)
							standby = append(standby, cand...)
						}
						active = sel
					} else {
						sort.Slice(active, func(i, j int) bool {
							si, _ := deviceSoc(active[i].dev)
							sj, _ := deviceSoc(active[j].dev)
							return si > sj
						})
						deferStop = append(deferStop, active[needed:]...)
						standby = append(standby, active[needed:]...)
						active = active[:needed]
					}
					batteryLog.DEBUG.Printf("solar power: discharge tier %d/%d — %.0fW target, %.0fW/bat tier target (%.0fW rated)", needed, len(all)-len(empty), dischargeTarget, tierPerBat, maxDischargePerBat)
				} else {
					site.batteryDischargeActive = nil
				}
			} else if maxDischargePerBat == 0 {
				const minEffectiveShare = 50.0
				share := dischargeTarget / float64(len(active))
				if share < minEffectiveShare && len(active) > 1 {
					bestIdx, bestSoc := 0, 0.0
					for i, e := range active {
						if soc, ok := deviceSoc(e.dev); ok && soc > bestSoc {
							bestSoc, bestIdx = soc, i
						}
					}
					var others []entry
					for i, e := range active {
						if i != bestIdx {
							others = append(others, e)
						}
					}
					deferStop = append(deferStop, others...)
					active = active[bestIdx : bestIdx+1]
					batteryLog.DEBUG.Printf("solar power: discharge share %.0fW below %.0fW min, concentrating on highest-soc battery (%.0f%%)", dischargeTarget/float64(len(all)-len(empty)), minEffectiveShare, bestSoc)
				}
			}
		}

		share := dischargeTarget / float64(len(active))
		var dischargeSwapInFailed bool
		for _, e := range active {
			dischargePower := share

			var capW float64
			if limiter, ok := api.Cap[api.BatteryPowerLimiter](e.dev.Instance()); ok {
				if _, maxDischarge, _ := limiter.GetPowerLimits(); maxDischarge > 0 {
					capW = maxDischarge
					if dischargePower > maxDischarge {
						dischargePower = maxDischarge
					}
				}
			}

			name := e.dev.Config().Name
			_, wasStopped := site.batteryStopped[name]
			isSwapIn := hasDischargeSwap && name == dischargeSwapIn.dev.Config().Name
			delete(site.batteryStopped, name)

			if fastLoopActive && !wasStopped && !isSwapIn && site.batteryLastDirection == batteryPlanDischarge {
				// already active in the same direction: the fast loop owns the power
				// value; seed the plan total from the measured power instead
				plan.entries = append(plan.entries, batteryPlanEntry{e.ctrl, e.dev.Instance(), name, capW})
				plan.total += math.Max(0, devPower[name])
				continue
			}

			if err := e.ctrl.SetBatteryDischargePower(dischargePower); err != nil {
				batteryLog.ERROR.Printf("battery discharge power: %v", err)
				if isSwapIn {
					dischargeSwapInFailed = true
				}
			} else {
				planWrote = true
				plan.entries = append(plan.entries, batteryPlanEntry{e.ctrl, e.dev.Instance(), name, capW})
				plan.total += dischargePower
			}
		}
		// On swap ticks the plan stays idle for one main tick: the outgoing battery still
		// covers part of the load during the overlap, which would mislead the fast loop's
		// commanded-power proxy and make it throttle the incoming battery.
		if !hasDischargeSwap {
			plan.direction = batteryPlanDischarge
			plan.evExcluded = evExcluded
			plan.gridOffset = dischargeOffset
			plan.oppositeGridOffset = chargeOffset
			plan.oppositeEvExcluded = 0
		}
		if hasDischargeSwap && dischargeSwapInFailed {
			batteryLog.WARN.Printf("solar power: discharge swap failed, keeping %s", dischargeSwapOut.dev.Config().Name)
			delete(site.batteryStopped, dischargeSwapOut.dev.Config().Name)
			if err := dischargeSwapOut.ctrl.SetBatteryDischargePower(share); err != nil {
				batteryLog.ERROR.Printf("battery discharge power fallback: %v", err)
			} else {
				planWrote = true
			}
		}
		// On successful swap the outgoing battery is intentionally NOT stopped this tick:
		// it keeps covering the load while the incoming inverter ramps up, and is stopped
		// on the next tick via the regular non-selected path. The brief overlap exports to
		// grid (safe); stopping immediately would import during the ramp. Charge swaps do
		// the opposite (stop immediately) since there the gap exports and overlap imports.
		// publish standby candidates (highest SoC engaged first) for fast-loop tier-up;
		// skipped on swap ticks where the plan stays idle
		if !hasDischargeSwap && len(standby) > 0 {
			sort.Slice(standby, func(i, j int) bool {
				si, _ := deviceSoc(standby[i].dev)
				sj, _ := deviceSoc(standby[j].dev)
				return si > sj
			})
			for _, e := range standby {
				var capW float64
				if limiter, ok := api.Cap[api.BatteryPowerLimiter](e.dev.Instance()); ok {
					if _, d, _ := limiter.GetPowerLimits(); d > 0 {
						capW = d
					}
				}
				plan.standby = append(plan.standby, batteryPlanEntry{e.ctrl, e.dev.Instance(), e.dev.Config().Name, capW})
			}
		}
		batteryLog.DEBUG.Printf("solar power: discharge %.0fW across %d/%d batteries", share*float64(len(active)), len(active), len(all))
		stopAll(deferStop)

	default:
		stopAll(all)
		batteryLog.DEBUG.Printf("solar power: balanced, stop")
	}
}

// requiredBatteryMode determines required battery mode based on grid charge/discharge, rate, and site power
func (site *Site) requiredBatteryMode(batteryGridChargeActive, batteryGridDischargeActive bool, rate api.Rate, sitePower float64) api.BatteryMode {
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
		// fork solar control owns watt-level power via the fast loop; keep RS485 enabled
		// (HoldDischarge) so applyBatterySolarPower drives every tick. Normal mode would
		// disable RS485 between ticks and hand control back to the inverter. Takes
		// precedence over the upstream grid-discharge mode, an incompatible whole-battery
		// "sell" mode.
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
// respective check (max is also disabled at 100). Soc and limits come from the
// cycle's measurement so the device is not read again.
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
