package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type measurement struct {
	Status string   `json:"status"`
	Score  *float64 `json:"score"`
	Checks []struct {
		Name  string `json:"name"`
		Score *int   `json:"score"`
	} `json:"checks"`
}

func readMeasurement(path string) (measurement, map[string]int, error) {
	var m measurement
	raw, err := readFile(path)
	if err != nil {
		return m, nil, err
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, nil, err
	}
	if m.Status == "pending" {
		return m, nil, errors.New("first measurement is pending")
	}
	if m.Score == nil || *m.Score < 0 || *m.Score > 10 {
		return m, nil, errors.New("missing or invalid overall score")
	}
	if len(m.Checks) == 0 {
		return m, nil, errors.New("missing check scores")
	}
	checks := make(map[string]int, len(m.Checks))
	for _, check := range m.Checks {
		if check.Name == "" || strings.TrimSpace(check.Name) != check.Name || check.Score == nil || *check.Score < -1 || *check.Score > 10 {
			return m, nil, fmt.Errorf("missing or invalid check score for %q", check.Name)
		}
		if _, exists := checks[check.Name]; exists {
			return m, nil, fmt.Errorf("duplicate check %s", check.Name)
		}
		checks[check.Name] = *check.Score
	}
	return m, checks, nil
}

func readFile(path string) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(filepath.Base(path))
}

func run(args []string) error {
	if len(args) != 2 {
		return errors.New("usage: openssfscorecard BASELINE RESULT")
	}
	result, scores, err := readMeasurement(args[1])
	if err != nil {
		return fmt.Errorf("result: %w", err)
	}
	baseline, previous, err := readMeasurement(args[0])
	if err != nil {
		return fmt.Errorf("baseline: %w", err)
	}

	var problems []error
	if *result.Score < *baseline.Score {
		problems = append(problems, fmt.Errorf("overall score fell from %g to %g", *baseline.Score, *result.Score))
	}
	for _, name := range slices.Sorted(maps.Keys(previous)) {
		now, present := scores[name]
		switch {
		case !present:
			problems = append(problems, fmt.Errorf("missing check %s", name))
		case now < previous[name]:
			problems = append(problems, fmt.Errorf("%s score fell from %d to %d", name, previous[name], now))
		}
	}
	return errors.Join(problems...)
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
