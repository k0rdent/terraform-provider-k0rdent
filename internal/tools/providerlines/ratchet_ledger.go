package main

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"strconv"
	"strings"
)

func ledgerRows(tree fs.FS, name string, width int, optional bool) ([][]string, error) {
	raw, err := fs.ReadFile(tree, name)
	if optional && errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rows [][]string
	seen := map[string]bool{}
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		for j, value := range fields {
			fields[j] = strings.TrimSpace(value)
		}
		key := strings.Join(fields, "\t")
		if len(fields) != width || strings.Contains("\t"+key+"\t", "\t\t") || seen[key] {
			return nil, fmt.Errorf("%s:%d: expected %d nonempty tab-separated fields in a unique row", name, i+1, width)
		}
		seen[key] = true
		rows = append(rows, fields)
	}
	return rows, nil
}

func metricIndex(product, measure string) (int, error) {
	for i, key := range sizeMetrics {
		if key.product == product && key.name == measure {
			return i, nil
		}
	}
	return 0, fmt.Errorf("unknown code-size measure %s %s", product, measure)
}

func parseSize(value string, metric int) (float64, error) {
	lines, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(lines) || math.IsInf(lines, 0) || lines < 0 || formatSize(metric, lines) != value {
		return 0, fmt.Errorf("invalid code-size value %q for %s", value, sizeMetrics[metric].label)
	}
	return lines, nil
}

func readSizes(tree fs.FS, name string) (sizes, error) {
	var values sizes
	rows, err := ledgerRows(tree, name, 3, false)
	if err != nil {
		return values, err
	}
	if len(rows) != len(values) {
		return values, fmt.Errorf("%s must contain one row for each of the %d measures", name, len(values))
	}
	seen := map[int]bool{}
	for _, row := range rows {
		i, keyErr := metricIndex(row[0], row[1])
		if keyErr != nil {
			return values, keyErr
		}
		if seen[i] {
			return values, fmt.Errorf("%s has a duplicate row for %s", name, sizeMetrics[i].label)
		}
		values[i], err = parseSize(row[2], i)
		if err != nil {
			return values, err
		}
		seen[i] = true
	}
	return values, nil
}

func readSizeReasons(tree fs.FS, optional bool) ([]sizeReason, error) {
	fields, err := ledgerRows(tree, sizeReasons, 6, optional)
	if err != nil {
		return nil, err
	}
	var rows []sizeReason
	for _, field := range fields {
		i, keyErr := metricIndex(field[0], field[1])
		if keyErr != nil {
			return nil, keyErr
		}
		from, errFrom := parseSize(field[2], i)
		to, errTo := parseSize(field[3], i)
		if numberErr := validPR(field[4]); errFrom != nil || errTo != nil || numberErr != nil {
			return nil, fmt.Errorf("%s: %w", sizeReasons, errors.Join(errFrom, errTo, numberErr))
		}
		if from == to {
			return nil, fmt.Errorf("%s: %s reason must record a change", sizeReasons, sizeMetrics[i].label)
		}
		rows = append(rows, sizeReason{i, from, to, field[4], field[5]})
	}
	return rows, nil
}

func readRemovedTests(tree fs.FS, optional bool) ([]removedTest, error) {
	fields, err := ledgerRows(tree, removedTests, 4, optional)
	if err != nil {
		return nil, err
	}
	var rows []removedTest
	for _, field := range fields {
		if !strings.HasPrefix(field[0], "Test") || !trackedTestPackage(field[1]) {
			return nil, fmt.Errorf("%s: expected a Test name and repository-relative package, got %q %q", removedTests, field[0], field[1])
		}
		if err := validPR(field[3]); err != nil {
			return nil, fmt.Errorf("%s: %w", removedTests, err)
		}
		rows = append(rows, removedTest{testName{field[0], field[1]}, field[2], field[3]})
	}
	return rows, nil
}

func validPR(value string) error {
	number, err := strconv.Atoi(value)
	if err != nil || number < 1 || strconv.Itoa(number) != value {
		return fmt.Errorf("expected a pull request number, got %q", value)
	}
	return nil
}

func trackedTestPackage(pkg string) bool {
	return pkg == "internal/provider" || strings.HasPrefix(pkg, "internal/provider/") ||
		pkg == "internal/k0rdent" || strings.HasPrefix(pkg, "internal/k0rdent/")
}
