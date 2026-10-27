package core

import (
	"testing"

	evbus "github.com/asaskevich/EventBus"
	"github.com/benbjohnson/clock"
	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/util"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestLoadpointDim(t *testing.T) {
	ctrl := gomock.NewController(t)

	dimmer := api.NewMockDimmer(ctrl)
	charger := &struct {
		*api.MockCharger
		api.Dimmer
	}{api.NewMockCharger(ctrl), dimmer}
	charger.MockCharger.EXPECT().Enabled().Return(false, nil).AnyTimes()

	lp := &Loadpoint{
		log:         util.NewLogger("foo"),
		bus:         evbus.New(),
		clock:       clock.NewMock(),
		charger:     charger,
		chargeMeter: newChargeMeter(&Null{}),
		chargeRater: &Null{},
		chargeTimer: &Null{},
		wakeUpTimer: NewTimer(),
		minCurrent:  minA,
		maxCurrent:  maxA,
		phases:      1,
	}
	attachListeners(t, lp)

	dimmer.EXPECT().DimPower().Return(4200.0).AnyTimes()

	// dim with residual power
	dimmer.EXPECT().Dimmed().Return(false, nil)
	dimmer.EXPECT().Dim(true, 4200.0).Return(nil)
	lp.Update(0, 0, nil, nil, false, false, 0, nil, nil, &dimState{active: true})

	// unchanged decision is not re-applied
	dimmer.EXPECT().Dimmed().Return(true, nil)
	lp.Update(0, 0, nil, nil, false, false, 0, nil, nil, &dimState{active: true})

	// fallback while dimmed re-applies 0W
	dimmer.EXPECT().Dimmed().Return(true, nil)
	dimmer.EXPECT().Dim(true, 0.0).Return(nil)
	lp.Update(0, 0, nil, nil, false, false, 0, nil, nil, &dimState{active: true, fallback: true})

	assert.True(t, ctrl.Satisfied())
}

// A negative dim power exempts the loadpoint from dimming and releases it.
func TestLoadpointDimExempt(t *testing.T) {
	ctrl := gomock.NewController(t)

	dimmer := api.NewMockDimmer(ctrl)
	charger := &struct {
		*api.MockCharger
		api.Dimmer
	}{api.NewMockCharger(ctrl), dimmer}
	charger.MockCharger.EXPECT().Enabled().Return(false, nil).AnyTimes()
	charger.MockCharger.EXPECT().Status().Return(api.StatusA, nil).AnyTimes()

	lp := &Loadpoint{
		log:         util.NewLogger("foo"),
		bus:         evbus.New(),
		clock:       clock.NewMock(),
		charger:     charger,
		chargeMeter: newChargeMeter(&Null{}),
		chargeRater: &Null{},
		chargeTimer: &Null{},
		wakeUpTimer: NewTimer(),
		minCurrent:  minA,
		maxCurrent:  maxA,
		phases:      1,
	}
	attachListeners(t, lp)

	dimmer.EXPECT().DimPower().Return(-1.0).AnyTimes()

	// dimmed device is released
	dimmer.EXPECT().Dimmed().Return(true, nil)
	dimmer.EXPECT().Dim(false, 0.0).Return(nil)
	lp.Update(0, 0, nil, nil, false, false, 0, nil, nil, &dimState{active: true})

	// undimmed device is left alone
	dimmer.EXPECT().Dimmed().Return(false, nil)
	lp.Update(0, 0, nil, nil, false, false, 0, nil, nil, &dimState{active: true})

	assert.True(t, ctrl.Satisfied())
}

