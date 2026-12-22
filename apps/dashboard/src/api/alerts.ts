// Alert rules and the alerts they raise (apps/api/openapi.yaml, tag
// "alerts"). The API stores thresholds in base units: error rate as a 0-1
// share, latency in seconds, request rate per second. The form shows them
// as a person writes them: percent, milliseconds, requests per second.
import { apiDelete, apiGet, apiPost, apiPut } from './client.ts'
import { formatRate, formatRatio, formatSeconds } from '../format.ts'

export type Signal = 'error_rate' | 'latency_p95' | 'request_rate'
export type Comparator = '>' | '<'
export type RuleState = 'ok' | 'pending' | 'firing'
export type AlertState = 'pending' | 'firing' | 'resolved'

export type AlertRuleInput = {
  name: string
  service: string
  signal: Signal
  comparator: Comparator
  threshold: number
  window_seconds: number
  for_seconds: number
  enabled: boolean
}

export type AlertRule = AlertRuleInput & {
  id: number
  state: RuleState
  active_since: string | null // when the condition started to hold; null in ok
  last_evaluated_at: string | null
  last_error: string | null // why the last evaluation failed; the state is kept meanwhile
  created_at: string
  updated_at: string
}

// Alert is one state change of a rule: it went pending, fired, or resolved.
export type Alert = {
  id: number
  rule_id: number
  rule_name: string // the name when the change happened
  service: string
  state: AlertState
  cause: 'evaluation' | 'rule_changed' // rule_changed: an edit reset the rule
  value: number | null // null without requests in the window, or for an edit
  query: string // the PromQL behind value; empty for an edit
  observed_at: string
}

export type AlertList = { alerts: Alert[]; next_cursor: string | null }
export type AlertListState = 'active' | 'resolved' | 'all'

const rulesPath = '/api/v1/alert-rules'

export async function listRules(signal?: AbortSignal): Promise<AlertRule[]> {
  const page = await apiGet<{ rules: AlertRule[] }>(rulesPath, { signal })
  return page.rules
}

export function getRule(id: string, signal?: AbortSignal): Promise<AlertRule> {
  return apiGet<AlertRule>(`${rulesPath}/${encodeURIComponent(id)}`, { signal })
}

export function createRule(input: AlertRuleInput): Promise<AlertRule> {
  return apiPost<AlertRule>(rulesPath, input)
}

export function updateRule(id: number, input: AlertRuleInput): Promise<AlertRule> {
  return apiPut<AlertRule>(`${rulesPath}/${id}`, input)
}

export function deleteRule(id: number): Promise<void> {
  return apiDelete(`${rulesPath}/${id}`)
}

export function listAlerts(
  state: AlertListState,
  cursor: string | null,
  signal?: AbortSignal,
  limit?: number,
): Promise<AlertList> {
  return apiGet<AlertList>('/api/v1/alerts', { params: { state, cursor, limit }, signal })
}

export const signalLabels: Record<Signal, string> = {
  error_rate: 'Error rate',
  latency_p95: 'p95 latency',
  request_rate: 'Request rate',
}

// The unit a threshold is entered in, and its factor from the API's unit.
export const thresholdUnits: Record<Signal, { label: string; factor: number }> = {
  error_rate: { label: '%', factor: 100 },
  latency_p95: { label: 'ms', factor: 1000 },
  request_rate: { label: 'req/s', factor: 1 },
}

// toEntered and fromEntered convert a threshold between the API's unit and
// the form's. toPrecision drops the float noise of 0.07 * 100.
export function toEntered(signal: Signal, threshold: number): string {
  return String(Number((threshold * thresholdUnits[signal].factor).toPrecision(12)))
}

export function fromEntered(signal: Signal, entered: number): number {
  return entered / thresholdUnits[signal].factor
}

export function formatSignalValue(signal: Signal, value: number | null): string {
  switch (signal) {
    case 'error_rate':
      return formatRatio(value)
    case 'latency_p95':
      return formatSeconds(value)
    case 'request_rate':
      return formatRate(value)
  }
}

// signalOfQuery says which signal an alert's PromQL measures, so its value
// is shown in the unit it was measured in even after the rule's signal was
// edited. Its patterns are the API's (internal/prometheus/services.go):
// latency is a histogram_quantile, the error rate counts 5xx responses.
export function signalOfQuery(query: string): Signal | null {
  if (query === '') {
    return null
  }
  if (query.includes('histogram_quantile(')) {
    return 'latency_p95'
  }
  return query.includes('http_response_status_code=~"5.."') ? 'error_rate' : 'request_rate'
}

