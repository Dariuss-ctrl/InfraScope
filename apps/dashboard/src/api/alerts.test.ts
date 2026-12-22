import { describe, expect, it } from 'vitest'
import {
  type Alert,
  type AlertRuleInput,
  describeCondition,
  formatAlertValue,
  formatDuration,
  newDraft,
  overviewRange,
  readDraft,
  signalOfQuery,
  toDraft,
  toEntered,
} from './alerts.ts'

const rule: AlertRuleInput = {
  name: 'Checkout errors',
  service: 'demo-service',
  signal: 'error_rate',
  comparator: '>',
  threshold: 0.05,
  window_seconds: 300,
  for_seconds: 120,
  enabled: true,
}

// The queries the API builds (internal/prometheus/services.go).
const queries = {
  error_rate:
    '(sum by (service_name) (rate(http_server_request_duration_seconds_count{service_name="demo-service",http_response_status_code=~"5.."}[5m])) or (0 * sum by (service_name) (rate(http_server_request_duration_seconds_count{service_name="demo-service"}[5m])))) / sum by (service_name) (rate(http_server_request_duration_seconds_count{service_name="demo-service"}[5m]))',
  latency_p95:
    'histogram_quantile(0.95, sum by (service_name, le) (rate(http_server_request_duration_seconds_bucket{service_name="demo-service"}[5m])))',
  request_rate: 'sum by (service_name) (rate(http_server_request_duration_seconds_count{service_name="demo-service"}[5m]))',
}

function alert(overrides: Partial<Alert>): Alert {
  return {
    id: 1,
    rule_id: 1,
    rule_name: 'Checkout errors',
    service: 'demo-service',
    state: 'firing',
    cause: 'evaluation',
    value: 0.125,
    query: queries.error_rate,
    observed_at: '2026-12-22T10:00:00Z',
    ...overrides,
  }
}

describe('describeCondition', () => {
  it('says when a rule fires, in the units a person reads', () => {
    expect(describeCondition(rule)).toBe('Error rate above 5% over 5 min, for 2 min')
    expect(describeCondition({ ...rule, signal: 'latency_p95', threshold: 0.5, for_seconds: 0 })).toBe(
      'p95 latency above 500 ms over 5 min',
    )
    expect(
      describeCondition({ ...rule, signal: 'request_rate', comparator: '<', threshold: 1, window_seconds: 3600 }),
    ).toBe('Request rate below 1 req/s over 1 h, for 2 min')
  })

  it('keeps durations that are not whole minutes in seconds', () => {
    expect(formatDuration(90)).toBe('90 s')
    expect(formatDuration(0)).toBe('0 s')
    expect(formatDuration(1800)).toBe('30 min')
  })
})

describe('alert values', () => {
  it('reads the signal from the query, so an edited rule does not change old units', () => {
    expect(signalOfQuery(queries.error_rate)).toBe('error_rate')
    expect(signalOfQuery(queries.latency_p95)).toBe('latency_p95')
    expect(signalOfQuery(queries.request_rate)).toBe('request_rate')
    expect(signalOfQuery('')).toBeNull()
  })

  it('formats each value in its signal’s unit', () => {
    expect(formatAlertValue(alert({}))).toBe('12.5%')
    expect(formatAlertValue(alert({ value: 1.2, query: queries.latency_p95 }))).toBe('1.2 s')
    expect(formatAlertValue(alert({ value: 0.25, query: queries.request_rate }))).toBe('0.25 req/s')
  })

  it('tells no traffic apart from a reset by an edit', () => {
    expect(formatAlertValue(alert({ value: null }))).toBe('no data')
    expect(formatAlertValue(alert({ state: 'resolved', cause: 'rule_changed', value: null, query: '' }))).toBe('—')
  })
})

describe('overviewRange', () => {
  it('opens half an hour either side of the change', () => {
    const range = overviewRange('2026-12-22T10:00:00Z', new Date('2026-12-22T12:00:00Z'))
    expect(range.from.toISOString()).toBe('2026-12-22T09:30:00.000Z')
    expect(range.to.toISOString()).toBe('2026-12-22T10:30:00.000Z')
  })

  it('stops at now for a recent change', () => {
    const range = overviewRange('2026-12-22T10:00:00Z', new Date('2026-12-22T10:05:00Z'))
    expect(range.to.toISOString()).toBe('2026-12-22T10:05:00.000Z')
  })
})

describe('rule drafts', () => {
  it('converts thresholds and durations both ways without float noise', () => {
    expect(toEntered('error_rate', 0.07)).toBe('7')
    expect(toEntered('latency_p95', 0.25)).toBe('250')
    const draft = toDraft({ ...rule, threshold: 0.07, window_seconds: 90, for_seconds: 30 })
    expect(draft).toMatchObject({ threshold: '7', window: '1.5', for: '0.5' })
    expect(readDraft(draft)).toEqual({ input: { ...rule, threshold: 0.07, window_seconds: 90, for_seconds: 30 } })
  })

  it('checks a draft in the units the form shows', () => {
    const read = readDraft({ ...newDraft, name: ' ', service: '', threshold: '150', window: '0', for: '61' })
    expect(read).toEqual({
      errors: {
        name: 'is required',
        service: 'is required',
        threshold: 'must be at most 100%',
        window: 'must be from 1 to 60 minutes',
        for: 'must be from 0 to 60 minutes',
      },
    })
    // 150 ms is a fine latency threshold; only a share is capped.
    expect(readDraft({ ...newDraft, name: 'Slow', service: 's', signal: 'latency_p95', threshold: '150' })).toEqual({
      input: expect.objectContaining({ threshold: 0.15 }),
    })
    expect(readDraft({ ...newDraft, name: 'x', service: 's', threshold: 'abc' })).toEqual({
      errors: { threshold: 'must be a number of at least 0' },
    })
  })
})
