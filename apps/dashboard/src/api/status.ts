// Client for GET /api/v1/status (apps/api/openapi.yaml, HealthReport).

export type DependencyStatus = {
  name: string
  status: 'up' | 'down'
  required: boolean
  latency_ms: number
}

// The alert evaluator's last run; absent from an API without alerting.
export type AlertingStatus = {
  last_evaluation_at: string | null // null until the first evaluation
  interval_seconds: number
}

export type HealthReport = {
  status: 'ok' | 'degraded' | 'unavailable'
  checked_at: string
  dependencies: DependencyStatus[]
  alerting?: AlertingStatus
}

// evaluatorStalled says the alert evaluator has missed three runs in a row,
// measured on the API's clock, so a skewed browser clock cannot raise it.
export function evaluatorStalled(report: HealthReport): boolean {
  const last = report.alerting?.last_evaluation_at
  if (!report.alerting || !last) {
    return false
  }
  return Date.parse(report.checked_at) - Date.parse(last) > 3 * report.alerting.interval_seconds * 1000
}

export async function fetchStatus(signal?: AbortSignal): Promise<HealthReport> {
  const res = await fetch('/api/v1/status', {
    signal,
    headers: { Accept: 'application/json' },
  })
  if (!res.ok) {
    throw new Error(`status endpoint answered ${res.status}`)
  }
  return (await res.json()) as HealthReport
}

// One line a person can act on, naming whatever is down.
export function describeStatus(report: HealthReport): string {
  if (report.status === 'ok') {
    return 'All systems up'
  }
  const down = report.dependencies
    .filter((d) => d.status === 'down')
    .map((d) => d.name)
    .join(', ')
  const prefix = report.status === 'degraded' ? 'Degraded' : 'Unavailable'
  return `${prefix}: ${down} down`
}
