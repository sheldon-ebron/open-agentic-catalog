//go:build minikube

package main

import (
	"fmt"
	"slices"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/test/performance/arrival"
)

func TestSteadyConfirmationUsesIndependentLimitsAndReverseOrder(t *testing.T) {
	results := map[int]*steadyRates{2: {MaxRPS: 160}, 3: {MaxRPS: 160}}
	var confirm []string
	var repeated []int
	err := scheduleSteady(results, func(n int, name string, run func(stageFn) error) error {
		return run(func(s arrival.Stage) (arrival.Assessment, error) {
			if s.Kind == "confirm" {
				confirm = append(confirm, fmt.Sprintf("%d-%d", n, s.Rate))
			}
			if s.Kind == "repeat" {
				repeated = append(repeated, s.Rate)
			}
			a := arrival.Assessment{OneSecond: s.Rate <= 100, Combined: s.Rate <= 60}
			if n == 2 && name == "confirmation-1-2" && s.Rate == 100 {
				a.OneSecond = false
			}
			a.OneSecondMiss, a.CombinedMiss = !a.OneSecond, !a.Combined
			return a, nil
		})
	})
	if err != nil || results[2].One != 80 || results[2].Combined != 60 || results[3].One != 100 || results[3].Combined != 60 {
		t.Fatalf("%v: %+v %+v", err, results[2], results[3])
	}
	if !slices.Equal(confirm, []string{"2-60", "2-100", "3-60", "3-100", "3-60", "3-100", "2-60", "2-100", "2-80", "2-80"}) {
		t.Fatalf("confirmation order %v", confirm)
	}
	if !slices.Equal(repeated, []int{120, 80, 120, 80}) {
		t.Fatalf("failure repeats %v", repeated)
	}
}

func TestSteadyMeasurementLimitRetainsConfirmedLowerBound(t *testing.T) {
	r := map[int]*steadyRates{2: {MaxRPS: 160}, 3: {MaxRPS: 160}}
	attempts := 0
	err := scheduleSteady(r, func(n int, _ string, run func(stageFn) error) error {
		return run(func(s arrival.Stage) (arrival.Assessment, error) {
			if s.Rate > 40 {
				t.Fatal("escalated after driver limit")
			}
			if s.Rate == 40 {
				attempts++
				return arrival.Assessment{Limit: "missed slot"}, nil
			}
			return arrival.Assessment{OneSecond: true, Combined: true}, nil
		})
	})
	if err != nil || attempts != 4 || r[2].One != 30 || r[3].Combined != 30 || r[2].FirstMiss != [2]int{} || len(r[2].Limits) == 0 {
		t.Fatalf("bad limited result: %v %+v attempts=%d", err, r[2], attempts)
	}
}

func TestFreshFixtureConfirmsConfiguredCeilingWithoutRevisitingOverload(t *testing.T) {
	results := map[int]*steadyRates{2: {MaxRPS: 30}, 3: {MaxRPS: 20}}
	var rates []int
	err := scheduleSteady(results, func(n int, _ string, run func(stageFn) error) error {
		return run(func(s arrival.Stage) (arrival.Assessment, error) {
			if s.Rate > results[n].MaxRPS {
				t.Fatal("configured ceiling exceeded")
			}
			if n == 3 && s.Kind == "sweep" {
				rates = append(rates, s.Rate)
			}
			return arrival.Assessment{OneSecond: true, Combined: true}, nil
		})
	})
	if err != nil || !slices.Equal(rates, []int{10, 20}) || results[2].One != 30 || results[3].Combined != 20 || results[3].FirstMiss != [2]int{} {
		t.Fatalf("wrong lower-bound qualification: %v, %v, %+v", err, rates, results)
	}
}

func TestConfirmationCannotRetryAwayAMeasuredDeadlineMiss(t *testing.T) {
	for _, tc := range []struct {
		name      string
		miss      arrival.Assessment
		want      [2]int
		attempts  int
		firstMiss [2]int
	}{
		{"both objectives missed", arrival.Assessment{OneSecondMiss: true, CombinedMiss: true}, [2]int{10, 10}, 1, [2]int{20, 20}},
		{"only one second missed", arrival.Assessment{OneSecondMiss: true}, [2]int{10, 20}, 2, [2]int{20, 0}},
		{"only combined missed", arrival.Assessment{CombinedMiss: true}, [2]int{20, 10}, 2, [2]int{0, 20}},
		{"inconclusive workload", arrival.Assessment{}, [2]int{20, 20}, 2, [2]int{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			results := map[int]*steadyRates{2: {MaxRPS: 20}, 3: {MaxRPS: 20}}
			attempts := 0
			err := scheduleSteady(results, func(n int, purpose string, run func(stageFn) error) error {
				return run(func(s arrival.Stage) (arrival.Assessment, error) {
					if n == 2 && purpose == "confirmation-1-2" && s.Kind == "confirm" && s.Rate == 20 {
						attempts++
						if attempts == 1 {
							a := tc.miss
							a.Limit = "incomplete independent probe arrivals or observations"
							return a, nil
						}
					}
					return arrival.Assessment{OneSecond: true, Combined: true}, nil
				})
			})
			two, three := results[2], results[3]
			if err != nil || [2]int{two.One, two.Combined} != tc.want || attempts != tc.attempts || two.FirstMiss != tc.firstMiss || three.One != 20 || three.Combined != 20 {
				t.Fatalf("unexpected confirmation: %v, two=%+v three=%+v attempts=%d", err, two, three, attempts)
			}
		})
	}
}
