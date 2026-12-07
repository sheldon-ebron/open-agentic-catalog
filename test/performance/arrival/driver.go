// Package arrival drives bounded, open-loop Search trials in the owned test fixture.
package arrival

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Phase changes the offered rate without draining or replacing the client pool.
type Phase struct {
	Name    string `json:"name"`
	Rate    int    `json:"targetRps"`
	Seconds int    `json:"seconds"`
}

type Config struct {
	Phases                []Phase `json:"phases"`
	WindowSeconds         int     `json:"windowSeconds"`
	InFlight              int     `json:"inFlightLimit"`
	ReportRequestDuration bool    `json:"reportRequestDuration,omitempty"`
}

func (c Config) validate() error {
	if len(c.Phases) == 0 || len(c.Phases) > 128 || c.InFlight < 1 || c.InFlight > 128 || (c.WindowSeconds != 1 && c.WindowSeconds != 10 && c.WindowSeconds != 60) {
		return errors.New("invalid arrival configuration")
	}
	total, seconds := 0, 0
	for _, p := range c.Phases {
		if len(p.Name) == 0 || len(p.Name) > 40 || p.Seconds < 1 || p.Seconds > 2700 || p.Seconds%c.WindowSeconds != 0 || p.Rate < 1 || p.Rate > 160 {
			return errors.New("invalid arrival phase")
		}
		seconds += p.Seconds
		total += p.Rate * p.Seconds
	}
	if seconds > 2700 || total > 200000 {
		return errors.New("arrival schedule exceeds trial budget")
	}
	return nil
}

// Response timestamps the bounded body read before checking its correctness.
// ConnectionWait is present only when the transport actually obtained a connection.
type Response struct {
	Outcome        string
	Received       time.Time
	ConnectionWait *time.Duration
	StatusCode     string
}

const (
	Correct   = "correct"
	Incorrect = "incorrectBody"
	HTTPError = "httpError"
	Timeout   = "timeout"
	Transport = "transport"
	Canceled  = "canceled"
)

type slot struct {
	offset   time.Duration
	due      time.Time
	start    time.Time
	checked  time.Time
	lag      time.Duration
	missed   string
	response Response
}

// A slot expires at the next scheduled arrival. Recheck on goroutine
// dispatch so a delayed worker also cannot send an obsolete request.
func (s *slot) onTime(now, next time.Time) bool {
	s.lag = now.Sub(s.due)
	if !now.Before(next) {
		s.missed = "late"
		return false
	}
	return true
}

// Group stops new arrivals in every participating schedule on the first
// incorrect result. Already-started requests retain their own deadlines.
type Group struct {
	stopped chan struct{}
	reason  string
	once    sync.Once
}

func NewGroup() *Group { return &Group{stopped: make(chan struct{})} }

func (g *Group) stopReason(ctx context.Context) string {
	select {
	case <-g.stopped:
		return g.reason
	default:
	}
	if ctx.Err() != nil {
		return Canceled
	}
	return ""
}

func (g *Group) stop(reason string) { g.once.Do(func() { g.reason = reason; close(g.stopped) }) }

// Run schedules from a single monotonic epoch. A busy client never queues work.
// Each started exchange must honor its context, including while reading the body.
// A shared monotonic epoch aligns independent workload and probe schedules.
// A zero epoch selects the time immediately after schedule allocation.
func (g *Group) Run(ctx context.Context, c Config, deadline time.Duration, origin time.Time, request func(context.Context) Response) (Report, error) {
	return g.run(ctx, c, deadline, origin, request, nil, nil)
}

func (g *Group) run(ctx context.Context, c Config, deadline time.Duration, origin time.Time, request func(context.Context) Response, guard *loadGuard, spike *spikeSchedule) (Report, error) {
	if err := c.validate(); err != nil {
		return Report{}, err
	}
	if deadline <= 0 || deadline > time.Minute {
		return Report{}, errors.New("invalid request deadline")
	}
	planned := 0
	for _, p := range c.Phases {
		planned += p.Seconds * p.Rate
	}
	slots := make([]slot, 0, planned)
	offset := time.Duration(0)
	for _, p := range c.Phases {
		for i := range p.Seconds * p.Rate {
			slots = append(slots, slot{offset: offset + time.Duration(i)*time.Second/time.Duration(p.Rate)})
		}
		offset += time.Duration(p.Seconds) * time.Second
	}
	// Establish the epoch after allocating the schedule.
	if origin.IsZero() {
		origin = time.Now()
	}

	var workers sync.WaitGroup
	active := make(chan struct{}, c.InFlight)
	timer := time.NewTimer(0)
	defer timer.Stop()
	wait := func(at time.Time) bool {
		if delay := time.Until(at); delay > 0 {
			timer.Reset(delay)
			select {
			case <-timer.C:
			case <-g.stopped:
				return false
			case <-ctx.Done():
				return false
			}
		}
		return g.stopReason(ctx) == ""
	}
	end := origin.Add(offset)
	for i := 0; i < len(slots); i++ {
		s := &slots[i]
		s.due = origin.Add(s.offset)
		if !wait(s.due) {
			break
		}
		if spike != nil && s.offset%time.Second == 0 {
			if spike.adjust(g, i, &c, &slots, &end, origin) {
				break
			}
			s = &slots[i]
			s.due = origin.Add(s.offset)
		}
		if guard != nil && guard.check(time.Since(origin)) {
			g.stop(ProtectiveStop)
			break
		}
		next := end
		if i+1 < len(slots) {
			next = origin.Add(slots[i+1].offset)
		}
		if !s.onTime(time.Now(), next) {
			continue
		}
		select {
		case active <- struct{}{}:
			workers.Go(func() {
				defer func() { <-active }()
				start := time.Now()
				if g.stopReason(ctx) != "" || !s.onTime(start, next) {
					return
				}
				s.start = start
				if spike != nil && !spike.probe && s.offset >= SpikeBaseSeconds*time.Second && s.offset < time.Duration(spike.drop.Load())*time.Second {
					spike.peak.started(s.offset - SpikeBaseSeconds*time.Second)
				}
				bounded, done := context.WithTimeout(ctx, deadline)
				defer done()
				if guard != nil {
					guard.started(s.offset)
				}
				s.response = request(bounded)
				if guard != nil && s.response.Outcome == Correct {
					guard.correct(s.offset, s.response.Received.Sub(origin))
				}
				s.checked = time.Now()
				if spike != nil {
					spike.observe(s, origin)
				}
				if s.response.Outcome == Incorrect {
					g.stop(Incorrect)
				}
			})
		default:
			s.missed = "busy"
		}
	}
	wait(end)
	issuanceEnded := time.Now()
	workers.Wait()
	if spike != nil {
		spike.finish(c, origin, slots)
	}
	return summarize(c, origin, slots, issuanceEnded, time.Now(), g.stopReason(ctx))
}
