package apigateway

// HTTP API throttling: a stage's defaultRouteSettings and its routeSettings
// for a route key limit the requests a route answers, with the token bucket
// the usage plans use, on the service clock. A request over the limit gets
// 429. The account-level limit isn't applied.

// httpThrottle is the rate and burst that apply to a route: the route's own
// setting, or the stage's default for whichever the route leaves out.
func httpThrottle(stage doc, routeKey string) (rate float64, burst int, limited bool) {
	rate, burst = -1, -1
	for _, settings := range []doc{obj(stage, "defaultRouteSettings"), obj(obj(stage, "routeSettings"), routeKey)} {
		if v, ok := settings["throttlingRateLimit"]; ok && v != nil {
			rate = num(settings, "throttlingRateLimit")
		}
		if v, ok := settings["throttlingBurstLimit"]; ok && v != nil {
			burst = int(num(settings, "throttlingBurstLimit"))
		}
	}
	return rate, burst, rate >= 0 || burst >= 0
}

// admit takes a token from the route's bucket, if the route has a limit.
func (inv *httpInvocation) admit() bool {
	key := ""
	if inv.route != nil {
		key = str(inv.route, "routeKey")
	}
	rate, burst, limited := httpThrottle(inv.stage, key)
	if !limited {
		return true
	}
	id := "http:" + inv.apiID + "/" + inv.stageName + "/" + key
	return inv.s.usage.admit(inv.s.now(), id, "", doc{"rateLimit": max(rate, 0), "burstLimit": float64(max(burst, 0))}, nil) == usageOK
}
