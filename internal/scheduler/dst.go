package scheduler

import (
	"sort"
	"time"

	"github.com/robfig/cron/v3"
)

const (
	DSTSkipped = "skipped"
	DSTDoubled = "doubled"
)

// DSTAnomaly is a fire time the zone's clock change skips or repeats.
type DSTAnomaly struct {
	Kind string
	// At is the wall-clock fire time interpreted in the job's zone.
	At time.Time
}

// DSTGaps lists, for the next `days` days from `from`, the fire times of expression in timezone
// that a spring-forward change skips and those a fall-back change repeats. The scheduler never
// fires a repeated wall-clock minute twice; skipped ones do not fire.
func DSTGaps(expression, timezone string, from time.Time, days int) []DSTAnomaly {
	loc, err := time.LoadLocation(timezone)
	if err != nil || days <= 0 {
		return nil
	}
	sched, err := cron.ParseStandard(CronSpec(expression, timezone))
	if err != nil {
		return nil
	}
	wallSched, err := cron.ParseStandard("CRON_TZ=UTC " + expression)
	if err != nil {
		return nil
	}

	var out []DSTAnomaly
	end := from.Add(time.Duration(days) * 24 * time.Hour)
	const step = 15 * time.Minute

	for t := from; t.Before(end); t = t.Add(step) {
		next := t.Add(step)
		_, offA := t.In(loc).Zone()
		_, offB := next.In(loc).Zone()
		if offA == offB {
			continue
		}
		at := t
		for at.Before(next) {
			if _, o := at.In(loc).Zone(); o != offA {
				break
			}
			at = at.Add(time.Minute)
		}
		at = at.Truncate(time.Minute)
		if offB > offA {
			out = append(out, skippedFires(wallSched, loc, at, offA, offB)...)
		} else {
			out = append(out, doubledFires(sched, loc, at)...)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

func skippedFires(wallSched cron.Schedule, loc *time.Location, change time.Time, offBefore, offAfter int) []DSTAnomaly {
	var out []DSTAnomaly
	start := change.UTC().Add(time.Duration(offBefore) * time.Second)
	stop := change.UTC().Add(time.Duration(offAfter) * time.Second)
	for m := start; m.Before(stop); m = m.Add(time.Minute) {
		if wallSched.Next(m.Add(-time.Second)).Equal(m) {
			out = append(out, DSTAnomaly{
				Kind: DSTSkipped,
				At:   time.Date(m.Year(), m.Month(), m.Day(), m.Hour(), m.Minute(), 0, 0, loc),
			})
		}
	}
	return out
}

func doubledFires(sched cron.Schedule, loc *time.Location, change time.Time) []DSTAnomaly {
	var out []DSTAnomaly
	seen := map[string]bool{}
	window := 4 * time.Hour
	for t := sched.Next(change.Add(-window)); t.Before(change.Add(window)); t = sched.Next(t) {
		key := WallMinute(t.In(loc))
		if seen[key] {
			out = append(out, DSTAnomaly{Kind: DSTDoubled, At: t.In(loc)})
		}
		seen[key] = true
	}
	return out
}
