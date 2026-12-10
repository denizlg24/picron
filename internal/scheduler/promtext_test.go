package scheduler_test

import (
	"strconv"
	"strings"
	"testing"
)

// findSample parses Prometheus text and returns the value of the series with
// exactly these labels, in any order.
func findSample(t *testing.T, text, name string, labels map[string]string) (float64, bool) {
	t.Helper()
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		sp := strings.LastIndexByte(line, ' ')
		if sp < 0 {
			continue
		}
		series := line[:sp]
		got := map[string]string{}
		seriesName := series
		if open := strings.IndexByte(series, '{'); open >= 0 {
			seriesName = series[:open]
			body := strings.TrimSuffix(series[open+1:], "}")
			for len(body) > 0 {
				eq := strings.IndexByte(body, '=')
				if eq < 0 || len(body) < eq+2 {
					break
				}
				key := body[:eq]
				rest := body[eq+2:]
				var val strings.Builder
				i := 0
				for ; i < len(rest); i++ {
					if rest[i] == '\\' && i+1 < len(rest) {
						i++
						if rest[i] == 'n' {
							val.WriteByte('\n')
						} else {
							val.WriteByte(rest[i])
						}
						continue
					}
					if rest[i] == '"' {
						break
					}
					val.WriteByte(rest[i])
				}
				got[key] = val.String()
				if i+1 > len(rest) {
					break
				}
				body = strings.TrimPrefix(rest[i+1:], ",")
			}
		}
		if seriesName != name || len(got) != len(labels) {
			continue
		}
		match := true
		for k, v := range labels {
			if got[k] != v {
				match = false
			}
		}
		if !match {
			continue
		}
		v, err := strconv.ParseFloat(line[sp+1:], 64)
		if err != nil {
			t.Fatalf("bad value in %q", line)
		}
		return v, true
	}
	return 0, false
}
