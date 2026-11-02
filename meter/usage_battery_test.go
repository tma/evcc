package meter

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

func TestBatteryCapacity(t *testing.T) {
	ctx := context.TODO()

	// static value
	{
		var cc batteryCapacityCtx
		require.NoError(t, util.DecodeOther(map[string]any{"capacity": 10}, &cc))
		g, err := cc.Decorator(ctx)
		require.NoError(t, err)
		require.NotNil(t, g)
		v, err := g()
		require.NoError(t, err)
		require.Equal(t, 10.0, v)
	}

	// zero value is treated as not configured
	{
		var cc batteryCapacityCtx
		require.NoError(t, util.DecodeOther(map[string]any{"capacity": 0}, &cc))
		g, err := cc.Decorator(ctx)
		require.NoError(t, err)
		require.Nil(t, g)
	}

	// unset is not configured
	{
		var cc batteryCapacityCtx
		g, err := cc.Decorator(ctx)
		require.NoError(t, err)
		require.Nil(t, g)
	}

	// float plugin
	{
		var cc batteryCapacityCtx
		require.NoError(t, util.DecodeOther(map[string]any{
			"capacity": map[string]any{
				"source": "const",
				"value":  "12.5",
			},
		}, &cc))
		g, err := cc.Decorator(ctx)
		require.NoError(t, err)
		require.NotNil(t, g)
		v, err := g()
		require.NoError(t, err)
		require.Equal(t, 12.5, v)
	}
}

func TestBatteryPowerLimitsPluginError(t *testing.T) {
	var cc batteryPowerLimitsCtx
	require.NoError(t, util.DecodeOther(map[string]any{
		"maxchargepower": 1000,
		"maxdischargepower": map[string]any{
			"source": "http",
			"uri":    "http://127.0.0.1:1",
		},
	}, &cc))
	g, err := cc.Decorator(context.TODO())
	require.NoError(t, err)
	require.NotNil(t, g)

	// a failed read must surface as error, not as a 0 limit
	_, _, err = g()
	require.Error(t, err)
}

func TestKeepOnce(t *testing.T) {
	var reads int
	g := keep(func() (float64, error) {
		reads++
		if reads == 1 {
			return 0, errors.New("read failed")
		}
		return 42, nil
	}, true)

	_, err := g()
	require.Error(t, err)

	for range 2 {
		v, err := g()
		require.NoError(t, err)
		require.Equal(t, 42.0, v)
	}
	require.Equal(t, 2, reads, "cached after first success")
}

func TestKeepLastGood(t *testing.T) {
	var fail bool
	g := keep(func() (float64, error) {
		if fail {
			return 0, errors.New("read failed")
		}
		return 42, nil
	}, false)

	v, err := g()
	require.NoError(t, err)
	require.Equal(t, 42.0, v)

	// a failed read keeps the last value
	fail = true
	v, err = g()
	require.NoError(t, err)
	require.Equal(t, 42.0, v)
}

func TestBatteryModes(t *testing.T) {
	require.Equal(t, []api.BatteryMode{api.BatteryNormal, api.BatteryHoldDischarge}, batteryModes([]int64{1, 2}))

	require.Equal(t, []api.BatteryMode{api.BatteryNormal, api.BatteryHoldCharge, api.BatteryDischarge}, batteryModes([]int64{1, 4, 5}))

	// values that are not a mode are ignored
	require.Equal(t, []api.BatteryMode{api.BatteryNormal}, batteryModes([]int64{1, 99}))

	require.Empty(t, batteryModes([]int64{0}))
}

func TestDeclaredBatteryModes(t *testing.T) {
	modes, err := declaredBatteryModes([]string{"normal", "charge"})
	require.NoError(t, err)
	require.Equal(t, []api.BatteryMode{api.BatteryNormal, api.BatteryCharge}, modes)

	// nothing declared is nothing supported, the caller rejects it
	modes, err = declaredBatteryModes(nil)
	require.NoError(t, err)
	require.Empty(t, modes)

	_, err = declaredBatteryModes([]string{"invalid"})
	require.Error(t, err)

	// unknown parses as an enum value but is not a mode
	_, err = declaredBatteryModes([]string{"unknown"})
	require.Error(t, err)
}

