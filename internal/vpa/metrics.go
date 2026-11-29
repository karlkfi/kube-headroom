package vpa

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

const apiStateHelp = "1 for the outcome of this replica's last VerticalPodAutoscaler list, 0 for the others " +
	"(served, absent, forbidden, failing)."

var states = []string{stateServed, stateAbsent, stateForbidden, stateFailing}

// apiState says what the last list found (design §8.1). A view with no VPAs in it
// looks the same whether the cluster has none or the list is failing.
var apiState = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Namespace: "headroom",
	Name:      "vpa_api_state",
	Help:      apiStateHelp,
}, []string{"state"})

func init() {
	metrics.Registry.MustRegister(apiState)
	for _, s := range states {
		apiState.WithLabelValues(s)
	}
}

// reportState sets the series for state to 1 and the rest to 0.
func reportState(state string) {
	for _, s := range states {
		v := 0.0
		if s == state {
			v = 1
		}
		apiState.WithLabelValues(s).Set(v)
	}
}
