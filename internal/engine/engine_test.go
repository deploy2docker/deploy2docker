package engine

import (
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
)

func TestHealthDeadline(t *testing.T) {
	if d := HealthDeadline(&container.HealthConfig{Interval: time.Second, Timeout: time.Second, Retries: 2}); d != 16*time.Second {
		t.Errorf("got %s", d)
	}
	// Docker defaults: 30s interval, 30s timeout, 3 retries.
	if d := HealthDeadline(&container.HealthConfig{}); d != 4*time.Minute+10*time.Second {
		t.Errorf("defaults: got %s", d)
	}
	if d := HealthDeadline(&container.HealthConfig{StartPeriod: time.Hour}); d != 10*time.Minute {
		t.Errorf("cap: got %s", d)
	}
}

func TestRestartPolicy(t *testing.T) {
	rp := restartPolicy("on-failure:5")
	if rp.Name != "on-failure" || rp.MaximumRetryCount != 5 {
		t.Errorf("%+v", rp)
	}
	if rp := restartPolicy("always"); rp.Name != "always" {
		t.Errorf("%+v", rp)
	}
}