// TestConfigurableBatteryModes covers where a configurable meter takes its modes from
func TestConfigurableBatteryModes(t *testing.T) {
	// a switch reports its cases, a default or a wrapping sequence hides them
	const readable = `
  source: switch
  switch:
  - case: 1
    set: {source: sleep, duration: 0s}
  - case: 2
    set: {source: sleep, duration: 0s}`

	const unreadable = `
  source: sequence
  set:
  - source: switch
    switch:
    - case: 1
      set: {source: sleep, duration: 0s}`

	const withDefault = readable + `
  default: {source: sleep, duration: 0s}`

	for _, tc := range []struct {
		name     string
		setter   string
		declared string
		modes    []api.BatteryMode
	}{
		{"keys", readable, "", []api.BatteryMode{api.BatteryNormal, api.BatteryHoldDischarge}},
		{"keys win over declaration", readable, `["charge"]`, []api.BatteryMode{api.BatteryNormal, api.BatteryHoldDischarge}},
		{"declaration for a hidden switch", unreadable, `["normal", "charge"]`, []api.BatteryMode{api.BatteryNormal, api.BatteryCharge}},
		{"declaration for a default", withDefault, `["normal"]`, []api.BatteryMode{api.BatteryNormal}},
		{"neither keys nor declaration", unreadable, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := "power: {source: const, value: 0}\nsoc: {source: const, value: 50}\nbatterymode:" + tc.setter + "\n"
			if tc.declared != "" {
				conf += "batterymodes: " + tc.declared + "\n"
			}

			var other map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(conf), &other))

			m, err := NewConfigurableFromConfig(context.TODO(), other)
			if tc.modes == nil {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			ctrl, ok := api.Cap[api.BatteryController](m)
			require.True(t, ok)
			require.Equal(t, tc.modes, ctrl.BatteryModes())
		})
	}
}

func TestBatteryPowerControllerDirection(t *testing.T) {
	var charge, discharge, stop []float64

	ctrl := &batteryPowerController{
		charge: func(power float64) error {
			charge = append(charge, power)
			return nil
		},
		discharge: func(power float64) error {
			discharge = append(discharge, power)
			return nil
		},
		stop: func(power float64) error {
			stop = append(stop, power)
			return nil
		},
	}

	require.NoError(t, ctrl.SetBatteryPower(-1000))
	require.NoError(t, ctrl.SetBatteryPower(-2000))
	require.NoError(t, ctrl.SetBatteryPower(2000))
	require.NoError(t, ctrl.SetBatteryPower(0))
	require.NoError(t, ctrl.SetBatteryPower(0))

	assert.Equal(t, []float64{1000, 2000, 0}, charge)
	assert.Equal(t, []float64{2000, 0}, discharge)
	assert.Equal(t, []float64{0, 0}, stop)

	stop = nil
	ctrl = &batteryPowerController{
		stop: func(power float64) error {
			stop = append(stop, power)
			return nil
		},
	}
	require.NoError(t, ctrl.SetBatteryPower(0))
	require.NoError(t, ctrl.SetBatteryPower(0))
	assert.Equal(t, []float64{0, 0}, stop)

	charge = nil
	discharge = nil
	ctrl = &batteryPowerController{
		charge: func(power float64) error {
			charge = append(charge, power)
			return nil
		},
		discharge: func(power float64) error {
			discharge = append(discharge, power)
			return nil
		},
	}
	require.NoError(t, ctrl.SetBatteryPower(0))
	require.NoError(t, ctrl.SetBatteryPower(0))
	assert.Equal(t, []float64{0}, charge)
	assert.Equal(t, []float64{0}, discharge)
}

func TestBatteryPowerControllerSameDirectionUpdate(t *testing.T) {
	now := time.Date(2026, time.July, 23, 18, 0, 0, 0, time.UTC)
	var charge, chargeUpdate, discharge, dischargeUpdate []float64

	ctrl := &batteryPowerController{
		charge: func(power float64) error {
			charge = append(charge, power)
			return nil
		},
		chargeUpdate: func(power float64) error {
			chargeUpdate = append(chargeUpdate, power)
			return nil
		},
		discharge: func(power float64) error {
			discharge = append(discharge, power)
			return nil
		},
		dischargeUpdate: func(power float64) error {
			dischargeUpdate = append(dischargeUpdate, power)
			return nil
		},
		refresh: 30 * time.Second,
		now:     func() time.Time { return now },
	}

	require.NoError(t, ctrl.SetBatteryPower(-1000))

	now = now.Add(5 * time.Second)
	require.NoError(t, ctrl.SetBatteryPower(-1200))

	now = now.Add(25 * time.Second)
	require.NoError(t, ctrl.SetBatteryPower(-1400))

	now = now.Add(5 * time.Second)
	require.NoError(t, ctrl.SetBatteryPower(1000))

	now = now.Add(5 * time.Second)
	require.NoError(t, ctrl.SetBatteryPower(1200))

	assert.Equal(t, []float64{1000, 1400, 0}, charge)
	assert.Equal(t, []float64{1200}, chargeUpdate)
	assert.Equal(t, []float64{1000}, discharge)
	assert.Equal(t, []float64{1200}, dischargeUpdate)
}