export function formatAlertValue(alert: Alert): string {
  const signal = signalOfQuery(alert.query)
  if (alert.value === null) {
    return alert.cause === 'rule_changed' ? '—' : 'no data'
  }
  return signal === null ? String(alert.value) : formatSignalValue(signal, alert.value)
}

// formatDuration shows a whole number of seconds in the largest unit that
// divides it, as rule windows are written: 1 h, 5 min, 90 s.
export function formatDuration(seconds: number): string {
  if (seconds > 0 && seconds % 3600 === 0) {
    return `${seconds / 3600} h`
  }
  if (seconds > 0 && seconds % 60 === 0) {
    return `${seconds / 60} min`
  }
  return `${seconds} s`
}

// describeCondition says when a rule fires, in one line:
// "Error rate above 5% over 5 min, for 2 min".
export function describeCondition(rule: AlertRuleInput): string {
  const direction = rule.comparator === '>' ? 'above' : 'below'
  const held = rule.for_seconds > 0 ? `, for ${formatDuration(rule.for_seconds)}` : ''
  return `${signalLabels[rule.signal]} ${direction} ${formatSignalValue(rule.signal, rule.threshold)} over ${formatDuration(rule.window_seconds)}${held}`
}

// overviewRange is the service overview around an alert: half an hour
// either side of the change, never past now.
export function overviewRange(observedAt: string, now = new Date()): { from: Date; to: Date } {
  const at = Date.parse(observedAt)
  const halfHour = 30 * 60_000
  const to = Math.min(at + halfHour, now.getTime())
  return { from: new Date(at - halfHour), to: new Date(Math.max(to, at + 60_000)) }
}

// The form's view of a rule: every field as typed, thresholds in display
// units and durations in minutes.
export type RuleDraft = {
  name: string
  service: string
  signal: Signal
  comparator: Comparator
  threshold: string
  window: string // minutes
  for: string // minutes
  enabled: boolean
}

export type DraftField = keyof RuleDraft

export const newDraft: RuleDraft = {
  name: '',
  service: '',
  signal: 'error_rate',
  comparator: '>',
  threshold: '5',
  window: '5',
  for: '2',
  enabled: true,
}

export function toDraft(rule: AlertRuleInput): RuleDraft {
  return {
    name: rule.name,
    service: rule.service,
    signal: rule.signal,
    comparator: rule.comparator,
    threshold: toEntered(rule.signal, rule.threshold),
    window: String(rule.window_seconds / 60),
    for: String(rule.for_seconds / 60),
    enabled: rule.enabled,
  }
}

export type DraftErrors = Partial<Record<DraftField, string>>

// The API's field names, and the form fields that hold them.
const apiFields: Record<string, DraftField> = {
  name: 'name',
  service: 'service',
  signal: 'signal',
  comparator: 'comparator',
  threshold: 'threshold',
  window_seconds: 'window',
  for_seconds: 'for',
  enabled: 'enabled',
}

export function draftField(apiField: string): DraftField | null {
  return apiFields[apiField] ?? null
}

// readDraft checks a draft in the units the form shows, so a person reads
// "at most 100%" rather than the API's "at most 1". The API checks again.
export function readDraft(d: RuleDraft): { input: AlertRuleInput } | { errors: DraftErrors } {
  const errors: DraftErrors = {}
  const name = d.name.trim()
  const service = d.service.trim()
  if (name === '') {
    errors.name = 'is required'
  } else if (name.length > 128) {
    errors.name = 'must be at most 128 characters'
  }
  if (service === '') {
    errors.service = 'is required'
  }
  const threshold = number(d.threshold)
  if (threshold === null || threshold < 0) {
    errors.threshold = 'must be a number of at least 0'
  } else if (d.signal === 'error_rate' && threshold > 100) {
    errors.threshold = 'must be at most 100%'
  }
  const window = number(d.window)
  if (window === null || window < 1 || window > 60) {
    errors.window = 'must be from 1 to 60 minutes'
  }
  const held = number(d.for)
  if (held === null || held < 0 || held > 60) {
    errors.for = 'must be from 0 to 60 minutes'
  }
  if (Object.keys(errors).length > 0 || threshold === null || window === null || held === null) {
    return { errors }
  }
  return {
    input: {
      name,
      service,
      signal: d.signal,
      comparator: d.comparator,
      threshold: fromEntered(d.signal, threshold),
      window_seconds: Math.round(window * 60),
      for_seconds: Math.round(held * 60),
      enabled: d.enabled,
    },
  }
}

function number(raw: string): number | null {
  if (raw.trim() === '') {
    return null
  }
  const n = Number(raw)
  return Number.isFinite(n) ? n : null
}
