package main

import (
	"bufio"
	"bytes"
	"context"
	"os/exec"
	"strconv"

	"strings"
	"sync"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

type sampler struct {
	provider  string
	terraform int
	interval  time.Duration

	mu           sync.Mutex
	providerRSS  int64
	terraformRSS int64
	providerCPU  map[string]float64
}

func (s *sampler) run(ctx context.Context) {
	t := time.NewTicker(s.interval)
	defer t.Stop()
	for {
		s.sample()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *sampler) sample() {
	out, err := exec.Command("ps", "-axo", "pid=,rss=,time=,args=").Output()
	if err == nil {
		s.observe(parsePS(out))
	}
}

func (s *sampler) observe(rows []psRow) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.providerCPU == nil {
		s.providerCPU = map[string]float64{}
	}
	for _, p := range rows {
		switch {
		case p.args == s.provider:
			s.providerRSS = max(s.providerRSS, p.rssKiB)
			s.providerCPU[p.pid] = max(s.providerCPU[p.pid], p.cpu)
		case p.pid == strconv.Itoa(s.terraform):
			s.terraformRSS = max(s.terraformRSS, p.rssKiB)
		}
	}
}

func (s *sampler) figures() (providerMiB, terraformMiB, providerCPU float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.providerCPU {
		providerCPU += c
	}
	return float64(s.providerRSS) / 1024, float64(s.terraformRSS) / 1024, providerCPU
}

type psRow struct {
	pid    string
	rssKiB int64
	cpu    float64
	args   string
}

func parsePS(out []byte) []psRow {
	var rows []psRow
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 4 {
			continue
		}
		rss, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil {
			continue
		}
		rows = append(rows, psRow{pid: f[0], rssKiB: rss, cpu: cpuSeconds(f[2]), args: f[3]})
	}
	return rows
}

func cpuSeconds(s string) float64 {
	var days float64
	if d, rest, ok := strings.Cut(s, "-"); ok {
		n, err := strconv.ParseFloat(d, 64)
		if err != nil {
			return 0
		}
		days, s = n, rest
	}
	total := days * 86400
	unit := 1.0
	parts := strings.Split(s, ":")
	for i := len(parts) - 1; i >= 0; i-- {
		n, err := strconv.ParseFloat(parts[i], 64)
		if err != nil {
			return 0
		}
		total += n * unit
		unit *= 60
	}
	return total
}

func cpuOf(pid int) float64 {
	// #nosec G204 -- Pin checks the selected ps path is an absolute regular file. The PID is an integer passed as the value of -p and the output field is fixed.
	cmd := exec.Command("ps", "-o", "time=", "-p", strconv.Itoa(pid))
	if err := execpath.Pin(cmd); err != nil {
		return 0
	}
	out, err := cmd.Output()
	if err != nil {
		return 0
	}
	return cpuSeconds(strings.TrimSpace(string(out)))
}
