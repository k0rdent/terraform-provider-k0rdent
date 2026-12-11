package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type budget struct {
	Parallelism            int                           `json:"parallelism"`
	MaxRequestsPerResource map[string]float64            `json:"max_requests_per_resource"`
	MaxListReads           map[string]map[string]int     `json:"max_list_reads"`
	GrowthReference        int                           `json:"growth_reference"`
	MaxGrowth              map[string]float64            `json:"max_growth"`
	MaxSeconds             map[string]map[string]float64 `json:"max_seconds"`
}

func readBudget(path string) (budget, error) {
	var b budget
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return b, err
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return b, fmt.Errorf("%s: %w", path, err)
	}
	if b.Parallelism <= 0 {
		return b, fmt.Errorf("%s names no parallelism to check at", path)
	}
	return b, nil
}

func (r results) checkCoverage(b budget) error {
	if r.Repeat <= 0 || len(r.Kinds) == 0 {
		return errors.New("the results omit the completed benchmark's sizes or positive repeat count")
	}
	var largest int
	for size := range r.Kinds {
		if size <= 0 {
			return fmt.Errorf("invalid benchmark size %d", size)
		}
		largest = max(largest, size)
		for _, phase := range []string{phaseApply, "plan", phaseRefresh, phaseDestroy} {
			runs := r.Repeat
			if phase == phaseApply || phase == phaseDestroy {
				runs = 1
			}
			m, found := r.find(size, b.Parallelism, phase)
			haveRequestRuns := len(m.RequestRuns) == runs || runs == 1 && len(m.RequestRuns) == 0
			if !found || m.Seconds <= 0 || len(m.Runs) != runs || !haveRequestRuns {
				return fmt.Errorf("results lack %d complete %s run(s) at size %d and -parallelism=%d", runs, phase, size, b.Parallelism)
			}
		}
	}
	if largest <= b.GrowthReference {
		return nil
	}
	for phase := range b.MaxGrowth {
		m, found := r.find(b.GrowthReference, b.Parallelism, phase)
		if !found || m.Seconds <= 0 {
			return fmt.Errorf("results lack the %s growth reference at size %d", phase, b.GrowthReference)
		}
	}
	return nil
}

func (b budget) check(r results) []string {
	var out []string
	measured := false
	ref := map[string]measurement{}
	for _, m := range r.Measurements {
		if m.Parallelism != b.Parallelism {
			continue
		}
		measured = true
		if m.Size == b.GrowthReference {
			ref[m.Phase] = m
		}
		out = append(out, b.checkRequests(m)...)
		if limit, ok := b.MaxSeconds[fmt.Sprint(m.Size)][m.Phase]; ok && m.Seconds > limit {
			out = append(out, fmt.Sprintf("%s at %d resources took %.2fs, over the %.0fs budgeted",
				m.Phase, m.Size, m.Seconds, limit))
		}
	}
	if !measured {
		return []string{fmt.Sprintf("nothing was measured at -parallelism=%d, which the budget is checked at", b.Parallelism)}
	}
	for _, m := range r.Measurements {
		limit, ok := b.MaxGrowth[m.Phase]
		base, haveBase := ref[m.Phase]
		if !ok || !haveBase || m.Parallelism != b.Parallelism || m.Size <= b.GrowthReference || base.Seconds <= 0 {
			continue
		}
		growth := (m.Seconds / float64(m.Size)) / (base.Seconds / float64(base.Size))
		if growth > limit {
			out = append(out, fmt.Sprintf("%s took %.2f times as long a resource at %d resources as at %d, over the %.2f budgeted: the work isn't linear in the configuration's size",
				m.Phase, growth, m.Size, base.Size, limit))
		}
	}
	return out
}

func (b budget) checkRequests(m measurement) []string {
	if len(m.RequestRuns) == 0 {
		return b.checkRequest(m, m.Requests, m.PerResource)
	}
	var breaches []string
	for i, counts := range m.RequestRuns {
		perResource := float64(counts.Total-counts.Mints) / float64(m.Size)
		for _, breach := range b.checkRequest(m, counts, perResource) {
			breaches = append(breaches, fmt.Sprintf("repeat %d: %s", i+1, breach))
		}
	}
	return breaches
}

func (b budget) checkRequest(m measurement, counts requestCounts, perResource float64) []string {
	var breaches []string
	if limit, ok := b.MaxRequestsPerResource[m.Phase]; ok && perResource > limit {
		breaches = append(breaches, fmt.Sprintf("%s at %d resources made %.2f requests a resource, over the %.2f budgeted",
			m.Phase, m.Size, perResource, limit))
	}
	if limit, ok := b.MaxListReads[fmt.Sprint(m.Size)][m.Phase]; ok && counts.ListReads > limit {
		breaches = append(breaches, fmt.Sprintf("%s at %d resources read %d lists, over the %d budgeted (%v)",
			m.Phase, m.Size, counts.ListReads, limit, counts.Lists))
	}
	return breaches
}