// A manual API override lets a Dimmer-capable charger be forced to dim, independent
// of any HEMS/§14a signal, and released again. An API request to stop forcing dim
// never overrides an active HEMS/§14a signal, since that's a compliance constraint,
// not a preference. Whichever signal wins, the dimmer's own configured residual
// power is used as the limit unless §14a group fallback overrides it to 0W (covered
// separately by TestLoadpointDim).
func TestLoadpointUpdateDimAPI(t *testing.T) {
	for _, tc := range []struct {
		name     string
		hemsDim  *bool
		forceDim *bool
		dimmed   bool
		wantDim  *bool // nil means Dim() must not be called
	}{
		{"no hems, no api: untouched", nil, nil, false, nil},
		{"hems alone dims", lo.ToPtr(true), nil, false, lo.ToPtr(true)},
		{"api forces dim alone", nil, lo.ToPtr(true), false, lo.ToPtr(true)},
		{"api release undoes a stuck forced dim", nil, lo.ToPtr(false), true, lo.ToPtr(false)},
		{"hems overrides an api dim-off attempt", lo.ToPtr(true), lo.ToPtr(false), false, lo.ToPtr(true)},
		{"api dim-on overrides hems saying no limit", lo.ToPtr(false), lo.ToPtr(true), false, lo.ToPtr(true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)

			mockCharger := api.NewMockCharger(ctrl)
			mockDimmer := api.NewMockDimmer(ctrl)
			charger := &struct {
				api.Charger
				api.Dimmer
			}{Charger: mockCharger, Dimmer: mockDimmer}

			mockCharger.EXPECT().Enabled().Return(true, nil).AnyTimes()
			mockCharger.EXPECT().Enable(gomock.Any()).Return(nil).AnyTimes()
			mockCharger.EXPECT().Status().Return(api.StatusC, nil).AnyTimes()
			mockCharger.EXPECT().MaxCurrent(gomock.Any()).Return(nil).AnyTimes()

			lp := &Loadpoint{
				log:          util.NewLogger("foo"),
				bus:          evbus.New(),
				clock:        clock.New(),
				charger:      charger,
				chargeMeter:  newChargeMeter(&Null{}),
				chargeRater:  &Null{},
				chargeTimer:  &Null{},
				wakeUpTimer:  NewTimer(),
				minCurrent:   minA,
				maxCurrent:   maxA,
				phases:       1,
				solarShare:   1,
				status:       api.StatusC,
				mode:         api.ModeOff,
				alwaysCharge: api.AlwaysChargeOff,
				enabled:      true,
				forceDim:     tc.forceDim,
			}

			mockDimmer.EXPECT().Dimmed().Return(tc.dimmed, nil)
			if tc.wantDim != nil {
				mockDimmer.EXPECT().DimPower().Return(500.0).AnyTimes()
				limit := 0.0
				if *tc.wantDim {
					limit = 500.0
				}
				mockDimmer.EXPECT().Dim(*tc.wantDim, limit).Return(nil)
			}

			var hems *dimState
			if tc.hemsDim != nil {
				hems = &dimState{active: *tc.hemsDim}
			}
			lp.Update(0, 0, nil, nil, false, false, 0, nil, nil, hems)

			ctrl.Finish()
		})
	}
}

// A circuit with no remaining headroom is at its limit regardless of whether
// power or current is the constraining dimension; one with headroom is not.
func TestCircuitAtLimit(t *testing.T) {
	for _, tc := range []struct {
		name            string
		circuit         bool
		powerHeadroom   float64
		currentHeadroom float64
		want            bool
	}{
		{"no circuit", false, 0, 0, false},
		{"headroom on both dimensions", true, 10, 10, false},
		{"power at limit", true, -1, 10, true},
		{"current at limit, power ok", true, 10, -1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)

			lp := &Loadpoint{
				log:            util.NewLogger("foo"),
				status:         api.StatusC,
				chargePower:    100,
				offeredCurrent: 6,
			}

			if tc.circuit {
				circuit := api.NewMockCircuit(ctrl)
				circuit.EXPECT().ValidatePower(gomock.Any(), gomock.Any()).DoAndReturn(func(old, new float64) float64 {
					return min(new, old+tc.powerHeadroom)
				}).AnyTimes()
				circuit.EXPECT().ValidateCurrent(gomock.Any(), gomock.Any()).DoAndReturn(func(old, new float64) float64 {
					return min(new, old+tc.currentHeadroom)
				}).AnyTimes()
				lp.circuit = circuit
			}

			require.Equal(t, tc.want, lp.circuitAtLimit())
		})
	}
}

