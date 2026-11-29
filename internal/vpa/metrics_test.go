package vpa

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// The registry is the one /metrics serves. The first list fails, as it does on a
// controller restarted during an outage, where the view is as empty as a cluster
// with no VPAs.
func TestAPIStateTellsAFailingListFromNoVPAs(t *testing.T) {
	r := &stubReader{}
	p := NewPoller(r)
	for _, step := range []struct {
		err   error
		state string
	}{
		{errors.New("apiserver unavailable"), stateFailing},
		{nil, stateServed},
		{errAbsentKind, stateAbsent},
		{errForbidden, stateForbidden},
		{errors.New("apiserver unavailable"), stateFailing},
	} {
		r.err = step.err
		p.Refresh(context.Background())

		want := "# HELP headroom_vpa_api_state " + apiStateHelp + "\n# TYPE headroom_vpa_api_state gauge\n"
		for _, s := range []string{stateAbsent, stateFailing, stateForbidden, stateServed} {
			v := 0
			if s == step.state {
				v = 1
			}
			want += fmt.Sprintf("headroom_vpa_api_state{state=%q} %d\n", s, v)
		}
		if err := testutil.GatherAndCompare(metrics.Registry, strings.NewReader(want), "headroom_vpa_api_state"); err != nil {
			t.Errorf("after a %s list: %v", step.state, err)
		}
	}
}
