import type { AlertRule, AlertState } from '../api/alerts.ts'

// Firing is red and pending amber, as everywhere: red, amber and green
// only ever mean status. A resolved alert is green.
const alertTones: Record<AlertState, string> = {
  firing: 'badge--error',
  pending: 'badge--warn',
  resolved: 'badge--ok',
}

export function AlertStateBadge({ state }: { state: AlertState }) {
  return <span className={`badge ${alertTones[state]}`}>{state}</span>
}

// RuleStateBadge is a rule's state, or that it is not being evaluated.
export function RuleStateBadge({ rule }: { rule: Pick<AlertRule, 'enabled' | 'state'> }) {
  if (!rule.enabled) {
    return <span className="badge">disabled</span>
  }
  return rule.state === 'ok' ? (
    <span className="badge badge--ok">ok</span>
  ) : (
    <AlertStateBadge state={rule.state} />
  )
}