// A Dimmer-capable charger must dim once its circuit is saturated, independent of
// any HEMS/§14a signal, and must undim again once the circuit frees up (#35103-like
// stale-dim bugs: a root circuit may still have headroom while this loadpoint's own
// branch is overloaded, and vice versa).
func TestLoadpointUpdateDimCircuit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		hemsDim   *bool
		noCircuit bool
		headroom  float64
		dimmed    bool
		wantDim   *bool // nil means Dim() must not be called
	}{
		{"no circuit, no hems: untouched", nil, true, 0, false, nil},
		{"hems alone dims", lo.ToPtr(true), true, 0, false, lo.ToPtr(true)},
		{"circuit saturated dims without hems", nil, false, -1, false, lo.ToPtr(true)},
		{"circuit saturated, already dimmed: no call", nil, false, -1, true, nil},
		{"circuit frees up, no hems: undims", nil, false, 10, true, lo.ToPtr(false)},
		{"hems forces dim despite free circuit", lo.ToPtr(true), false, 10, false, lo.ToPtr(true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)

			mockCharger := api.NewMockCharger(ctrl)
			mockDimmer := api.NewMockDimmer(ctrl)
			charger := &struct {
				api.Charger
				api.Dimmer
			}{Charger: mockCharger, Dimmer: mockDimmer}

			mockCharger.EXPECT().Enabled().Return(true, nil).AnyTimes()
			mockCharger.EXPECT().Enable(gomock.Any()).Return(nil).AnyTimes()
			mockCharger.EXPECT().Status().Return(api.StatusC, nil).AnyTimes()
			mockCharger.EXPECT().MaxCurrent(gomock.Any()).Return(nil).AnyTimes()

			lp := &Loadpoint{
				log:            util.NewLogger("foo"),
				bus:            evbus.New(),
				clock:          clock.New(),
				charger:        charger,
				chargeMeter:    newChargeMeter(&Null{}),
				chargeRater:    &Null{},
				chargeTimer:    &Null{},
				wakeUpTimer:    NewTimer(),
				minCurrent:     minA,
				maxCurrent:     maxA,
				phases:         1,
				solarShare:     1,
				status:         api.StatusC,
				mode:           api.ModeOff,
				alwaysCharge:   api.AlwaysChargeOff,
				enabled:        true,
				chargePower:    100,
				offeredCurrent: 6,
			}

			if !tc.noCircuit {
				circuit := api.NewMockCircuit(ctrl)
				circuit.EXPECT().ValidatePower(gomock.Any(), gomock.Any()).DoAndReturn(func(old, new float64) float64 {
					return min(new, old+tc.headroom)
				}).AnyTimes()
				circuit.EXPECT().ValidateCurrent(gomock.Any(), gomock.Any()).DoAndReturn(func(old, new float64) float64 {
					return min(new, old+tc.headroom)
				}).AnyTimes()
				lp.circuit = circuit
			}

			mockDimmer.EXPECT().Dimmed().Return(tc.dimmed, nil)
			mockDimmer.EXPECT().DimPower().Return(500.0).AnyTimes()
			if tc.wantDim != nil {
				limit := 0.0
				if *tc.wantDim {
					limit = 500.0
				}
				mockDimmer.EXPECT().Dim(*tc.wantDim, limit).Return(nil)
			}

			var hems *dimState
			if tc.hemsDim != nil {
				hems = &dimState{active: *tc.hemsDim}
			}
			lp.Update(0, 0, nil, nil, false, false, 0, nil, nil, hems)

			ctrl.Finish()
		})
	}
}
