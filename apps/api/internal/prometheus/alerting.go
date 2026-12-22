package prometheus

import (
	"context"
	"fmt"
	"time"

	"infrascope/api/internal/alerting"
)

// Measure implements alerting.Metrics: one instant query for a rule's
// signal over its window, evaluated at at. The queries are the service
// overview's, so an alert agrees with the chart it links to.
func (c *Client) Measure(ctx context.Context, signal alerting.Signal, service string, window time.Duration, at time.Time) (alerting.Measurement, error) {
	query, err := alertQuery(signal, service, window)
	if err != nil {
		return alerting.Measurement{}, err
	}
	results, err := c.instant(ctx, query, at)
	if err != nil {
		return alerting.Measurement{}, err
	}
	m := alerting.Measurement{Query: query}
	if len(results) > 0 {
		// The query aggregates by service_name and selects one service,
		// so there is at most one series.
		m.Value = value(results[0])
	}
	return m, nil
}

// alertQuery is the PromQL for signal of one service over window.
func alertQuery(signal alerting.Signal, service string, window time.Duration) (string, error) {
	selector := matchers("service_name", service)
	w := promDuration(max(window, minRateWindow))
	switch signal {
	case alerting.SignalErrorRate:
		return errorRatioQuery(selector, w), nil
	case alerting.SignalLatencyP95:
		return quantileQuery(0.95, selector, w), nil
	case alerting.SignalRequestRate:
		return rateQuery(selector, w), nil
	}
	return "", fmt.Errorf("prometheus: unknown alert signal %q", signal)
}
