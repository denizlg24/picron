package models_test

import (
	"testing"

	"picron/internal/models"
)

func validResolverJob() models.Job {
	return models.Job{
		Name:        "nightly",
		Expression:  "0 3 * * *",
		Enabled:     true,
		Timezone:    "Europe/Lisbon",
		Concurrency: models.ConcurrencySkip,
		Retry:       models.Retry{Attempts: 2, BackoffMs: 1000},
		ResolverURL: "http://127.0.0.1:9/resolve",
	}
}

func TestValidateAcceptsAWellFormedResolverJob(t *testing.T) {
	j := validResolverJob()
	if err := j.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil", err)
	}
}

func TestValidateAcceptsRetryAttemptsZeroThroughThree(t *testing.T) {
	for n := 0; n <= 3; n++ {
		j := validResolverJob()
		j.Retry.Attempts = n
		if err := j.Validate(); err != nil {
			t.Errorf("attempts=%d: Validate() = %v, want nil", n, err)
		}
	}
}

func TestValidateRejectsInvalidJobs(t *testing.T) {
	cases := map[string]func(j *models.Job){
		"bad cron":             func(j *models.Job) { j.Expression = "every tuesday" },
		"out of range cron":    func(j *models.Job) { j.Expression = "60 * * * *" },
		"bad zone":             func(j *models.Job) { j.Timezone = "Mars/Olympus_Mons" },
		"attempts above three": func(j *models.Job) { j.Retry.Attempts = 4 },
		"negative attempts":    func(j *models.Job) { j.Retry.Attempts = -1 },
		"unknown concurrency":  func(j *models.Job) { j.Concurrency = "sometimes" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			j := validResolverJob()
			mutate(&j)
			if err := j.Validate(); err == nil {
				t.Fatalf("Validate() = nil, want error")
			}
		})
	}
}
