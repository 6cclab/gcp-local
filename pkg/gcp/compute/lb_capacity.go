package compute

import (
	"math"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
)

type capacityObservation struct {
	groupRate, endpointRate                int
	groupActive, endpointActive, endpoints int
}

func endpointHasCapacity(b *computepb.Backend, observed capacityObservation) bool {
	scaler := backendCapacityScaler(b)
	if scaler <= 0 {
		return false
	}
	full := func(maximum float64, current int, factor float64) bool {
		return maximum > 0 && float64(current) >= math.Ceil(maximum*scaler*factor)
	}
	switch b.GetBalancingMode() {
	case "RATE":
		return !full(float64(b.GetMaxRate()), observed.groupRate, 1) &&
			!full(float64(b.GetMaxRatePerInstance()), observed.endpointRate, 1) &&
			!full(float64(b.GetMaxRatePerEndpoint()), observed.endpointRate, 1)
	case "CONNECTION":
		return !full(float64(b.GetMaxConnections()), observed.groupActive, 1) &&
			!full(float64(b.GetMaxConnectionsPerInstance()), observed.endpointActive, 1) &&
			!full(float64(b.GetMaxConnectionsPerEndpoint()), observed.endpointActive, 1)
	case "UTILIZATION":
		// Container workloads expose request occupancy as a local proxy for utilization.
		// Use the observed active share of one slot per healthy endpoint.
		return !full(float64(b.GetMaxUtilization()), observed.groupActive, float64(observed.endpoints))
	default:
		return true
	}
}

func availableCapacity(endpoints []lbEndpoint, backends []*computepb.Backend, rates, active map[string]int, groups map[string]string) []lbEndpoint {
	limits := make(map[string]*computepb.Backend, len(backends))
	totals := make(map[string]capacityObservation, len(backends))
	for _, b := range backends {
		limits[b.GetGroup()] = b
	}
	for key, group := range groups {
		total := totals[group]
		total.groupRate += rates[key]
		total.groupActive += active[key]
		totals[group] = total
	}
	for _, ep := range endpoints {
		total := totals[ep.group]
		total.endpoints++
		totals[ep.group] = total
	}
	out := make([]lbEndpoint, 0, len(endpoints))
	for _, ep := range endpoints {
		limit := limits[ep.group]
		if limit == nil {
			out = append(out, ep)
			continue
		}
		total := totals[ep.group]
		total.endpointRate, total.endpointActive = rates[ep.key()], active[ep.key()]
		if endpointHasCapacity(limit, total) {
			out = append(out, ep)
		}
	}
	return out
}

func (state *backendSelection) startWindow(now time.Time) {
	window := now.Truncate(time.Second)
	if window.Equal(state.window) {
		return
	}
	state.window = window
	clear(state.rates)
	for endpoint := range state.groups {
		if state.active[endpoint] == 0 {
			delete(state.groups, endpoint)
		}
	}
}

func backendCapacityScaler(b *computepb.Backend) float64 {
	if b.CapacityScaler == nil {
		return 1
	}
	return float64(b.GetCapacityScaler())
}
