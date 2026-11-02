package meter

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/api/implement"
	"github.com/evcc-io/evcc/plugin"
	"github.com/evcc-io/evcc/util"
)

type batteryCapacity struct {
	Capacity float64
}

// var _ api.BatteryCapacity = (*batteryCapacity)(nil)

// Decorator returns an api.BatteryCapacity decorator
func (m *batteryCapacity) Decorator() func() (float64, error) {
	return staticFloat(m.Capacity)
}

type batteryCapacityCtx struct {
	Capacity any // static kWh value or float plugin
}

// var _ api.BatteryCapacity = (*batteryCapacityCtx)(nil)

// Decorator returns an api.BatteryCapacity decorator. Capacity may be a static
// number or a float plugin config; nil/zero means not configured. A plugin
// capacity is read once, then cached.
func (m *batteryCapacityCtx) Decorator(ctx context.Context) (func() (float64, error), error) {
	get, err := resolveFloat(ctx, m.Capacity)
	if err != nil || get == nil {
		return nil, err
	}
	return keep(get, true), nil
}

// keep serves the last successful read when get fails: the settings are semi-static,
// so a transient failure must not change them. Only a value never read errors.
// With once the first successful read is final and get is not called again.
func keep(get func() (float64, error), once bool) func() (float64, error) {
	var (
		mu   sync.Mutex
		val  float64
		read bool
	)
	return func() (float64, error) {
		mu.Lock()
		defer mu.Unlock()

		if read && once {
			return val, nil
		}
		v, err := get()
		if err == nil {
			val, read = v, true
		} else if read {
			return val, nil
		}
		return val, err
	}
}

// resolveFloat resolves a static number or float plugin config to a getter.
// nil/zero static returns a nil getter (not configured).
func resolveFloat(ctx context.Context, v any) (func() (float64, error), error) {
	switch v := v.(type) {
	case nil:
		return nil, nil
	case int:
		return staticFloat(float64(v)), nil
	case int64:
		return staticFloat(float64(v)), nil
	case float64:
		return staticFloat(v), nil
	default:
		var cfg plugin.Config
		if err := util.DecodeOther(v, &cfg); err != nil {
			return nil, err
		}
		get, err := cfg.FloatGetter(ctx)
		if err != nil {
			return nil, err
		}
		return keep(get, false), nil
	}
}

func staticFloat(f float64) func() (float64, error) {
	if f == 0 {
		return nil
	}
	return func() (float64, error) { return f, nil }
}

// floatOr0 evaluates g, returning 0 for a nil (unconfigured) getter.
func floatOr0(g func() (float64, error)) (float64, error) {
	if g == nil {
		return 0, nil
	}
	return g()
}

// floatPair joins two getters into one, a nil getter reads as 0 (not configured)
func floatPair(a, b func() (float64, error)) func() (float64, float64, error) {
	return func() (float64, float64, error) {
		x, err := floatOr0(a)
		if err != nil {
			return 0, 0, err
		}
		y, err := floatOr0(b)
		return x, y, err
	}
}

type batteryPowerControlConfig struct {
	Charge          *plugin.Config
	ChargeUpdate    *plugin.Config
	Discharge       *plugin.Config
	DischargeUpdate *plugin.Config
	Stop            *plugin.Config
	Refresh         time.Duration
}

type batteryPowerController struct {
	mu              sync.Mutex
	charge          func(float64) error
	chargeUpdate    func(float64) error
	discharge       func(float64) error
	dischargeUpdate func(float64) error
	stop            func(float64) error
	refresh         time.Duration
	now             func() time.Time
	lastFullWrite   time.Time
	direction       int
	initialized     bool
}

func (cc *batteryPowerControlConfig) Controller(ctx context.Context) (func(float64) error, error) {
	if cc == nil {
		return nil, nil
	}

	charge, err := cc.Charge.IntSetter(ctx, "power")
	if err != nil {
		return nil, fmt.Errorf("battery power charge: %w", err)
	}

	discharge, err := cc.Discharge.IntSetter(ctx, "power")
	if err != nil {
		return nil, fmt.Errorf("battery power discharge: %w", err)
	}

	chargeUpdate, err := cc.ChargeUpdate.IntSetter(ctx, "power")
	if err != nil {
		return nil, fmt.Errorf("battery power charge update: %w", err)
	}

	dischargeUpdate, err := cc.DischargeUpdate.IntSetter(ctx, "power")
	if err != nil {
		return nil, fmt.Errorf("battery power discharge update: %w", err)
	}

	stop, err := cc.Stop.IntSetter(ctx, "power")
	if err != nil {
		return nil, fmt.Errorf("battery power stop: %w", err)
	}

	if charge == nil && discharge == nil && stop == nil {
		return nil, nil
	}

	ctrl := &batteryPowerController{
		charge:          batteryPowerSetter(charge),
		chargeUpdate:    batteryPowerSetter(chargeUpdate),
		discharge:       batteryPowerSetter(discharge),
		dischargeUpdate: batteryPowerSetter(dischargeUpdate),
		stop:            batteryPowerSetter(stop),
		refresh:         cc.Refresh,
		now:             time.Now,
	}

	return ctrl.SetBatteryPower, nil
}

