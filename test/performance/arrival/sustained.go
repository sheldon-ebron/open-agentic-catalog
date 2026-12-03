package arrival

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
)

// Stage selects only the maintained steady-load cases. A visit gets a fresh
// connection pool, a warm-up, and an independently enforced finite budget.
type Stage struct {
	Kind string `json:"kind"`
	Rate int    `json:"rps"`
}

func (s Stage) Config() (Config, error) {
	var seconds int
	width := 10
	switch s.Kind {
	case "warmup":
		if s.Rate != 10 {
			return Config{}, errors.New("warm-up requires ten arrivals per second")
		}
		seconds = 30
	case "sweep", "midpoint", "repeat":
		seconds = 120
	case "hold":
		if !ValidDeliveryTarget(s.Rate - 1) {
			return Config{}, errors.New("qualification hold requires 51 or 101 arrivals per second")
		}
		seconds, width = 1800, 60
	case "confirm":
		seconds, width = 300, 60
	default:
		return Config{}, errors.New("unknown sustained stage")
	}
	c := Config{Phases: []Phase{{Name: s.Kind, Rate: s.Rate, Seconds: seconds}}, WindowSeconds: width, InFlight: Connections}
	return c, c.validate()
}

type Budget struct{ Requests, Seconds int }

func (b *Budget) Reserve(s Stage) error {
	if s.Kind == "hold" && *b != (Budget{Requests: 300, Seconds: 30}) {
		return errors.New("qualification hold requires only the fresh warm-up")
	}
	var c Config
	if s.Kind == "spike" {
		if s.Rate != SpikePeakRPS || *b != (Budget{}) {
			return errors.New("spike requires the fixed peak and a fresh visit")
		}
		c = spikeConfig(SpikePeakSeconds)
	} else {
		var err error
		c, err = s.Config()
		if err != nil {
			return err
		}
	}
	next := *b
	for _, p := range c.Phases {
		next.Requests += p.Rate * p.Seconds
		next.Seconds += p.Seconds
	}
	if next.Requests > 200000 || next.Seconds > 2700 {
		return errors.New("search visit exceeds its budget")
	}
	*b = next
	return nil
}

const ProtectiveStop = "severeDegradationOrNoUsefulResponses"

type guardWindow struct{ starts, timely, delivered atomic.Int64 }
type loadGuard struct {
	windows       []guardWindow
	rate, next    int
	severe, empty bool
}

const guardWidth = 10 * time.Second

func (g *loadGuard) started(offset time.Duration) { g.windows[offset/guardWidth].starts.Add(1) }
func (g *loadGuard) correct(offset, received time.Duration) {
	if received-offset <= 2*time.Second {
		g.windows[offset/guardWidth].timely.Add(1)
	}
	if i := int(received / guardWidth); i < len(g.windows) {
		g.windows[i].delivered.Add(1)
	}
}
func (g *loadGuard) check(elapsed time.Duration) bool {
	for g.next < len(g.windows) && elapsed >= time.Duration(g.next+1)*guardWidth+2*time.Second {
		w := &g.windows[g.next]
		g.next++
		issued := w.starts.Load() == int64(10*g.rate)
		severe := issued && 2*w.timely.Load() < int64(10*g.rate)
		empty := issued && w.delivered.Load() == 0
		stop := g.severe && severe || g.empty && empty
		g.severe, g.empty = severe, empty
		if stop {
			return true
		}
	}
	return false
}

// RunSustained enables the ten-second protective checks even when the report
// uses minute windows. Completed responses retain their original arrival time.
func (g *Group) RunSustained(ctx context.Context, s Stage, deadline time.Duration, origin time.Time, request func(context.Context) Response) (Report, error) {
	c, err := s.Config()
	if err != nil {
		return Report{}, err
	}
	p := c.Phases[0]
	guard := &loadGuard{windows: make([]guardWindow, p.Seconds/10), rate: p.Rate}
	return g.run(ctx, c, deadline, origin, request, guard, nil)
}

type StageResult struct {
	Work  Trial  `json:"workload"`
	Probe Report `json:"probe"`
}
