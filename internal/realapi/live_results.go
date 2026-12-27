package realapi

import "strings"

// A missing result can mean a write failed even when the command succeeded.
func liveSkips(results string) ([]string, error) {
	_, body, ok := strings.Cut(results, "\n\n")
	if !ok || !strings.HasSuffix(body, "\n") {
		return nil, fail("missing or incomplete live results")
	}
	steps := []string{"build", "apply", "replan", "scale", "upgrade", "head-ref", "import", destroyStep}
	var skipped []string
	for line := range strings.Lines(body) {
		fields := strings.Fields(line)
		if len(steps) == 0 || len(fields) < 2 || fields[1] != steps[0] {
			return nil, fail("unexpected or missing step in live results")
		}
		step := steps[0]
		steps = steps[1:]
		switch fields[0] {
		case "PASS":
		case "SKIP":
			switch step {
			case "upgrade":
				// Only an upgrade tests the unversioned reference.
				skipped = append(skipped, step, steps[0])
				steps = steps[1:]
			case "scale", destroyStep:
				skipped = append(skipped, step)
			default:
				return nil, fail("required live step %s was skipped", step)
			}
		default:
			return nil, fail("live step %s did not pass", step)
		}
	}
	if len(steps) > 0 {
		return nil, fail("missing live result for %s", steps[0])
	}
	return skipped, nil
}

type liveMode int

const (
	releaseRun liveMode = iota
	standaloneRun
)

func (mode liveMode) report(o *output, host, results string) error {
	o.step("Results")
	o.say("%s", results)
	skipped, err := liveSkips(results)
	if err != nil {
		return err
	}
	if len(skipped) > 0 {
		o.warn("Incomplete run against %s. Skipped %s.", host, strings.Join(skipped, ", "))
		if mode == releaseRun {
			return fail("the release requires every live step to pass")
		}
		return nil
	}
	o.say("%s against %s. All live steps passed.", o.bold(o.green+"PASS"), host)
	return nil
}