func batteryPowerSetter(set func(int64) error) func(float64) error {
	if set == nil {
		return nil
	}
	return func(power float64) error {
		return set(int64(math.Round(power)))
	}
}

func (c *batteryPowerController) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *batteryPowerController) setDirectionalPower(direction int, power float64, full, update func(float64) error) error {
	set := full
	fullWrite := true

	if c.direction == direction && update != nil && c.refresh > 0 && !c.lastFullWrite.IsZero() {
		if elapsed := c.currentTime().Sub(c.lastFullWrite); elapsed >= 0 && elapsed < c.refresh {
			set = update
			fullWrite = false
		}
	}

	if err := set(power); err != nil {
		c.direction = 0
		c.initialized = false
		return err
	}
	if fullWrite {
		c.lastFullWrite = c.currentTime()
	}

	c.direction = direction
	c.initialized = true
	return nil
}

// SetBatteryPower sets battery power and stops the previous direction first.
func (c *batteryPowerController) SetBatteryPower(power float64) error {
	if math.IsNaN(power) || math.IsInf(power, 0) {
		return fmt.Errorf("invalid battery power: %v", power)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// direction must follow the written value, which the setters round
	power = math.Round(power)

	switch {
	case power < 0:
		if c.charge == nil {
			return api.ErrNotAvailable
		}
		if c.direction > 0 {
			if err := c.discharge(0); err != nil {
				return err
			}
		}
		if err := c.setDirectionalPower(-1, -power, c.charge, c.chargeUpdate); err != nil {
			return err
		}

	case power > 0:
		if c.discharge == nil {
			return api.ErrNotAvailable
		}
		if c.direction < 0 {
			if err := c.charge(0); err != nil {
				return err
			}
		}
		if err := c.setDirectionalPower(1, power, c.discharge, c.dischargeUpdate); err != nil {
			return err
		}

	default:
		var directionErr error
		switch c.direction {
		case -1:
			directionErr = c.charge(0)
		case 1:
			directionErr = c.discharge(0)
		default:
			if !c.initialized {
				if c.charge != nil {
					directionErr = errors.Join(directionErr, c.charge(0))
				}
				if c.discharge != nil {
					directionErr = errors.Join(directionErr, c.discharge(0))
				}
			}
		}
		var stopErr error
		if c.stop != nil {
			stopErr = c.stop(0)
		}
		if directionErr == nil {
			// the stopped direction must not be resumed by an update-only write
			c.lastFullWrite = time.Time{}
		}
		if err := errors.Join(directionErr, stopErr); err != nil {
			return err
		}
		c.direction = 0
		c.initialized = true
	}

	return nil
}

type batteryPowerLimits struct {
	MaxChargePower    float64
	MaxDischargePower float64
}

// var _ api.BatteryPowerLimiter = (*batteryPowerLimits)(nil)

// Decorator returns an api.BatteryPowerLimiter decorator
func (m *batteryPowerLimits) Decorator() func() (float64, float64, error) {
	if m.MaxChargePower == 0 && m.MaxDischargePower == 0 {
		return nil
	}
	if m.MaxChargePower == 0 || m.MaxDischargePower == 0 {
		warnPartialPowerLimits(context.Background())
		return nil
	}
	return func() (float64, float64, error) {
		return m.MaxChargePower, m.MaxDischargePower, nil
	}
}

type batteryPowerLimitsCtx struct {
	MaxChargePower    any // static W value or float plugin
	MaxDischargePower any // static W value or float plugin
}

// var _ api.BatteryPowerLimiter = (*batteryPowerLimitsCtx)(nil)

// Decorator returns an api.BatteryPowerLimiter decorator. Each limit may be a
// static number or a float plugin config; either unset means not configured.
func (m *batteryPowerLimitsCtx) Decorator(ctx context.Context) (func() (float64, float64, error), error) {
	charge, err := resolveFloat(ctx, m.MaxChargePower)
	if err != nil {
		return nil, err
	}
	discharge, err := resolveFloat(ctx, m.MaxDischargePower)
	if err != nil {
		return nil, err
	}
	if charge == nil && discharge == nil {
		return nil, nil
	}
	if charge == nil || discharge == nil {
		warnPartialPowerLimits(ctx)
		return nil, nil
	}
	return floatPair(charge, discharge), nil
}

// warnPartialPowerLimits warns that a single power limit is ignored without the other
func warnPartialPowerLimits(ctx context.Context) {
	util.ContextLoggerWithDefault(ctx, util.NewLogger("battery")).WARN.Println("maxchargepower and maxdischargepower must both be configured, ignoring power limit")
}

type batterySocLimits struct {
	MinSoc, MaxSoc float64
}

// var _ api.BatterySocLimiter = (*batterySocLimits)(nil)

// Decorator returns an api.BatterySocLimiter decorator. The neutral defaults
// (0/0 or 0/100) mean no limits configured.
func (m *batterySocLimits) Decorator() func() (float64, float64, error) {
	if m.MinSoc == 0 && (m.MaxSoc == 0 || m.MaxSoc == 100) {
		return nil
	}
	return func() (float64, float64, error) {
		return m.MinSoc, m.MaxSoc, nil
	}
}

// batteryModesSocLimit are the modes implementable via soc limit
var batteryModesSocLimit = implement.BatteryModes(api.BatteryNormal, api.BatteryHoldDischarge, api.BatteryCharge)

// batteryModes converts the keys the battery mode setter switches on into modes.
// Keys that are not a battery mode are ignored.
func batteryModes(keys []int64) []api.BatteryMode {
	res := make([]api.BatteryMode, 0, len(keys))
	for _, v := range keys {
		if mode := api.BatteryMode(v); mode != api.BatteryUnknown && mode.IsABatteryMode() {
			res = append(res, mode)
		}
	}

	return res
}

// errInvalidBatteryMode reports a mode the setter does not implement. The
// controller announces its modes, so reaching a setter with any other is a bug.
func errInvalidBatteryMode(mode api.BatteryMode) error {
	return fmt.Errorf("invalid battery mode: %s", mode)
}

// declaredBatteryModes converts the mode names declared in the config into modes
func declaredBatteryModes(names []string) ([]api.BatteryMode, error) {
	res := make([]api.BatteryMode, 0, len(names))
	for _, name := range names {
		mode, err := api.BatteryModeString(strings.TrimSpace(name))
		if err != nil {
			return nil, err
		}
		if mode == api.BatteryUnknown {
			return nil, fmt.Errorf("invalid battery mode: %s", name)
		}
		res = append(res, mode)
	}

	return res, nil
}

// LimitController returns an api.BatteryController decorator
func (m *batterySocLimits) LimitController(socG func() (float64, error), limitSocS func(float64) error) func(api.BatteryMode) error {
	return func(mode api.BatteryMode) error {
		switch mode {
		case api.BatteryNormal:
			return limitSocS(m.MinSoc)

		case api.BatteryHoldDischarge:
			soc, err := socG()
			if err != nil {
				return err
			}
			return limitSocS(min(100, max(soc, m.MinSoc)))

		case api.BatteryCharge:
			return limitSocS(m.MaxSoc)

		// BatteryHoldCharge implementable via limit soc
		default:
			return errInvalidBatteryMode(mode)
		}
	}
}

type batterySocLimitsCtx struct {
	MinSoc, MaxSoc any // static % value or float plugin
}

// var _ api.BatterySocLimiter = (*batterySocLimitsCtx)(nil)

func (m *batterySocLimitsCtx) getters(ctx context.Context) (func() (float64, error), func() (float64, error), error) {
	minG, err := resolveFloat(ctx, m.MinSoc)
	if err != nil {
		return nil, nil, err
	}
	maxG, err := resolveFloat(ctx, m.MaxSoc)
	if err != nil {
		return nil, nil, err
	}
	return minG, maxG, nil
}

// Decorator returns an api.BatterySocLimiter decorator. Each limit may be a
// static number or a float plugin config; both unset means not configured.
func (m *batterySocLimitsCtx) Decorator(ctx context.Context) (func() (float64, float64, error), error) {
	minG, maxG, err := m.getters(ctx)
	if err != nil {
		return nil, err
	}
	if minG == nil && maxG == nil {
		return nil, nil
	}
	return floatPair(minG, maxG), nil
}

// LimitController returns an api.BatteryController decorator
func (m *batterySocLimitsCtx) LimitController(ctx context.Context, socG func() (float64, error), limitSocS func(float64) error) (func(api.BatteryMode) error, error) {
	minG, maxG, err := m.getters(ctx)
	if err != nil {
		return nil, err
	}
	return func(mode api.BatteryMode) error {
		switch mode {
		case api.BatteryNormal:
			minSoc, err := floatOr0(minG)
			if err != nil {
				return err
			}
			return limitSocS(minSoc)

		case api.BatteryHoldDischarge:
			soc, err := socG()
			if err != nil {
				return err
			}
			minSoc, err := floatOr0(minG)
			if err != nil {
				return err
			}
			return limitSocS(min(100, max(soc, minSoc)))

		case api.BatteryCharge:
			maxSoc, err := floatOr0(maxG)
			if err != nil {
				return err
			}
			return limitSocS(maxSoc)

		// BatteryHoldCharge not implementable via limit soc
		default:
			return errInvalidBatteryMode(mode)
		}
	}, nil
}