func TestBatteryPowerControllerUpdateFailure(t *testing.T) {
	updateErr := errors.New("update failed")
	now := time.Date(2026, time.July, 23, 18, 0, 0, 0, time.UTC)
	var charge, discharge, stop []float64

	ctrl := &batteryPowerController{
		charge: func(power float64) error {
			charge = append(charge, power)
			return nil
		},
		chargeUpdate: func(float64) error {
			return updateErr
		},
		discharge: func(power float64) error {
			discharge = append(discharge, power)
			return nil
		},
		stop: func(power float64) error {
			stop = append(stop, power)
			return nil
		},
		refresh: 30 * time.Second,
		now:     func() time.Time { return now },
	}

	require.NoError(t, ctrl.SetBatteryPower(-1000))
	now = now.Add(5 * time.Second)
	require.ErrorIs(t, ctrl.SetBatteryPower(-1200), updateErr)

	assert.Equal(t, []float64{1000}, charge)
	assert.Zero(t, ctrl.direction)
	assert.False(t, ctrl.initialized)

	require.NoError(t, ctrl.SetBatteryPower(0))

	assert.Equal(t, []float64{1000, 0}, charge)
	assert.Equal(t, []float64{0}, discharge)
	assert.Equal(t, []float64{0}, stop)
}

func TestBatteryPowerControllerReleasesFailedUnknownDirection(t *testing.T) {
	commandErr := errors.New("command failed")
	var charge, discharge []float64
	ctrl := &batteryPowerController{
		charge: func(power float64) error {
			charge = append(charge, power)
			if power > 0 {
				return commandErr
			}
			return nil
		},
		discharge: func(power float64) error {
			discharge = append(discharge, power)
			return nil
		},
	}

	require.NoError(t, ctrl.SetBatteryPower(0))
	charge = nil
	discharge = nil
	require.ErrorIs(t, ctrl.SetBatteryPower(-1000), commandErr)
	require.NoError(t, ctrl.SetBatteryPower(0))

	assert.Equal(t, []float64{1000, 0}, charge)
	assert.Equal(t, []float64{0}, discharge)
}

func TestBatteryPowerControllerReleasesFailedReversal(t *testing.T) {
	commandErr := errors.New("command failed")
	var charge, discharge []float64
	ctrl := &batteryPowerController{
		charge: func(power float64) error {
			charge = append(charge, power)
			if power > 0 {
				return commandErr
			}
			return nil
		},
		discharge: func(power float64) error {
			discharge = append(discharge, power)
			return nil
		},
	}

	require.NoError(t, ctrl.SetBatteryPower(1000))
	require.ErrorIs(t, ctrl.SetBatteryPower(-1000), commandErr)
	require.NoError(t, ctrl.SetBatteryPower(0))

	assert.Equal(t, []float64{1000, 0}, charge)
	assert.Equal(t, []float64{1000, 0, 0}, discharge)
}

func TestBatteryPowerControllerRetriesRelease(t *testing.T) {
	var charge, stop []float64
	releaseErr := errors.New("release failed")

	ctrl := &batteryPowerController{
		charge: func(power float64) error {
			charge = append(charge, power)
			return nil
		},
		stop: func(power float64) error {
			stop = append(stop, power)
			if len(stop) == 1 {
				return releaseErr
			}
			return nil
		},
	}

	require.NoError(t, ctrl.SetBatteryPower(-1000))
	require.ErrorIs(t, ctrl.SetBatteryPower(0), releaseErr)
	require.NoError(t, ctrl.SetBatteryPower(0))

	assert.Equal(t, []float64{1000, 0, 0}, charge)
	assert.Equal(t, []float64{0, 0}, stop)
}

