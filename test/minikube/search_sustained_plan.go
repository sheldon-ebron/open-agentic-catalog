//go:build minikube

package main

import (
	"fmt"
	"slices"
	"strconv"

	"github.com/open-agentic-catalog/open-agentic-catalog/test/performance/arrival"
)

type rateHistory struct {
	passed    [2][]int
	rejected  [2]map[int]bool
	confirmed [2]int
}

func (h *rateHistory) observe(rate int, a arrival.Assessment) {
	if a.Limit != "" || a.Protective {
		return
	}
	for i, pass := range []bool{a.OneSecond, a.Combined} {
		if pass && !slices.Contains(h.passed[i], rate) {
			h.passed[i] = append(h.passed[i], rate)
		}
	}
}

func (h *rateHistory) candidate(i int) int {
	best := 0
	for _, rate := range h.passed[i] {
		if !h.rejected[i][rate] && rate > best {
			best = rate
		}
	}
	return best
}

// Retry an inconclusive measurement once. Preserve each established miss across retries.
// All attempts (including warm-up and a rejected run) remain in the report.
func assessSteady(run stageFn, kind string, rate int, result *steadyRates) (arrival.Assessment, error) {
	plan := arrival.Stage{Kind: kind, Rate: rate}
	a, err := run(plan)
	if err == nil && a.Limit != "" && !a.Protective && !(a.OneSecondMiss && a.CombinedMiss) {
		first := a
		result.Limits = append(result.Limits, fmt.Sprintf("%s %d/s: %s (repeated)", kind, rate, a.Limit))
		a, err = run(plan)
		a.OneSecondMiss = first.OneSecondMiss || a.OneSecondMiss
		a.CombinedMiss = first.CombinedMiss || a.CombinedMiss
		a.OneSecond = a.OneSecond && !a.OneSecondMiss
		a.Combined = a.Combined && !a.CombinedMiss
	}
	if err == nil && kind != "warmup" {
		for i, missed := range []bool{a.OneSecondMiss, a.CombinedMiss} {
			if missed && (result.FirstMiss[i] == 0 || rate < result.FirstMiss[i]) {
				result.FirstMiss[i] = rate
			}
		}
	}
	if a.Limit != "" || a.Protective {
		result.Limits = append(result.Limits, fmt.Sprintf("%s %d/s: protective=%t %s", kind, rate, a.Protective, a.Limit))
	}
	return a, err
}

func sweepSteady(run stageFn, h *rateHistory, result *steadyRates, maximum int) error {
	warm, err := assessSteady(run, "warmup", 10, result)
	if err != nil || warm.Limit != "" || warm.Protective {
		return err
	}
	ceiling := 0
	protective := false
	for _, step := range []int{10, 20, 40, 80, 120, 160} {
		rate := min(step, maximum)
		a, err := assessSteady(run, "sweep", rate, result)
		if err != nil {
			return err
		}
		h.observe(rate, a)
		if a.Limit != "" || a.Protective {
			ceiling = rate
			protective = a.Protective
			break
		}
		if rate == maximum || !a.OneSecond && !a.Combined {
			break
		}
	}
	if len(h.passed[0]) == 0 || len(h.passed[1]) == 0 {
		a, err := assessSteady(run, "sweep", 5, result)
		if err != nil {
			return err
		}
		h.observe(5, a)
		if a.Limit != "" || a.Protective {
			return nil
		}
	}
	var mids []int
	for i, high := range result.FirstMiss {
		// Back down once inside an unresolved interval. A missed generator
		// slot gives a measurement ceiling, never an objective miss.
		if high == 0 && !protective {
			high = ceiling
		}
		low := 0
		for _, p := range h.passed[i] {
			if p < high && p > low {
				low = p
			}
		}
		if low == 0 || high-low < 2 {
			continue
		}
		mid := (low + high) / 2
		if !slices.Contains(mids, mid) {
			mids = append(mids, mid)
		}
	}
	slices.Sort(mids)
	for _, rate := range mids {
		a, err := assessSteady(run, "midpoint", rate, result)
		if err != nil {
			return err
		}
		h.observe(rate, a)
		if a.Limit != "" || a.Protective {
			return nil
		}
	}
	var repeated []int
	for _, rate := range result.FirstMiss {
		if rate == 0 || ceiling != 0 && rate >= ceiling || slices.Contains(repeated, rate) {
			continue
		}
		repeated = append(repeated, rate)
		a, err := assessSteady(run, "repeat", rate, result)
		if err != nil {
			return err
		}
		if a.Limit != "" || a.Protective {
			return nil
		}
		for j, pass := range []bool{a.OneSecond, a.Combined} {
			if pass && result.FirstMiss[j] == rate {
				result.Limits = append(result.Limits, fmt.Sprintf("objective %d: miss at %d/s passed on repeat", j+1, rate))
			}
		}
	}
	return nil
}

func scheduleSteady(results map[int]*steadyRates, visit visitFn) error {
	hist := map[int]*rateHistory{}
	for _, n := range []int{2, 3} {
		h := &rateHistory{rejected: [2]map[int]bool{{}, {}}}
		hist[n] = h
		if err := visit(n, "sweep", func(run stageFn) error { return sweepSteady(run, h, results[n], results[n].MaxRPS) }); err != nil {
			return err
		}
	}
	// Freeze each candidate before the two independent visits. A failed
	// confirmation advances only that objective to its next lower measured rate.
	for batch := 1; ; batch++ {
		candidates := map[int][2]int{}
		matched := map[int][2]int{}
		needed := false
		for _, n := range []int{2, 3} {
			var c [2]int
			for i := range c {
				if hist[n].confirmed[i] == 0 {
					c[i] = hist[n].candidate(i)
					needed = needed || c[i] > 0
				}
			}
			candidates[n] = c
		}
		if !needed {
			break
		}
		for round, order := range [][]int{{2, 3}, {3, 2}} {
			for _, n := range order {
				c := candidates[n]
				var rates []int
				for i, rate := range c {
					if rate > 0 && !hist[n].rejected[i][rate] && !slices.Contains(rates, rate) {
						rates = append(rates, rate)
					}
				}
				if len(rates) == 0 {
					continue
				}
				slices.Sort(rates)
				err := visit(n, "confirmation-"+strconv.Itoa(batch)+"-"+strconv.Itoa(round+1), func(run stageFn) error {
					warm, err := assessSteady(run, "warmup", 10, results[n])
					if err != nil {
						return err
					}
					blocked := warm.Limit != "" || warm.Protective
					for _, rate := range rates {
						var a arrival.Assessment
						if !blocked {
							a, err = assessSteady(run, "confirm", rate, results[n])
							if err != nil {
								return err
							}
							blocked = a.Limit != "" || a.Protective
						}
						m := matched[n]
						for i, pass := range []bool{a.OneSecond, a.Combined} {
							if c[i] != rate {
								continue
							}
							if pass {
								m[i]++
							} else {
								hist[n].rejected[i][rate] = true
							}
						}
						matched[n] = m
					}
					return nil
				})
				if err != nil {
					return err
				}
			}
		}
		for _, n := range []int{2, 3} {
			for i, count := range matched[n] {
				if count == 2 {
					hist[n].confirmed[i] = candidates[n][i]
				}
			}
		}
	}
	for _, n := range []int{2, 3} {
		results[n].One, results[n].Combined = hist[n].confirmed[0], hist[n].confirmed[1]
	}
	return nil
}
