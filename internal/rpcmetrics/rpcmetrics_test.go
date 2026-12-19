package rpcmetrics_test

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/ttab/elephantine/internal/rpcmetrics"
)

// TestNoPipelineLabels checks that no RPC metric defines a label the metrics
// pipeline attaches to every series a pod exports. The ServiceMonitor honours
// the labels a target exposes, so a service-set value would replace the
// pipeline's: a customer label filled with the caller's org made customer name
// the caller on some services and the deployment on the rest.
func TestNoPipelineLabels(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()

	m, err := rpcmetrics.New(reg)
	if err != nil {
		t.Fatalf("declare the RPC metrics: %v", err)
	}

	// Gather reports a vector only once it has a child.
	m.Requests.WithLabelValues("s", "m", "o").Inc()
	m.Duration.WithLabelValues("s", "m", "o").Observe(1)
	m.StreamDuration.WithLabelValues("s", "m", "o").Observe(1)
	m.StreamsActive.WithLabelValues("s", "m").Inc()
	m.Responses.WithLabelValues("s", "m", "200", "o").Inc()
	m.ProtocolResponses.WithLabelValues("s", "m", "twirp", "ok", "c").Inc()

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather the RPC metrics: %v", err)
	}

	reserved := map[string]bool{
		"customer": true,
		"job":      true,
		"instance": true,
		"cluster":  true,
		"env":      true,
	}

	var seen int

	for _, f := range families {
		if !strings.HasPrefix(f.GetName(), "rpc_") {
			continue
		}

		seen++

		for _, metric := range f.GetMetric() {
			for _, l := range metric.GetLabel() {
				if reserved[l.GetName()] {
					t.Errorf("%s has the label %q, which the metrics pipeline sets",
						f.GetName(), l.GetName())
				}
			}
		}
	}

	if seen != 6 {
		t.Errorf("gathered %d RPC metric families, want 6", seen)
	}
}