func TestBatteryPowerControllerAttemptsReleaseAfterDirectionStopFailure(t *testing.T) {
	var charge, stop []float64
	directionErr := errors.New("direction stop failed")

	ctrl := &batteryPowerController{
		charge: func(power float64) error {
			charge = append(charge, power)
			if power == 0 {
				return directionErr
			}
			return nil
		},
		stop: func(power float64) error {
			stop = append(stop, power)
			return nil
		},
	}

	require.NoError(t, ctrl.SetBatteryPower(-1000))
	require.ErrorIs(t, ctrl.SetBatteryPower(0), directionErr)

	assert.Equal(t, []float64{1000, 0}, charge)
	assert.Equal(t, []float64{0}, stop)
	assert.Equal(t, -1, ctrl.direction)
}

func TestBatteryPowerControllerRoundsBeforeDirection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		power     float64
		charge    []float64
		discharge []float64
		stop      []float64
	}{
		{"small charge stops", -0.4, nil, nil, []float64{0}},
		{"small discharge stops", 0.4, nil, nil, []float64{0}},
		{"charge rounds up", -0.5, []float64{1}, nil, nil},
		{"discharge rounds up", 0.5, nil, []float64{1}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var charge, discharge, stop []float64
			ctrl := &batteryPowerController{
				charge: func(power float64) error {
					charge = append(charge, power)
					return nil
				},
				discharge: func(power float64) error {
					discharge = append(discharge, power)
					return nil
				},
				stop: func(power float64) error {
					stop = append(stop, power)
					return nil
				},
				initialized: true,
			}

			require.NoError(t, ctrl.SetBatteryPower(tc.power))

			assert.Equal(t, tc.charge, charge)
			assert.Equal(t, tc.discharge, discharge)
			assert.Equal(t, tc.stop, stop)
		})
	}
}

func TestBatteryPowerControllerRejectsNonFinite(t *testing.T) {
	for _, power := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		var writes int
		set := func(float64) error {
			writes++
			return nil
		}
		ctrl := &batteryPowerController{charge: set, discharge: set, stop: set}

		require.Error(t, ctrl.SetBatteryPower(power))
		assert.Zero(t, writes)
		assert.False(t, ctrl.initialized)
	}
}

func TestBatteryPowerControllerFullWriteAfterFailedRelease(t *testing.T) {
	releaseErr := errors.New("release failed")
	now := time.Date(2026, time.July, 23, 18, 0, 0, 0, time.UTC)
	var charge, chargeUpdate []float64

	ctrl := &batteryPowerController{
		charge: func(power float64) error {
			charge = append(charge, power)
			return nil
		},
		chargeUpdate: func(power float64) error {
			chargeUpdate = append(chargeUpdate, power)
			return nil
		},
		stop: func(float64) error {
			return releaseErr
		},
		refresh: 20 * time.Second,
		now:     func() time.Time { return now },
	}

	require.NoError(t, ctrl.SetBatteryPower(-1000))
	now = now.Add(5 * time.Second)
	require.ErrorIs(t, ctrl.SetBatteryPower(0), releaseErr)
	now = now.Add(3 * time.Second)
	require.NoError(t, ctrl.SetBatteryPower(-1200))

	assert.Equal(t, []float64{1000, 0, 1200}, charge)
	assert.Empty(t, chargeUpdate)
}

func TestBatterySocLimits(t *testing.T) {
	other := map[string]any{
		"minsoc": 1,
		"maxsoc": 99,
	}

	expected := batterySocLimits{
		MinSoc: 1,
		MaxSoc: 99,
	}

	{
		var res batterySocLimits
		require.NoError(t, util.DecodeOther(other, &res))
		require.Equal(t, expected, res)
	}

	{
		var res struct {
			batterySocLimits `mapstructure:",squash"`
		}
		require.NoError(t, util.DecodeOther(other, &res))
		require.Equal(t, expected, res.batterySocLimits)
	}

	{
		var res struct {
			BatterySocLimits batterySocLimits `mapstructure:",squash"`
		}
		require.NoError(t, util.DecodeOther(other, &res))
		require.Equal(t, expected, res.BatterySocLimits)
	}

	{
		res := struct {
			batterySocLimits `mapstructure:",squash"`
		}{
			batterySocLimits: batterySocLimits{
				MinSoc: 20,
				MaxSoc: 95,
			},
		}
		require.NoError(t, util.DecodeOther(other, &res))
		require.Equal(t, expected, res.batterySocLimits)
	}

	{
		res := struct {
			pvMaxACPower     `mapstructure:",squash"`
			batterySocLimits `mapstructure:",squash"`
		}{
			batterySocLimits: batterySocLimits{
				MinSoc: 20,
				MaxSoc: 95,
			},
		}
		require.NoError(t, util.DecodeOther(other, &res))
		require.Equal(t, expected, res.batterySocLimits)
	}
}
