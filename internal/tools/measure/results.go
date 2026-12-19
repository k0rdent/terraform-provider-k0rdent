package main

import (
	"crypto/sha256"
	"encoding/csv"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
)

const (
	notMeasured  = "not-measured"
	linesMeasure = "lines"
	sonarMeasure = "sonarqube"
)

var header = []string{"bucket", "measure", "total", "per_kloc", "method_digest", "commit"}

type row struct {
	bucket, measure, total, perKloc, digest, commit string
}

func methodDigest(parts map[string][]byte) string {
	sum := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(parts)) {
		body := parts[name]
		fmt.Fprintf(sum, "%d:%s%d:", len(name), name, len(body))
		sum.Write(body)
	}
	return fmt.Sprintf("%x", sum.Sum(nil))
}

func formatRow(bucket, measure string, total, lines int) row {
	r := row{bucket: bucket, measure: measure, total: strconv.Itoa(total), perKloc: "n/a"}
	if measure != linesMeasure && lines > 0 {
		r.perKloc = fmt.Sprintf("%.3f", 1000*float64(total)/float64(lines))
	}
	return r
}

func unavailable(bucket, measure string, err error) row {
	return row{bucket: bucket, measure: measure, total: notMeasured, perKloc: strings.Join(strings.Fields(err.Error()), " ")}
}

func writeResults(w io.Writer, rows []row) error {
	out := csv.NewWriter(w)
	out.Comma = '\t'
	if err := out.Write(header); err != nil {
		return err
	}
	for _, r := range rows {
		if err := out.Write([]string{r.bucket, r.measure, r.total, r.perKloc, r.digest, r.commit}); err != nil {
			return err
		}
	}
	out.Flush()
	return out.Error()
}

func printResults(w io.Writer, rows []row) error {
	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintf(table, "Commit %s\nMethod %s\n\nBucket\tMeasure\tTotal\tPer kLOC or reason\n", rows[0].commit, rows[0].digest)
	for _, r := range rows {
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", r.bucket, r.measure, r.total, r.perKloc)
	}
	return table.Flush()
}
