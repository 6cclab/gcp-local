package monitoring

import (
	"math"
	"time"
)

// linearForecast fits values against elapsed seconds, centered on the
// evaluation time to avoid loss of precision from Unix timestamps.
func linearForecast(points []sample, now time.Time, horizon time.Duration) (float64, bool) {
	if len(points) < 2 {
		return 0, false
	}
	var meanX, meanY, variance, covariance float64
	for i, point := range points {
		x := point.At.Sub(now).Seconds()
		dx, dy := x-meanX, point.Value-meanY
		meanX += dx / float64(i+1)
		meanY += dy / float64(i+1)
		variance += dx * (x - meanX)
		covariance += dx * (point.Value - meanY)
	}
	if variance <= 0 {
		return 0, false
	}
	value := meanY + covariance/variance*(horizon.Seconds()-meanX)
	return value, !math.IsNaN(value) && !math.IsInf(value, 0)
}
